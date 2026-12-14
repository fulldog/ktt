package trade

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

func Routes(pay wxpay.Payments) []endpoint.Route {
	s := service{pay: pay}
	return []endpoint.Route{
		{Code: "C20", Method: "GET", Path: "/groups/:id/participants", Name: "有效报名统计", Public: true, Handler: participants},
		{Code: "C22", Method: "GET", Path: "/my/groups", Name: "我的团", Handler: myGroups},
		{Code: "C29", Method: "POST", Path: "/orders/preview", Name: "试算报价", Handler: preview},
		{Code: "C30", Method: "POST", Path: "/orders", Name: "创建订单", Handler: create},
		{Code: "C31", Method: "GET", Path: "/orders", Name: "我的订单", Handler: userOrders},
		{Code: "C32", Method: "GET", Path: "/orders/:id", Name: "本人订单详情", Handler: userDetail},
		{Code: "C33", Method: "POST", Path: "/orders/:id/cancel", Name: "取消未付单", Handler: s.cancel},
		{Code: "C34", Method: "POST", Path: "/orders/:id/pay", Name: "发起微信全款支付", Handler: s.prepay},
		{Code: "A51", Method: "GET", Path: "/orders", Name: "查询订单", Handler: adminOrders},
		{Code: "A52", Method: "GET", Path: "/orders/:id", Name: "查看订单详情", Handler: adminDetail},
		{Code: "A53", Method: "PATCH", Path: "/orders/:id/remark", Name: "修改订单内部备注", Handler: remark},
		{Code: "A55", Method: "GET", Path: "/payments", Name: "查询支付流水", Handler: payments},
	}
}

func local(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	at := t.In(beijing)
	return &at
}

func present(o Order) Order {
	o.CreatedAt = o.CreatedAt.In(beijing)
	o.ExpiresAt = o.ExpiresAt.In(beijing)
	o.PaidAt, o.CancelledAt, o.CompletedAt = local(o.PaidAt), local(o.CancelledAt), local(o.CompletedAt)
	return o
}

func (p *Payment) present() {
	p.CreatedAt = p.CreatedAt.In(beijing)
	p.SuccessTime = local(p.SuccessTime)
}

// @Summary C20 团内有效报名人数、件数及笔数
// @Tags 小程序订单
// @Param id path int true "团 ID"
// @Success 200 {object} catalog.Response{data=Counts}
// @Failure 400,404,500 {object} catalog.Response
// @Router /api/v1/groups/{id}/participants [get]
func participants(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	if _, err := group.PointIDs(db, id); err != nil {
		return nil, err
	}
	var n Counts
	err = db.Table("t_order AS o").Joins("JOIN t_order_item i ON i.order_id = o.id").
		Select("COUNT(DISTINCT o.user_id) AS participants,COUNT(DISTINCT o.id) AS orders,COALESCE(SUM(i.quantity-i.refunded_qty),0) AS quantity").
		Where("o.group_id = ? AND o.status IN ? AND i.quantity > i.refunded_qty", id, []string{Paid, Ready, Completed}).Scan(&n).Error
	return n, err
}

// @Summary C22 我参与或发起的团
// @Tags 小程序订单
// @Security UserBearer
// @Param role query string false "joined 或 created"
// @Param page query int false "页码"
// @Param page_size query int false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]group.Group}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /api/v1/my/groups [get]
func myGroups(c *gin.Context, db *gorm.DB) (any, error) {
	uid := c.GetUint64("user_id")
	q := db.Model(&group.Group{})
	switch c.DefaultQuery("role", "joined") {
	case "joined":
		q = q.Where("id IN (?)", db.Model(&Order{}).Select("group_id").Where("user_id = ? AND status IN ?", uid, []string{Paid, Ready, Completed}))
	case "created":
		q = q.Where("leader_id = ?", uid)
	default:
		return nil, catalog.ErrInvalid
	}
	var rows []group.Group
	page, err := catalog.Paginate(c, q.Order("created_at DESC"), &rows)
	for i, g := range rows {
		if g.Status == "open" && !db.NowFunc().Before(g.CutoffAt) {
			g.Status = "closed"
		}
		g.CreatedAt, g.ClosedAt = g.CreatedAt.In(beijing), local(g.ClosedAt)
		g.CutoffAt, g.PickupStart, g.PickupEnd = g.CutoffAt.In(beijing), g.PickupStart.In(beijing), g.PickupEnd.In(beijing)
		rows[i] = g
	}
	return page, err
}

