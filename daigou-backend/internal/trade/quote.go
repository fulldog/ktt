package trade

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/marketing"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
	"github.com/fulldog/ktt/daigou-backend/internal/settings"
)

type Line struct {
	SKUID    uint64 `json:"sku_id"`
	Quantity int64  `json:"quantity"`
}

type Cart struct {
	GroupID       uint64 `json:"group_id"`
	PickupPointID uint64 `json:"pickup_point_id"`
	Items         []Line `json:"items"`
	UserCouponID  uint64 `json:"user_coupon_id"`
	RuleID        uint64 `json:"rule_id"`
	ActivityID    uint64 `json:"activity_id"`
}

type Submit struct {
	Cart
	QuoteVersion   string `json:"quote_version"`
	ConfirmedCents int64  `json:"confirmed_cents"`
}

type Quote struct {
	QuoteVersion string    `json:"quote_version"`
	ExpiresAt    time.Time `json:"expires_at"`
	Snapshot     Snapshot  `json:"snapshot"`
	Items        []Item    `json:"items"`
	marketing.Pricing
	input marketing.Input
}

func buyer(tx *gorm.DB, uid uint64) (member.User, error) {
	var u member.User
	if uid == 0 {
		return u, endpoint.ErrForbidden
	}
	if err := tx.Clauses(writeLock).Take(&u, uid).Error; err != nil {
		return u, err
	}
	if u.Blacklisted {
		return u, endpoint.ErrForbidden
	}
	return u, nil
}

func lines(tx *gorm.DB, cart Cart) ([]Item, error) {
	if len(cart.Items) == 0 || len(cart.Items) > 500 {
		return nil, catalog.ErrInvalid
	}
	ids := make([]uint64, 0, len(cart.Items))
	qty := map[uint64]int64{}
	for _, v := range cart.Items {
		if v.SKUID == 0 || v.SKUID > math.MaxInt64 || v.Quantity <= 0 || qty[v.SKUID] != 0 {
			return nil, catalog.ErrInvalid
		}
		ids = append(ids, v.SKUID)
		qty[v.SKUID] = v.Quantity
	}
	type offer struct {
		Item
		Remaining int64
	}
	var rows []offer
	err := tx.Table("t_group_item AS gi").Clauses(readLock).
		Select(`gi.sku_id,gi.product_id,p.name AS product_name,s.spec_key,s.price_cents AS list_price_cents,
		gi.price_cents,CASE WHEN s.available < gi.limit_qty-gi.reserved_qty-gi.sold_qty THEN s.available
		ELSE gi.limit_qty-gi.reserved_qty-gi.sold_qty END AS remaining`).
		Joins("JOIN t_product p ON p.id = gi.product_id AND p.published = ? AND p.deleted_at IS NULL", true).
		Joins("JOIN t_sku s ON s.id = gi.sku_id AND s.product_id = p.id AND s.active = ?", true).
		Where("gi.group_id = ? AND gi.sku_id IN ?", cart.GroupID, ids).Order("gi.sku_id").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) != len(ids) {
		return nil, catalog.ErrConflict
	}
	var products []uint64
	for _, r := range rows {
		products = append(products, r.ProductID)
	}
	var specs []struct {
		GroupID, ValueID uint64
		Name, Value      string
	}
	if err := tx.Table("t_spec_group AS g").Clauses(readLock).
		Select("g.id AS group_id,v.id AS value_id,g.name,v.value").
		Joins("JOIN t_spec_value v ON v.spec_group_id = g.id").Where("g.product_id IN ?", products).Find(&specs).Error; err != nil {
		return nil, err
	}
	labels := make(map[string]string, len(specs))
	for _, s := range specs {
		labels[fmt.Sprintf("%d:%d", s.GroupID, s.ValueID)] = s.Name + ":" + s.Value
	}
	items := make([]Item, len(rows))
	for i, r := range rows {
		if qty[r.SKUID] > r.Remaining {
			return nil, catalog.ErrConflict
		}
		var parts []string
		for _, key := range strings.Split(strings.Trim(r.SpecKey, "|"), "|") {
			if label := labels[key]; label != "" {
				parts = append(parts, label)
			}
		}
		items[i] = r.Item
		items[i].Spec = strings.Join(parts, " / ")
		items[i].Quantity = qty[r.SKUID]
	}
	return items, nil
}

