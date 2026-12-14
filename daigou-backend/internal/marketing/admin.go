package marketing

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type Settings struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Version uint64 `json:"version"`
}

type RuleRequest struct {
	Settings
	Window
	MinQty     int64    `json:"min_qty"`
	PayBPS     int64    `json:"pay_bps"`
	ProductIDs []uint64 `json:"product_ids"`
}

type CouponRequest struct {
	Settings
	Window
	Terms
	Source  string `json:"source" enums:"claim,exchange"`
	Total   int64  `json:"total"`
	PerUser int64  `json:"per_user"`
}

type ActivityItem struct {
	SKUID      uint64 `json:"sku_id"`
	PriceCents int64  `json:"price_cents"`
	Stock      int64  `json:"stock"`
}

type ActivityRequest struct {
	Settings
	Window
	Type     string         `json:"type" enums:"group_buy,flash"`
	GroupID  uint64         `json:"group_id"`
	MinQty   int64          `json:"min_qty"`
	PerUser  int64          `json:"per_user"`
	Products []ActivityItem `json:"products"`
}

type GoodsRequest struct {
	Settings
	CouponID uint64 `json:"coupon_id"`
	Cost     int64  `json:"cost"`
}

func (s Settings) config(tx *gorm.DB, old Config) (Config, error) {
	s.Name = strings.TrimSpace(s.Name)
	if s.Name == "" || utf8.RuneCountInString(s.Name) > 100 {
		return Config{}, catalog.ErrInvalid
	}
	if s.Version != old.Version {
		return Config{}, catalog.ErrConflict
	}
	if s.Enabled {
		if _, err := requireMarketing(tx); err != nil {
			return Config{}, err
		}
	}
	return Config{Row: old.Row, Name: s.Name, Version: old.Version + 1, Enabled: s.Enabled}, nil
}

func (w *Window) valid() bool {
	w.StartsAt = w.StartsAt.UTC()
	w.EndsAt = w.EndsAt.UTC()
	return w.StartsAt.Year() >= 1000 && w.StartsAt.Before(w.EndsAt)
}

func validRate(rate int64) bool { return rate > 0 && rate < 10000 }

func change(tx *gorm.DB, id uint64, model any) error {
	if id == 0 {
		return tx.Create(model).Error
	}
	return one(tx.Model(model).Select("*").Omit("id", "created_at").Updates(model))
}

func saveRule(tx *gorm.DB, id uint64, in RuleRequest) (uint64, error) {
	if !in.valid() || in.MinQty < 1 || in.MinQty > 10000 || !validRate(in.PayBPS) || len(in.ProductIDs) == 0 || len(in.ProductIDs) > 500 {
		return 0, catalog.ErrInvalid
	}
	sort.Slice(in.ProductIDs, func(i, j int) bool { return in.ProductIDs[i] < in.ProductIDs[j] })
	for i, p := range in.ProductIDs {
		if !validID(p) || i > 0 && in.ProductIDs[i-1] == p {
			return 0, catalog.ErrInvalid
		}
	}
	var products []catalog.Product
	if err := current(tx, true).Select("id").Where("id IN ?", in.ProductIDs).Order("id").Find(&products).Error; err != nil {
		return 0, err
	}
	if len(products) != len(in.ProductIDs) {
		return 0, gorm.ErrRecordNotFound
	}
	var old DiscountRule
	if id != 0 {
		if err := current(tx, true).Take(&old, id).Error; err != nil {
			return 0, err
		}
	}
	cfg, err := in.config(tx, old.Config)
	if err != nil {
		return 0, err
	}
	r := DiscountRule{Config: cfg, Window: in.Window, MinQty: in.MinQty, PayBPS: in.PayBPS}
	if err := change(tx, id, &r); err != nil {
		return 0, err
	}
	if id != 0 {
		if err := tx.Where("rule_id = ?", id).Delete(&DiscountRuleProduct{}).Error; err != nil {
			return 0, err
		}
	}
	rows := make([]DiscountRuleProduct, len(products))
	for i, p := range products {
		rows[i] = DiscountRuleProduct{RuleID: r.ID, ProductID: p.ID}
	}
	return r.ID, tx.CreateInBatches(rows, 100).Error
}