// RBAC is applied by the router. Non-root accounts additionally require an
// explicit assignment; legacy unconfirmed point numbers never grant access.
func scope(c *gin.Context, db *gorm.DB, admin bool) (*gorm.DB, error) {
	q := db.Model(&Order{})
	if !admin {
		return q.Where("user_id = ?", c.GetUint64("user_id")), nil
	}
	var a struct {
		RoleCode      string
		PointAssigned bool
		PickupPointID uint64
	}
	err := db.Table("t_admin a").Select("r.code AS role_code,a.point_assigned,a.pickup_point_id").
		Joins("JOIN t_role r ON a.role_id = r.id").Where("a.id = ? AND a.enabled = ?", c.GetUint64("admin_id"), true).Take(&a).Error
	if err != nil {
		return nil, err
	}
	// Finance reconciles every point. Physical handover stays point-scoped.
	if a.RoleCode == "admin" || strings.HasSuffix(a.RoleCode, "finance") {
		return q, nil
	}
	if !a.PointAssigned || a.PickupPointID == 0 {
		return nil, endpoint.ErrForbidden
	}
	return q.Where("pickup_point_id = ?", a.PickupPointID), nil
}

func filterIDs(c *gin.Context, q *gorm.DB, names ...string) (*gorm.DB, error) {
	for _, name := range names {
		if raw, ok := c.GetQuery(name); ok {
			id, err := strconv.ParseUint(raw, 10, 63)
			if err != nil || id == 0 {
				return nil, catalog.ErrInvalid
			}
			q = q.Where(map[string]any{name: id})
		}
	}
	return q, nil
}

func window(c *gin.Context, q *gorm.DB) (*gorm.DB, error) {
	var from time.Time
	for _, key := range []string{"from", "to"} {
		if raw, ok := c.GetQuery(key); ok {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return nil, catalog.ErrInvalid
			}
			if key == "from" {
				from = t
				q = q.Where("created_at >= ?", t.UTC())
			} else {
				if !from.Before(t) {
					return nil, catalog.ErrInvalid
				}
				q = q.Where("created_at < ?", t.UTC())
			}
		}
	}
	return q, nil
}

func orderQuery(c *gin.Context, db *gorm.DB, admin bool) (*gorm.DB, error) {
	q, err := scope(c, db, admin)
	if err != nil {
		return nil, err
	}
	q, err = filterIDs(c, q, "group_id", "pickup_point_id")
	if err != nil {
		return nil, err
	}
	switch s := c.Query("status"); s {
	case "":
	case Pending, Paid, Ready, Completed, Cancelled:
		q = q.Where("status = ?", s)
	default:
		return nil, catalog.ErrInvalid
	}
	if no := c.Query("order_no"); no != "" {
		q = q.Where("order_no = ?", no)
	}
	if s := c.Query("refund_status"); s != "" {
		q = q.Where("refund_status = ?", s)
	}
	if admin {
		q, err = filterIDs(c, q, "user_id")
		if err != nil {
			return nil, err
		}
		switch c.Query("cancelled_group_pending_refund") {
		case "", "false":
		case "true":
			q = q.Where("group_id IN (?) AND paid_cents > refunded_cents", db.Model(&group.Group{}).Select("id").Where("status = ?", Cancelled))
		default:
			return nil, catalog.ErrInvalid
		}
	}
	return window(c, q)
}

// AdminOrderQuery exposes the same scope and filters as A51 for A54. The
// export handler must enforce its own operation grant and redact output.
func AdminOrderQuery(c *gin.Context, db *gorm.DB) (*gorm.DB, error) { return orderQuery(c, db, true) }

func list(c *gin.Context, db *gorm.DB, admin bool) (any, error) {
	q, err := orderQuery(c, db, admin)
	if err != nil {
		return nil, err
	}
	var rows []Order
	page, err := catalog.Paginate(c, q.Order("created_at DESC"), &rows)
	for i := range rows {
		rows[i] = present(rows[i])
	}
	return page, err
}

// @Summary C31 本人订单
// @Tags 小程序订单
// @Security UserBearer
// @Param status query string false "订单状态"
// @Param page query int false "页码"
// @Param page_size query int false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Order}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /api/v1/orders [get]
func userOrders(c *gin.Context, db *gorm.DB) (any, error) { return list(c, db, false) }

// @Summary A51 按团、点位、创建时间、订单和退款状态查询
// @Tags 后台订单
// @Security AdminBearer
// @Param group_id query int false "团 ID"
// @Param pickup_point_id query int false "点位 ID"
// @Param status query string false "订单状态"
// @Param refund_status query string false "退款状态"
// @Param cancelled_group_pending_refund query bool false "仅取消团未全退订单"
// @Param from query string false "创建时间（含，RFC3339）"
// @Param to query string false "创建时间（不含，RFC3339）"
// @Param page query int false "页码"
// @Param page_size query int false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Order}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/orders [get]
func adminOrders(c *gin.Context, db *gorm.DB) (any, error) { return list(c, db, true) }

type ItemView struct {
	Item
	DueQty int64 `json:"due_qty"`
}

type Detail struct {
	Order
	Items          []ItemView `json:"items"`
	Units          []Alloc    `json:"units"`
	Payment        *Payment   `json:"payment"`
	InternalRemark *string    `json:"remark,omitempty"`
}

