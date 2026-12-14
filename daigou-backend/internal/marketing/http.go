package marketing

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
	"github.com/fulldog/ktt/daigou-backend/internal/settings"
)

func Routes() []endpoint.Route {
	return []endpoint.Route{
		{Code: "C42", Method: "GET", Path: "/discount-rules", Name: "满件折扣", Handler: rules, Public: true},
		{Code: "C43", Method: "GET", Path: "/coupons", Name: "可领取券", Handler: coupons, Public: true},
		{Code: "C44", Method: "POST", Path: "/coupons/:id/claims", Name: "领券", Handler: claim},
		{Code: "C45", Method: "GET", Path: "/my/coupons", Name: "券包", Handler: wallet},
		{Code: "C46", Method: "GET", Path: "/points", Name: "积分及成长值", Handler: balance},
		{Code: "C47", Method: "GET", Path: "/points/records", Name: "权益流水", Handler: records},
		{Code: "C48", Method: "GET", Path: "/points/goods", Name: "兑换目录", Handler: goods, Public: true},
		{Code: "C49", Method: "POST", Path: "/points/goods/:id/exchanges", Name: "积分兑换券", Handler: exchange},
		{Code: "C50", Method: "GET", Path: "/activities", Name: "有效活动", Handler: activities, Public: true},
		{Code: "C51", Method: "GET", Path: "/activities/:id", Name: "活动详情", Handler: activity, Public: true},
		{Code: "A90", Method: "GET", Path: "/discount-rules", Name: "满件规则列表", Handler: adminRules},
		{Code: "A91", Method: "POST", Path: "/discount-rules", Name: "新增规则", Handler: createRule},
		{Code: "A92", Method: "PUT", Path: "/discount-rules/:id", Name: "修改规则", Handler: updateRule},
		{Code: "A93", Method: "DELETE", Path: "/discount-rules/:id", Name: "停用规则", Handler: stopRule},
		{Code: "A94", Method: "GET", Path: "/coupons", Name: "券模板列表", Handler: adminCoupons},
		{Code: "A95", Method: "POST", Path: "/coupons", Name: "新增券", Handler: createCoupon},
		{Code: "A96", Method: "PUT", Path: "/coupons/:id", Name: "修改券", Handler: updateCoupon},
		{Code: "A97", Method: "DELETE", Path: "/coupons/:id", Name: "停止发放", Handler: stopCoupon},
		{Code: "A98", Method: "GET", Path: "/activities", Name: "活动列表", Handler: adminActivities},
		{Code: "A99", Method: "POST", Path: "/activities", Name: "新增活动", Handler: createActivity},
		{Code: "A100", Method: "PUT", Path: "/activities/:id", Name: "修改活动", Handler: updateActivity},
		{Code: "A101", Method: "DELETE", Path: "/activities/:id", Name: "结束活动", Handler: stopActivity},
		{Code: "A102", Method: "GET", Path: "/points-goods", Name: "兑换品列表", Handler: adminGoods},
		{Code: "A103", Method: "POST", Path: "/points-goods", Name: "新增兑换品", Handler: createGoods},
		{Code: "A104", Method: "PUT", Path: "/points-goods/:id", Name: "修改兑换品", Handler: updateGoods},
		{Code: "A105", Method: "DELETE", Path: "/points-goods/:id", Name: "下架兑换品", Handler: stopGoods},
		{Code: "A106", Method: "GET", Path: "/points-exchanges", Name: "兑换记录", Handler: exchanges},
	}
}

var beijing = time.FixedZone("CST", 8*3600)

func active(db *gorm.DB, model any) *gorm.DB {
	rules, err := settings.Current(db)
	q := db.Model(model)
	if err != nil {
		q.AddError(err)
		return q
	}
	if !rules.MarketingEnabled {
		return q.Where("1 = 0")
	}
	now := db.NowFunc().UTC()
	return q.Where("enabled = ? AND starts_at <= ? AND ends_at > ?", true, now, now)
}

func (w *Window) present() {
	w.StartsAt, w.EndsAt = w.StartsAt.In(beijing), w.EndsAt.In(beijing)
}

func listRules(c *gin.Context, db *gorm.DB, public bool) (any, error) {
	q := db.Model(&DiscountRule{})
	if public {
		q = active(db, &DiscountRule{})
	}
	var rows []DiscountRule
	page, err := catalog.Paginate(c, q, &rows)
	if err != nil || len(rows) == 0 {
		return page, err
	}
	ids := make([]uint64, len(rows))
	byID := map[uint64]*DiscountRule{}
	for i := range rows {
		rows[i].present()
		ids[i], byID[rows[i].ID] = rows[i].ID, &rows[i]
	}
	var links []DiscountRuleProduct
	if err := db.Where("rule_id IN ?", ids).Order("product_id").Find(&links).Error; err != nil {
		return nil, err
	}
	for _, link := range links {
		r := byID[link.RuleID]
		r.ProductIDs = append(r.ProductIDs, link.ProductID)
	}
	return page, nil
}

