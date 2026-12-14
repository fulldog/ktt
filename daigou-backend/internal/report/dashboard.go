package report

import (
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/trade"
)

// Summary is the A75 dashboard metric payload. Monetary values are in cents.
type Summary struct {
	From                    *time.Time `json:"from,omitempty"`
	To                      *time.Time `json:"to,omitempty"`
	GroupID                 uint64     `json:"group_id,omitempty"`
	PickupPointID           uint64     `json:"pickup_point_id,omitempty"`
	PaidOrders              int64      `json:"paid_orders"`
	CancelledOrders         int64      `json:"cancelled_orders"`
	FullRefundOrders        int64      `json:"full_refund_orders"`
	Participants            int64      `json:"participants"`
	PaidCents               int64      `json:"paid_cents"`
	RefundedCents           int64      `json:"refunded_cents"`
	RefundCount             int64      `json:"refund_count"`
	NetCents                int64      `json:"net_cents"`
	VerifiedOrders          int64      `json:"verified_orders"`
	VerifiedQuantity        int64      `json:"verified_quantity"`
	PendingPickupOrders     int64      `json:"pending_pickup_orders"`
	PendingPickupQuantity   int64      `json:"pending_pickup_quantity"`
	ReconciliationOpenCount int64      `json:"reconciliation_open_count"`
}

// @Summary A75 订单、金额、人数和交接经营统计
// @Tags 后台报表
// @Security AdminBearer
// @Produce json
// @Param from query string false "统计开始时间（含，RFC3339）"
// @Param to query string false "统计结束时间（不含，RFC3339）"
// @Param group_id query int false "团 ID"
// @Param pickup_point_id query int false "点位 ID"
// @Success 200 {object} catalog.Response{data=Summary}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/dashboard/summary [get]
func summary(c *gin.Context, db *gorm.DB) (any, error) {
	sc, err := authorize(c, db, "A75")
	if err != nil {
		return nil, err
	}
	w, err := parseWindow(c)
	if err != nil {
		return nil, err
	}
	groupID, err := parseOptionalID(c, "group_id")
	if err != nil {
		return nil, err
	}
	reqPointID, err := parseOptionalID(c, "pickup_point_id")
	if err != nil {
		return nil, err
	}

	out := Summary{
		GroupID:       groupID,
		PickupPointID: reqPointID,
	}
	if w.from != nil {
		t := w.from.In(beijing)
		out.From = &t
	}
	if w.to != nil {
		t := w.to.In(beijing)
		out.To = &t
	}

	effectivePointID := reqPointID
	if !sc.crossPoint {
		if reqPointID != 0 && reqPointID != sc.pointID {
			return out, nil
		}
		effectivePointID = sc.pointID
		out.PickupPointID = sc.pointID
	}

	hasOrder := db.Migrator().HasTable("t_order")
	hasOrderItem := db.Migrator().HasTable("t_order_item")

	if hasOrder {
		if err := queryOrderCounts(db, w, groupID, effectivePointID, &out); err != nil {
			return nil, err
		}
	}
	if hasOrder && hasOrderItem {
		if err := queryParticipantsAndPending(db, w, groupID, effectivePointID, &out); err != nil {
			return nil, err
		}
	}
	if hasOrder && db.Migrator().HasTable("t_payment") {
		if err := queryPaidCents(db, w, groupID, effectivePointID, &out); err != nil {
			return nil, err
		}
	}
	if hasOrder && db.Migrator().HasTable("t_refund") {
		if err := queryRefunds(db, w, groupID, effectivePointID, &out); err != nil {
			return nil, err
		}
	}
	out.NetCents = out.PaidCents - out.RefundedCents

	if hasOrder && db.Migrator().HasTable("t_verification") {
		if err := queryVerifications(db, w, groupID, effectivePointID, hasOrderItem, &out); err != nil {
			return nil, err
		}
	}
	if db.Migrator().HasTable("t_reconciliation_detail") {
		if err := queryReconciliationOpen(db, w, sc.crossPoint, effectivePointID, &out); err != nil {
			return nil, err
		}
	}

	return out, nil
}