// A quote is an optimistic comparison, never a bearer credential. Rebuild all
// terms on submit. Bind prices and labels, not inventory versions: concurrent
// reservations are valid while the actual remaining quantity suffices.
func buildQuote(tx *gorm.DB, uid uint64, cart Cart, submitted string) (Quote, error) {
	var q Quote
	g, err := group.LockForTrade(tx, cart.GroupID, cart.PickupPointID)
	if err != nil {
		return q, err
	}
	if _, err := buyer(tx, uid); err != nil {
		return q, err
	}
	rules, err := settings.Current(tx)
	if err != nil {
		return q, err
	}
	if !rules.OrdersEnabled {
		return q, catalog.ErrConflict
	}
	q.Snapshot = Snapshot{Title: g.Title, GroupVersion: g.Version, MinQuantity: g.MinQuantity, Rules: rules,
		CutoffAt: g.CutoffAt.In(beijing), PickupStart: g.PickupStart.In(beijing), PickupEnd: g.PickupEnd.In(beijing), PickupNote: g.PickupNote}
	if err := tx.Clauses(readLock).Where("enabled = ?", true).Take(&q.Snapshot.Point, cart.PickupPointID).Error; err != nil {
		return q, err
	}
	q.Items, err = lines(tx, cart)
	if err != nil {
		return q, err
	}
	q.input = marketing.Input{Enabled: rules.MarketingEnabled, UserID: uid, GroupID: g.ID, UserCouponID: cart.UserCouponID,
		RuleID: cart.RuleID, ActivityID: cart.ActivityID}
	bySKU := map[uint64]*Item{}
	for i, it := range q.Items {
		q.input.Lines = append(q.input.Lines, marketing.Line{SKUID: it.SKUID, ProductID: it.ProductID, PriceCents: it.PriceCents, Qty: it.Quantity})
		bySKU[it.SKUID] = &q.Items[i]
	}
	q.Pricing, err = marketing.Quote(tx, q.input)
	if err != nil {
		return q, err
	}
	if q.PayableCents <= 0 || q.PayableCents > math.MaxInt32 {
		return q, catalog.ErrConflict
	}
	q.Snapshot.PromotionVersion = q.RuleVersion
	for _, unit := range q.Units {
		it := bySKU[unit.SKUID]
		it.NetCents += unit.NetCents
		it.DiscountCents += unit.DiscountCents
	}
	now := tx.NowFunc()
	deadline := min(now.Add(5*time.Minute).Unix(), g.CutoffAt.Unix())
	if submitted != "" {
		raw, _, _ := strings.Cut(submitted, ".")
		exp, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || exp > deadline {
			return q, catalog.ErrConflict
		}
		deadline = exp
	}
	if deadline <= now.Unix() {
		return q, catalog.ErrConflict
	}
	q.ExpiresAt = time.Unix(deadline, 0).In(beijing)
	raw, err := json.Marshal(q)
	if err != nil {
		return q, err
	}
	q.QuoteVersion = fmt.Sprintf("%d.%s.%x", deadline, q.Version, sha256.Sum256(raw))
	if submitted != "" && submitted != q.QuoteVersion {
		return q, catalog.ErrConflict
	}
	return q, nil
}

// @Summary C29 试算订单（只读）
// @Tags 小程序订单
// @Security UserBearer
// @Accept json
// @Produce json
// @Param body body Cart true "团、点位、商品及可选优惠"
// @Success 200 {object} catalog.Response{data=Quote}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /api/v1/orders/preview [post]
func preview(c *gin.Context, db *gorm.DB) (any, error) {
	var cart Cart
	if !request.Decode(c, &cart) {
		return nil, catalog.ErrInvalid
	}
	var q Quote
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		q, err = buildQuote(tx, c.GetUint64("user_id"), cart, "")
		return err
	})
	return q, err
}