func listCoupons(c *gin.Context, db *gorm.DB, public bool) (any, error) {
	q := db.Model(&Coupon{})
	if public {
		q = active(db, &Coupon{}).Where("issued < total AND source = ?", Claim)
	}
	var rows []Coupon
	page, err := catalog.Paginate(c, q, &rows)
	for i := range rows {
		rows[i].present()
	}
	return page, err
}

func activeActivities(db *gorm.DB) *gorm.DB {
	groups := db.Table("t_group").Select("id").Where("status = ? AND cutoff_at > ?", "open", db.NowFunc().UTC())
	return active(db, &Activity{}).Where("decision = ? AND group_id IN (?)", "", groups).
		Where("id IN (?)", liveProducts(db).Select("ap.activity_id"))
}

func fillProducts(db *gorm.DB, rows []Activity, public bool) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]uint64, len(rows))
	byID := map[uint64]*Activity{}
	for i := range rows {
		rows[i].present()
		ids[i], byID[rows[i].ID] = rows[i].ID, &rows[i]
	}
	if public {
		var live []struct {
			ActivityProduct
			Capacity
		}
		if err := liveProducts(db).Select("ap.*, "+capacityColumns).
			Where("ap.activity_id IN ?", ids).Order("ap.sku_id").Scan(&live).Error; err != nil {
			return err
		}
		for _, item := range live {
			item.Available = min(item.Available, item.remaining())
			a := byID[item.ActivityID]
			a.Products = append(a.Products, item.ActivityProduct)
		}
		return nil
	}
	var links []ActivityProduct
	if err := db.Where("activity_id IN ?", ids).Order("sku_id").Find(&links).Error; err != nil {
		return err
	}
	for _, item := range links {
		a := byID[item.ActivityID]
		a.Products = append(a.Products, item)
	}
	return nil
}

func listActivities(c *gin.Context, db *gorm.DB, public bool) (any, error) {
	q := db.Model(&Activity{})
	if public {
		q = activeActivities(db)
	}
	if raw, ok := c.GetQuery("group_id"); ok {
		id, err := strconv.ParseUint(raw, 10, 63)
		if err != nil || id == 0 {
			return nil, catalog.ErrInvalid
		}
		q = q.Where("group_id = ?", id)
	}
	var rows []Activity
	page, err := catalog.Paginate(c, q, &rows)
	if err != nil {
		return nil, err
	}
	return page, fillProducts(db, rows, public)
}

// @Summary C42 满件折扣
// @Tags 营销
// @Produce json
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]DiscountRule}}
// @Router /api/v1/discount-rules [get]
func rules(c *gin.Context, db *gorm.DB) (any, error) { return listRules(c, db, true) }

// @Summary C43 可领取券
// @Tags 营销
// @Produce json
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Coupon}}
// @Router /api/v1/coupons [get]
func coupons(c *gin.Context, db *gorm.DB) (any, error) { return listCoupons(c, db, true) }

// @Summary C44 领券
// @Tags 营销
// @Security UserBearer
// @Param id path int true "券模板 ID"
// @Param Idempotency-Key header string true "幂等键"
// @Success 200 {object} catalog.Response{data=UserCoupon}
// @Failure 400,403,404,409 {object} catalog.Response
// @Router /api/v1/coupons/{id}/claims [post]
func claim(c *gin.Context, db *gorm.DB) (any, error) { return acquire(c, db, false) }

// @Summary C45 本人券包
// @Tags 营销
// @Security UserBearer
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]UserCoupon}}
// @Router /api/v1/my/coupons [get]
func wallet(c *gin.Context, db *gorm.DB) (any, error) {
	uid := c.GetUint64("user_id")
	if uid == 0 {
		return nil, endpoint.ErrForbidden
	}
	var rows []UserCoupon
	page, err := catalog.Paginate(c, db.Model(&UserCoupon{}).Where("user_id = ?", uid).Order("created_at DESC"), &rows)
	now := db.NowFunc()
	for i := range rows {
		if rows[i].Status == Available && !now.Before(rows[i].ExpiresAt) {
			rows[i].Status = Expired
		}
		rows[i].ExpiresAt = rows[i].ExpiresAt.In(beijing)
	}
	return page, err
}

type Balance struct {
	Points        int64 `json:"points"`
	Growth        int64 `json:"growth"`
	PendingPoints int64 `json:"pending_points"`
	PendingGrowth int64 `json:"pending_growth"`
}

// @Summary C46 待生效、可用积分及成长值
// @Tags 营销
// @Security UserBearer
// @Success 200 {object} catalog.Response{data=Balance}
// @Router /api/v1/points [get]
func balance(c *gin.Context, db *gorm.DB) (any, error) {
	uid := c.GetUint64("user_id")
	if uid == 0 {
		return nil, endpoint.ErrForbidden
	}
	var out Balance
	err := db.Model(&member.User{}).Select(`points - COALESCE((SELECT SUM(remaining) FROM t_points_record WHERE user_id = ? AND asset_type = ? AND expires_at <= ?),0) AS points,
		growth, COALESCE((SELECT SUM(pending_delta) FROM t_points_record WHERE user_id = ? AND asset_type = ?),0) AS pending_points,
		COALESCE((SELECT SUM(pending_delta) FROM t_points_record WHERE user_id = ? AND asset_type = ?),0) AS pending_growth`,
		uid, points, db.NowFunc().UTC(), uid, points, uid, growth).Where("id = ?", uid).Take(&out).Error
	return out, err
}