func saveCoupon(tx *gorm.DB, id uint64, in CouponRequest) (uint64, error) {
	if !in.valid() || in.MinCents < 0 || in.Total < 1 || in.PerUser < 1 || in.PerUser > in.Total || in.PerUser > 10000 ||
		(in.Source != Claim && in.Source != Exchange) ||
		!(in.Type == Cash && in.OffCents > 0 && in.PayBPS == 0 || in.Type == Percent && validRate(in.PayBPS) && in.OffCents == 0) {
		return 0, catalog.ErrInvalid
	}
	var old Coupon
	if id != 0 {
		if err := current(tx, true).Take(&old, id).Error; err != nil {
			return 0, err
		}
		if in.Total < old.Issued || old.Issued > 0 && in.Source != old.Source {
			return 0, catalog.ErrConflict
		}
	}
	cfg, err := in.config(tx, old.Config)
	if err != nil {
		return 0, err
	}
	c := Coupon{Config: cfg, Window: in.Window, Terms: in.Terms, Total: in.Total, PerUser: in.PerUser, Issued: old.Issued, Source: in.Source}
	if err := change(tx, id, &c); err != nil {
		return 0, err
	}
	return c.ID, nil
}

func saveGoods(tx *gorm.DB, id uint64, in GoodsRequest) (uint64, error) {
	if !validID(in.CouponID) || in.Cost <= 0 {
		return 0, catalog.ErrInvalid
	}
	var old PointsGoods
	if id != 0 {
		if err := current(tx, true).Take(&old, id).Error; err != nil {
			return 0, err
		}
	}
	var c Coupon
	if err := current(tx, true).Take(&c, in.CouponID).Error; err != nil {
		return 0, err
	}
	if c.Source != Exchange {
		return 0, catalog.ErrConflict
	}
	cfg, err := in.config(tx, old.Config)
	if err != nil {
		return 0, err
	}
	g := PointsGoods{Config: cfg, CouponID: c.ID, Cost: in.Cost}
	if err := change(tx, id, &g); err != nil {
		return 0, err
	}
	return g.ID, nil
}

func saveActivity(tx *gorm.DB, id uint64, in ActivityRequest) (uint64, error) {
	if !in.valid() || !validID(in.GroupID) || in.PerUser <= 0 || len(in.Products) == 0 || len(in.Products) > 500 ||
		!(in.Type == GroupBuy && in.MinQty > 0 || in.Type == Flash && in.MinQty == 0) {
		return 0, catalog.ErrInvalid
	}
	stock := map[uint64]int64{}
	var total int64
	for _, p := range in.Products {
		if !validID(p.SKUID) || stock[p.SKUID] != 0 || p.PriceCents <= 0 || p.Stock <= 0 || p.Stock > 1e12 {
			return 0, catalog.ErrInvalid
		}
		stock[p.SKUID] = p.Stock
		total += p.Stock
	}
	if in.MinQty > total {
		return 0, catalog.ErrInvalid
	}
	g, err := gate(tx, in.GroupID, true)
	if err != nil {
		return 0, err
	}
	if g.Status != "open" || !tx.NowFunc().Before(g.CutoffAt) || in.EndsAt.After(g.CutoffAt) {
		return 0, catalog.ErrConflict
	}
	// The locked booking group is the sole group-buy unit. Editing its
	// campaign is allowed; splitting it into competing subgroups is not.
	if in.Type == GroupBuy {
		var other Activity
		if err := current(tx, true).Select("id").Where("group_id = ? AND type = ? AND id <> ?", in.GroupID, GroupBuy, id).
			Limit(1).Find(&other).Error; err != nil {
			return 0, err
		}
		if other.ID != 0 {
			return 0, catalog.ErrConflict
		}
	}
	all, err := offers(tx, in.GroupID, sortedIDs(stock), true)
	if err != nil {
		return 0, err
	}
	var old Activity
	if id != 0 {
		if err := current(tx, true).Take(&old, id).Error; err != nil {
			return 0, err
		}
		if old.Decision != "" || old.Type != in.Type || old.GroupID != in.GroupID {
			return 0, catalog.ErrConflict
		}
		if err := current(tx, true).Where("activity_id = ?", id).Find(&old.Products).Error; err != nil {
			return 0, err
		}
		for _, p := range old.Products {
			if p.Frozen+p.Sold > 0 && (old.MinQty != in.MinQty || old.PerUser > in.PerUser || stock[p.SKUID] < p.Sold+p.Frozen) {
				return 0, catalog.ErrConflict
			}
		}
	}
	cfg, err := in.config(tx, old.Config)
	if err != nil {
		return 0, err
	}
	a := Activity{Config: cfg, Window: in.Window, Type: in.Type, GroupID: in.GroupID, MinQty: in.MinQty, PerUser: in.PerUser}
	if err := change(tx, id, &a); err != nil {
		return 0, err
	}
	previous := map[uint64]ActivityProduct{}
	for _, p := range old.Products {
		previous[p.SKUID] = p
	}
	for _, p := range in.Products {
		o := all[p.SKUID]
		row := previous[p.SKUID]
		row.Available = p.Stock - row.Frozen - row.Sold
		if p.PriceCents > o.PriceCents || p.Stock > o.LimitQty || row.Available > o.remaining() {
			return 0, catalog.ErrConflict
		}
		row.ActivityID, row.SKUID, row.PriceCents = a.ID, p.SKUID, p.PriceCents
		if row.ID == 0 {
			if err := tx.Create(&row).Error; err != nil {
				return 0, err
			}
		} else if err := tx.Model(&row).Updates(map[string]any{"price_cents": row.PriceCents, "available": row.Available}).Error; err != nil {
			return 0, err
		}
	}
	return a.ID, tx.Where("activity_id = ? AND sku_id NOT IN ?", a.ID, sortedIDs(stock)).Delete(&ActivityProduct{}).Error
}