func saveItems(tx *gorm.DB, o Order, q Quote) error {
	source, id := "none", uint64(0)
	switch {
	case o.UserCouponID != 0:
		source, id = "coupon", o.UserCouponID
	case o.RuleID != 0:
		source, id = "rule", o.RuleID
	case o.ActivityID != 0:
		source, id = "activity", o.ActivityID
	}
	for i := range q.Items {
		q.Items[i].OrderID = o.ID
	}
	if err := tx.CreateInBatches(&q.Items, 40).Error; err != nil {
		return err
	}
	itemIDs := map[uint64]uint64{}
	for _, it := range q.Items {
		itemIDs[it.SKUID] = it.ID
	}
	units := make([]Alloc, len(q.Units))
	for i, v := range q.Units {
		units[i] = Alloc{OrderItemID: itemIDs[v.SKUID], UnitSeq: v.Seq, NetCents: v.NetCents, DiscountCents: v.DiscountCents, Source: source, SourceID: id}
	}
	if err := tx.CreateInBatches(&units, 100).Error; err != nil {
		return err
	}
	if err := moveStock(tx, o, q.Items, reserve, ""); err != nil {
		return err
	}
	return group.MarkTraded(tx, o.GroupID)
}

func createOrder(tx *gorm.DB, uid uint64, in Submit, trace string) (string, error) {
	q, err := buildQuote(tx, uid, in.Cart, in.QuoteVersion)
	if err != nil {
		return "", err
	}
	if in.ConfirmedCents != q.PayableCents {
		return "", catalog.ErrConflict
	}
	var nonce [14]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	r := q.Snapshot.Rules
	expires := tx.NowFunc().UTC().Add(time.Duration(r.PaymentMinutes) * time.Minute)
	if q.Snapshot.CutoffAt.Before(expires) {
		expires = q.Snapshot.CutoffAt.UTC()
	}
	o := Order{UserID: uid, GroupID: in.GroupID, PickupPointID: in.PickupPointID, OrderNo: fmt.Sprintf("DG%X", nonce),
		Status: Pending, RefundStatus: RefundNone, OriginalCents: q.OriginalCents, DiscountCents: q.DiscountCents, PayableCents: q.PayableCents,
		MarketingEnabled: r.MarketingEnabled, UserCouponID: in.UserCouponID, RuleID: in.RuleID, ActivityID: in.ActivityID,
		QuoteVersion: q.QuoteVersion, Snapshot: q.Snapshot, ExpiresAt: expires.Truncate(time.Second)}
	if err := tx.Create(&o).Error; err != nil {
		return "", err
	}
	// The embedded marketing version was compared as part of the entire quote.
	pricing, err := marketing.Reserve(tx, o.ID, q.input, strings.Split(in.QuoteVersion, ".")[1])
	if err != nil {
		return "", err
	}
	if pricing.PayableCents != in.ConfirmedCents {
		return "", catalog.ErrConflict
	}
	if err := saveItems(tx, o, q); err != nil {
		return "", err
	}
	if !tx.NowFunc().Before(q.ExpiresAt) || !tx.NowFunc().Before(o.ExpiresAt) {
		return "", catalog.ErrConflict
	}
	return o.OrderNo, audit(tx, "user", uid, o.ID, "order.create", "", Pending, trace)
}

func audit(tx *gorm.DB, kind string, actor, id uint64, action, before, after, trace string) error {
	return tx.Create(&foundation.AuditLog{ActorType: kind, ActorID: actor, ObjectType: "order", ObjectID: id,
		Action: action, BeforeSummary: before, AfterSummary: after, TraceID: trace}).Error
}

// @Summary C30 按已确认报价创建待付订单
// @Tags 小程序订单
// @Security UserBearer
// @Accept json
// @Produce json
// @Param Idempotency-Key header string true "同用户同键异参拒绝"
// @Param body body Submit true "C29 原请求及 quote_version、confirmed_cents"
// @Success 200 {object} catalog.Response{data=Order}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /api/v1/orders [post]
func create(c *gin.Context, db *gorm.DB) (any, error) {
	var in Submit
	if !request.Decode(c, &in) || in.QuoteVersion == "" || in.ConfirmedCents <= 0 {
		return nil, catalog.ErrInvalid
	}
	uid := c.GetUint64("user_id")
	payload, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	ref, err := foundation.Do(c.Request.Context(), db, foundation.Request{ActorType: "user", ActorID: uid, Operation: "C30",
		RequestKey: strings.TrimSpace(c.GetHeader("Idempotency-Key")), Payload: payload}, func(tx *gorm.DB) (string, error) {
		return createOrder(tx, uid, in, c.Writer.Header().Get(response.TraceHeader))
	})
	if err != nil {
		return nil, err
	}
	var o Order
	err = db.Where("order_no = ? AND user_id = ?", ref, uid).Take(&o).Error
	return present(o), err
}