// @Summary C47 权益流水
// @Tags 营销
// @Security UserBearer
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]PointsRecord}}
// @Router /api/v1/points/records [get]
func records(c *gin.Context, db *gorm.DB) (any, error) {
	uid := c.GetUint64("user_id")
	if uid == 0 {
		return nil, endpoint.ErrForbidden
	}
	q := db.Model(&PointsRecord{}).Omit("snapshot").Where("user_id = ? AND kind <> ?", uid, reserved).Order("created_at DESC")
	return catalog.Paginate(c, q, &[]PointsRecord{})
}

// @Summary C48 兑换目录
// @Tags 营销
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]PointsGoods}}
// @Router /api/v1/points/goods [get]
func goods(c *gin.Context, db *gorm.DB) (any, error) {
	templates := active(db, &Coupon{}).Select("id").Where("source = ? AND issued < total", Exchange)
	if templates.Error != nil {
		return nil, templates.Error
	}
	return catalog.Paginate(c, db.Model(&PointsGoods{}).Where("enabled = ? AND coupon_id IN (?)", true, templates), &[]PointsGoods{})
}

// @Summary C49 扣分并发券
// @Tags 营销
// @Security UserBearer
// @Param id path int true "兑换品 ID"
// @Param Idempotency-Key header string true "幂等键"
// @Success 200 {object} catalog.Response{data=PointsExchange}
// @Failure 400,403,404,409 {object} catalog.Response
// @Router /api/v1/points/goods/{id}/exchanges [post]
func exchange(c *gin.Context, db *gorm.DB) (any, error) { return acquire(c, db, true) }

func acquire(c *gin.Context, db *gorm.DB, redeeming bool) (any, error) {
	uid := c.GetUint64("user_id")
	if uid == 0 {
		return nil, endpoint.ErrForbidden
	}
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if key == "" || len(key) > 128 {
		return nil, catalog.ErrInvalid
	}
	if c.Request.ContentLength != 0 && c.Request.Body != http.NoBody {
		var body *struct{}
		if !request.Decode(c, &body) || body == nil {
			return nil, catalog.ErrInvalid
		}
	}
	action, object := "coupon.claim", "user_coupon"
	if redeeming {
		action, object = "points.exchange", "points_exchange"
	}
	req := foundation.Request{ActorType: "user", ActorID: uid, Operation: action, RequestKey: key, Payload: []byte(strconv.FormatUint(id, 10))}
	ref, err := foundation.Do(c.Request.Context(), db, req, func(tx *gorm.DB) (string, error) {
		// Check inside the callback so a replay of a committed claim or redemption
		// remains readable even after marketing has been turned off.
		if _, err := requireMarketing(tx); err != nil {
			return "", err
		}
		u, err := lockUser(tx, uid, true)
		if err != nil {
			return "", err
		}
		var out uint64
		var value any
		if redeeming {
			row, err := redeem(tx, &u, id)
			if err != nil {
				return "", err
			}
			out, value = row.ID, row
		} else {
			row, err := issue(tx, uid, id, Claim)
			if err != nil {
				return "", err
			}
			out, value = row.ID, row
		}
		summary, err := json.Marshal(value)
		if err != nil {
			return "", err
		}
		log := foundation.AuditLog{ActorType: "user", ActorID: uid, ObjectType: object, ObjectID: out, Action: action,
			AfterSummary: string(summary), TraceID: c.Writer.Header().Get(response.TraceHeader)}
		return strconv.FormatUint(out, 10), tx.Create(&log).Error
	})
	if err != nil {
		return nil, err
	}
	out, err := strconv.ParseUint(ref, 10, 64)
	if err != nil {
		return nil, err
	}
	q := db.Where("user_id = ?", uid)
	if redeeming {
		var row PointsExchange
		err = q.Take(&row, out).Error
		return row, err
	}
	var row UserCoupon
	err = q.Take(&row, out).Error
	row.ExpiresAt = row.ExpiresAt.In(beijing)
	return row, err
}

// @Summary C50 有效活动
// @Tags 营销
// @Param group_id query int false "预约团 ID"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Activity}}
// @Router /api/v1/activities [get]
func activities(c *gin.Context, db *gorm.DB) (any, error) { return listActivities(c, db, true) }

// @Summary C51 拼团条件或秒杀限额
// @Tags 营销
// @Param id path int true "活动 ID"
// @Success 200 {object} catalog.Response{data=Activity}
// @Router /api/v1/activities/{id} [get]
func activity(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	rows := make([]Activity, 1)
	if err := activeActivities(db).Take(&rows[0], id).Error; err != nil {
		return nil, err
	}
	if err := fillProducts(db, rows, true); err != nil {
		return nil, err
	}
	return rows[0], nil
}