func writeConfig[T any](c *gin.Context, db *gorm.DB, object string, save func(*gorm.DB, uint64, T) (uint64, error)) (any, error) {
	var in T
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	return adminMutation(c, db, object, in, func(tx *gorm.DB, id uint64) (uint64, error) { return save(tx, id, in) })
}

func disable(c *gin.Context, db *gorm.DB, object string, model any) (any, error) {
	return adminMutation(c, db, object, nil, func(tx *gorm.DB, id uint64) (uint64, error) {
		if err := current(tx, true).Take(model, id).Error; err != nil {
			return 0, err
		}
		err := tx.Model(model).Where("enabled = ?", true).Updates(map[string]any{"enabled": false, "version": gorm.Expr("version + 1")}).Error
		return id, err
	})
}

type Result struct {
	ID uint64 `json:"id"`
}

func adminMutation(c *gin.Context, db *gorm.DB, object string, in any, fn func(*gorm.DB, uint64) (uint64, error)) (any, error) {
	actor := c.GetUint64("admin_id")
	if actor == 0 {
		return nil, endpoint.ErrForbidden
	}
	var id uint64
	var err error
	if c.Request.Method != "POST" {
		id, err = catalog.PathID(c)
		if err != nil {
			return nil, err
		}
	}
	payload, err := json.Marshal(struct {
		ID   uint64
		Body any
	}{id, in})
	if err != nil {
		return nil, catalog.ErrInvalid
	}
	action := object + "." + strings.ToLower(c.Request.Method)
	run := func(tx *gorm.DB) (string, error) {
		out, err := fn(tx, id)
		if err != nil {
			return "", err
		}
		return strconv.FormatUint(out, 10), catalog.Audit(c, tx, object, out, action, "", string(payload))
	}
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	var ref string
	if key != "" {
		ref, err = foundation.Do(c.Request.Context(), db, foundation.Request{ActorType: "admin", ActorID: actor, Operation: action, RequestKey: key, Payload: payload}, run)
	} else {
		err = db.Transaction(func(tx *gorm.DB) error { var e error; ref, e = run(tx); return e })
	}
	if err != nil {
		return nil, err
	}
	result, err := strconv.ParseUint(ref, 10, 64)
	return Result{ID: result}, err
}