func applyOrderScope(q *gorm.DB, alias string, groupID, pointID uint64) *gorm.DB {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	if groupID != 0 {
		q = q.Where(prefix+"group_id = ?", groupID)
	}
	if pointID != 0 {
		q = q.Where(prefix+"pickup_point_id = ?", pointID)
	}
	return q
}

func queryOrderCounts(db *gorm.DB, w timeWindow, groupID, pointID uint64, out *Summary) error {
	paidQ := applyOrderScope(db.Table("t_order"), "", groupID, pointID).Where("paid_at IS NOT NULL")
	paidQ = w.apply(paidQ, "paid_at")
	if err := paidQ.Count(&out.PaidOrders).Error; err != nil {
		return err
	}

	cancelQ := applyOrderScope(db.Table("t_order"), "", groupID, pointID).Where("status = ?", trade.Cancelled)
	cancelQ = w.apply(cancelQ, "COALESCE(cancelled_at, updated_at)")
	if err := cancelQ.Count(&out.CancelledOrders).Error; err != nil {
		return err
	}

	fullRefQ := applyOrderScope(db.Table("t_order"), "", groupID, pointID).Where("refund_status = ?", trade.RefundFull)
	fullRefQ = w.apply(fullRefQ, "COALESCE(cancelled_at, updated_at)")
	if err := fullRefQ.Count(&out.FullRefundOrders).Error; err != nil {
		return err
	}
	return nil
}

func queryParticipantsAndPending(db *gorm.DB, w timeWindow, groupID, pointID uint64, out *Summary) error {
	// Effective participants: deduplicated by user_id across all matching orders/groups.
	partQ := applyOrderScope(db.Table("t_order AS o"), "o", groupID, pointID).
		Joins("JOIN t_order_item i ON i.order_id = o.id").
		Where("o.status IN ? AND i.quantity > i.refunded_qty AND o.paid_at IS NOT NULL",
			[]string{trade.Paid, trade.Ready, trade.Completed})
	partQ = w.apply(partQ, "o.paid_at")
	if err := partQ.Select("COUNT(DISTINCT o.user_id)").Scan(&out.Participants).Error; err != nil {
		return err
	}

	// Pending pickup is a point-in-time balance at query time (not windowed by from/to).
	var pending struct {
		Orders   int64
		Quantity int64
	}
	pendQ := applyOrderScope(db.Table("t_order AS o"), "o", groupID, pointID).
		Joins("JOIN t_order_item i ON i.order_id = o.id").
		Where("o.status IN ? AND (i.quantity - i.refunded_qty - i.delivered_qty) > 0",
			[]string{trade.Paid, trade.Ready}).
		Select("COUNT(DISTINCT o.id) AS orders, COALESCE(SUM(i.quantity - i.refunded_qty - i.delivered_qty), 0) AS quantity")
	if err := pendQ.Scan(&pending).Error; err != nil {
		return err
	}
	out.PendingPickupOrders = pending.Orders
	out.PendingPickupQuantity = pending.Quantity
	return nil
}

func queryPaidCents(db *gorm.DB, w timeWindow, groupID, pointID uint64, out *Summary) error {
	q := applyOrderScope(db.Table("t_payment AS p"), "o", groupID, pointID).
		Joins("JOIN t_order o ON o.id = p.order_id").
		Where("p.status = ? AND p.success_time IS NOT NULL", trade.PaymentSuccess)
	q = w.apply(q, "p.success_time")
	return q.Select("COALESCE(SUM(p.amount_cents), 0)").Scan(&out.PaidCents).Error
}