func detail(c *gin.Context, db *gorm.DB, admin bool) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var d Detail
	err = db.Transaction(func(tx *gorm.DB) error {
		q, err := scope(c, tx, admin)
		if err != nil {
			return err
		}
		if err := q.Take(&d.Order, id).Error; err != nil {
			return err
		}
		d.Order = present(d.Order)
		if admin {
			d.InternalRemark = &d.Remark
		}
		var items []Item
		if err := tx.Where("order_id = ?", id).Order("sku_id").Find(&items).Error; err != nil {
			return err
		}
		for _, it := range items {
			due := int64(0)
			if d.Status == Paid || d.Status == Ready {
				due = it.Quantity - it.RefundedQty - it.DeliveredQty
			}
			d.Items = append(d.Items, ItemView{Item: it, DueQty: due})
		}
		if err := tx.Where("order_item_id IN (?)", tx.Model(&Item{}).Select("id").Where("order_id = ?", id)).
			Order("order_item_id,unit_seq").Find(&d.Units).Error; err != nil {
			return err
		}
		var p Payment
		if err := tx.Where("order_id = ?", id).Limit(1).Find(&p).Error; err != nil {
			return err
		}
		if p.ID != 0 {
			p.present()
			if !admin {
				p.TransactionID = nil
			}
			d.Payment = &p
		}
		return nil
	})
	return d, err
}

// @Summary C32 本人订单快照、付款、应交和退款进度
// @Tags 小程序订单
// @Security UserBearer
// @Param id path int true "订单 ID"
// @Success 200 {object} catalog.Response{data=Detail}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /api/v1/orders/{id} [get]
func userDetail(c *gin.Context, db *gorm.DB) (any, error) { return detail(c, db, false) }

// @Summary A52 订单资金与应交明细
// @Tags 后台订单
// @Security AdminBearer
// @Param id path int true "订单 ID"
// @Success 200 {object} catalog.Response{data=Detail}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/orders/{id} [get]
func adminDetail(c *gin.Context, db *gorm.DB) (any, error) { return detail(c, db, true) }

type RemarkRequest struct {
	Remark *string `json:"remark"`
}

// @Summary A53 修改订单内部备注
// @Tags 后台订单
// @Security AdminBearer
// @Accept json
// @Param id path int true "订单 ID"
// @Param body body RemarkRequest true "内部备注，空串清除"
// @Success 200 {object} catalog.Response{data=RemarkRequest}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/orders/{id}/remark [patch]
func remark(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var in RemarkRequest
	if !request.Decode(c, &in) || in.Remark == nil || utf8.RuneCountInString(*in.Remark) > 512 {
		return nil, catalog.ErrInvalid
	}
	*in.Remark = strings.TrimSpace(*in.Remark)
	err = db.Transaction(func(tx *gorm.DB) error {
		q, err := scope(c, tx, true)
		if err != nil {
			return err
		}
		var o Order
		if err := q.Clauses(writeLock).Take(&o, id).Error; err != nil {
			return err
		}
		if o.Remark == *in.Remark {
			return nil
		}
		before := len(o.Remark)
		if err := one(tx.Model(&o).Update("remark", *in.Remark)); err != nil {
			return err
		}
		return catalog.Audit(c, tx, "order", id, "order.remark", fmt.Sprintf("bytes=%d", before), fmt.Sprintf("bytes=%d", len(*in.Remark)))
	})
	return in, err
}

// @Summary A55 查支付流水与异常晚到款
// @Tags 后台订单
// @Security AdminBearer
// @Param order_id query int false "订单 ID"
// @Param out_trade_no query string false "商户单号"
// @Param transaction_id query string false "微信交易号"
// @Param status query string false "pending、success、closed"
// @Param late query bool false "异常晚到款"
// @Param from query string false "创建时间（含，RFC3339）"
// @Param to query string false "创建时间（不含，RFC3339）"
// @Param page query int false "页码"
// @Param page_size query int false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Payment}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/payments [get]
func payments(c *gin.Context, db *gorm.DB) (any, error) {
	orders, err := scope(c, db, true)
	if err != nil {
		return nil, err
	}
	orders, err = filterIDs(c, orders, "group_id", "pickup_point_id", "user_id")
	if err != nil {
		return nil, err
	}
	q, err := filterIDs(c, db.Model(&Payment{}).Where("order_id IN (?)", orders.Select("id")), "order_id")
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"out_trade_no", "transaction_id"} {
		if raw := c.Query(name); raw != "" {
			q = q.Where(map[string]any{name: raw})
		}
	}
	switch s := c.Query("status"); s {
	case "":
	case PaymentPending, PaymentSuccess, PaymentClosed:
		q = q.Where("status = ?", s)
	default:
		return nil, catalog.ErrInvalid
	}
	if raw, ok := c.GetQuery("late"); ok {
		if raw != "true" && raw != "false" {
			return nil, catalog.ErrInvalid
		}
		q = q.Where("late = ?", raw == "true")
	}
	q, err = window(c, q)
	if err != nil {
		return nil, err
	}
	var rows []Payment
	page, err := catalog.Paginate(c, q.Order("created_at DESC"), &rows)
	for i := range rows {
		rows[i].present()
	}
	return page, err
}