func queryRefunds(db *gorm.DB, w timeWindow, groupID, pointID uint64, out *Summary) error {
	if !db.Migrator().HasColumn("t_refund", "order_id") ||
		!db.Migrator().HasColumn("t_refund", "amount_cents") ||
		!db.Migrator().HasColumn("t_refund", "success_time") {
		return nil
	}
	var res struct {
		Count int64
		Total int64
	}
	q := applyOrderScope(db.Table("t_refund AS r"), "o", groupID, pointID).
		Joins("JOIN t_order o ON o.id = r.order_id").
		Where("r.success_time IS NOT NULL")
	if db.Migrator().HasColumn("t_refund", "status") {
		q = q.Where("r.status = ?", "success")
	}
	q = w.apply(q, "r.success_time")
	if err := q.Select("COUNT(*) AS count, COALESCE(SUM(r.amount_cents), 0) AS total").Scan(&res).Error; err != nil {
		return err
	}
	out.RefundCount = res.Count
	out.RefundedCents = res.Total
	return nil
}

func queryVerifications(db *gorm.DB, w timeWindow, groupID, pointID uint64, hasOrderItem bool, out *Summary) error {
	if !db.Migrator().HasColumn("t_verification", "success_order_id") {
		return nil
	}
	timeCol := verificationTimeColumn(db)
	if timeCol == "" {
		return nil
	}

	qtyCol := ""
	switch {
	case db.Migrator().HasColumn("t_verification", "quantity"):
		qtyCol = "v.quantity"
	case db.Migrator().HasColumn("t_verification", "delivered_qty"):
		qtyCol = "v.delivered_qty"
	}

	if qtyCol != "" {
		var res struct {
			Orders   int64
			Quantity int64
		}
		q := applyOrderScope(db.Table("t_verification AS v"), "o", groupID, pointID).
			Joins("JOIN t_order o ON o.id = v.success_order_id").
			Where("v.success_order_id IS NOT NULL")
		q = w.apply(q, "v."+timeCol)
		if err := q.Select("COUNT(DISTINCT v.success_order_id) AS orders, COALESCE(SUM(" + qtyCol + "), 0) AS quantity").
			Scan(&res).Error; err != nil {
			return err
		}
		out.VerifiedOrders = res.Orders
		out.VerifiedQuantity = res.Quantity
		return nil
	}

	// Fallback when t_verification does not store quantity directly: count distinct
	// verified orders and sum delivered_qty from t_order_item separately.
	q := applyOrderScope(db.Table("t_verification AS v"), "o", groupID, pointID).
		Joins("JOIN t_order o ON o.id = v.success_order_id").
		Where("v.success_order_id IS NOT NULL")
	q = w.apply(q, "v."+timeCol)
	if err := q.Select("COUNT(DISTINCT v.success_order_id)").Scan(&out.VerifiedOrders).Error; err != nil {
		return err
	}
	if !hasOrderItem || out.VerifiedOrders == 0 {
		return nil
	}
	qtyQ := applyOrderScope(db.Table("t_verification AS v"), "o", groupID, pointID).
		Joins("JOIN t_order o ON o.id = v.success_order_id").
		Joins("JOIN t_order_item i ON i.order_id = o.id").
		Where("v.success_order_id IS NOT NULL")
	qtyQ = w.apply(qtyQ, "v."+timeCol)
	return qtyQ.Select("COALESCE(SUM(i.delivered_qty), 0)").Scan(&out.VerifiedQuantity).Error
}

func queryReconciliationOpen(db *gorm.DB, w timeWindow, crossPoint bool, pointID uint64, out *Summary) error {
	hasPointCol := db.Migrator().HasColumn("t_reconciliation_detail", "pickup_point_id")
	if !crossPoint && !hasPointCol {
		return nil
	}
	q := db.Table("t_reconciliation_detail")
	if pointID != 0 {
		if !hasPointCol {
			return nil
		}
		q = q.Where("pickup_point_id = ?", pointID)
	}
	switch {
	case db.Migrator().HasColumn("t_reconciliation_detail", "status"):
		q = q.Where("status <> ?", "resolved")
	case db.Migrator().HasColumn("t_reconciliation_detail", "review_result"):
		q = q.Where("review_result = '' OR review_result IS NULL")
	default:
		return nil
	}
	if db.Migrator().HasColumn("t_reconciliation_detail", "created_at") {
		q = w.apply(q, "created_at")
	}
	return q.Count(&out.ReconciliationOpenCount).Error
}
