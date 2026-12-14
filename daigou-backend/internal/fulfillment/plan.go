package fulfillment

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/trade"
)

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// GeneratePurchasePlans snapshots a closed, formed group into one versioned
// purchase plan per pickup point. Calling it repeatedly keeps the existing
// valid version without duplicating plans.
func GeneratePurchasePlans(tx *gorm.DB, groupID uint64) ([]PurchasePlan, error) {
	if err := transaction(tx); err != nil {
		return nil, err
	}
	if !validID(groupID) {
		return nil, catalog.ErrInvalid
	}
	if err := trade.CheckProcurement(tx, groupID); err != nil {
		return nil, err
	}
	var g group.Group
	if err := tx.Clauses(writeLock).Take(&g, groupID).Error; err != nil {
		return nil, err
	}
	var orders []trade.Order
	if err := tx.Clauses(writeLock).
		Where("group_id = ? AND status IN ?", groupID, []string{trade.Paid, trade.Ready, trade.Completed}).
		Order("id").Find(&orders).Error; err != nil {
		return nil, err
	}
	if len(orders) == 0 {
		return nil, catalog.ErrConflict
	}
	orderIDs := make([]uint64, len(orders))
	orderByID := make(map[uint64]trade.Order, len(orders))
	pointSet := map[uint64]bool{}
	for i, o := range orders {
		orderIDs[i] = o.ID
		orderByID[o.ID] = o
		pointSet[o.PickupPointID] = true
	}
	var items []trade.Item
	if err := tx.Clauses(writeLock).
		Where("order_id IN ?", orderIDs).
		Order("order_id, sku_id").Find(&items).Error; err != nil {
		return nil, err
	}

	var existing []PurchasePlan
	if err := tx.Clauses(writeLock).Where("group_id = ?", groupID).Order("pickup_point_id, version").Find(&existing).Error; err != nil {
		return nil, err
	}
	existingByPoint := make(map[uint64]PurchasePlan, len(existing))
	for _, p := range existing {
		existingByPoint[p.PickupPointID] = p
	}

	points := make([]uint64, 0, len(pointSet))
	for pid := range pointSet {
		points = append(points, pid)
	}
	slices.Sort(points)

	itemsByPoint := make(map[uint64][]trade.Item, len(points))
	for _, it := range items {
		due := it.Quantity - it.RefundedQty
		if due <= 0 {
			continue
		}
		o := orderByID[it.OrderID]
		itemsByPoint[o.PickupPointID] = append(itemsByPoint[o.PickupPointID], it)
	}

	out := make([]PurchasePlan, 0, len(points))
	for _, pid := range points {
		if p, ok := existingByPoint[pid]; ok {
			out = append(out, p.present())
			continue
		}
		pointItems := itemsByPoint[pid]
		if len(pointItems) == 0 {
			continue
		}
		plan := PurchasePlan{
			GroupID:       groupID,
			PickupPointID: pid,
			Version:       1,
			CutoffAt:      g.CutoffAt.UTC(),
			Status:        PlanPending,
		}
		if err := tx.Create(&plan).Error; err != nil {
			return nil, err
		}
		planItems := make([]PurchasePlanItem, 0, len(pointItems))
		for _, it := range pointItems {
			planItems = append(planItems, PurchasePlanItem{
				PlanID:      plan.ID,
				OrderID:     it.OrderID,
				OrderItemID: it.ID,
				SKUID:       it.SKUID,
				ProductID:   it.ProductID,
				ProductName: it.ProductName,
				Spec:        it.Spec,
				OriginalQty: it.Quantity - it.RefundedQty,
			})
		}
		if err := tx.Create(&planItems).Error; err != nil {
			return nil, err
		}
		out = append(out, plan.present())
	}
	if len(out) == 0 {
		return nil, catalog.ErrConflict
	}
	return out, nil
}

// Tick snapshots eligible closed+formed groups that do not yet have purchase plans.
func Tick(ctx context.Context, db *gorm.DB) error {
	db = db.WithContext(ctx)
	var groupIDs []uint64
	err := db.Table("t_group").
		Where("status = ? AND decision = ? AND id NOT IN (?)",
			"closed", "success", db.Model(&PurchasePlan{}).Select("group_id")).
		Order("id").Limit(100).Pluck("id", &groupIDs).Error
	if err != nil {
		return err
	}
	for _, gid := range groupIDs {
		err := db.Transaction(func(tx *gorm.DB) error {
			_, err := GeneratePurchasePlans(tx, gid)
			return err
		})
		if err != nil && !errors.Is(err, catalog.ErrConflict) {
			return err
		}
	}
	return nil
}

// SettleShortageAdjustment binds a succeeded refund item to a confirmed
// shortage adjustment so the same short-stock unit is never deducted twice.
func SettleShortageAdjustment(tx *gorm.DB, eventNo, refundNo string, refundItemID uint64) error {
	if err := transaction(tx); err != nil {
		return err
	}
	eventNo = strings.TrimSpace(eventNo)
	refundNo = strings.TrimSpace(refundNo)
	if eventNo == "" || refundNo == "" || !validID(refundItemID) {
		return catalog.ErrInvalid
	}
	var ref PurchaseAdjustment
	if err := tx.Where("event_no = ?", foundation.Key(eventNo)).Take(&ref).Error; err != nil {
		return err
	}
	if ref.OrderItemID == 0 || ref.Kind != AdjShortage {
		return catalog.ErrConflict
	}
	var item trade.Item
	if err := tx.Select("order_id").Take(&item, ref.OrderItemID).Error; err != nil {
		return err
	}
	if _, _, _, err := trade.LockOrder(tx, item.OrderID); err != nil {
		return err
	}
	var adj PurchaseAdjustment
	if err := tx.Clauses(writeLock).Take(&adj, ref.ID).Error; err != nil {
		return err
	}
	if adj.Status == AdjStatusSettled {
		if adj.RefundNo == refundNo && adj.RefundItemID != nil && *adj.RefundItemID == refundItemID {
			return nil
		}
		return catalog.ErrConflict
	}
	if adj.Status != AdjStatusConfirmed {
		return catalog.ErrConflict
	}
	return one(tx.Model(&adj).Where("status = ?", AdjStatusConfirmed).Updates(map[string]any{
		"status":         AdjStatusSettled,
		"refund_no":      refundNo,
		"refund_item_id": refundItemID,
	}))
}

type PlanSKUSummary struct {
	SKUID               uint64 `json:"sku_id"`
	ProductID           uint64 `json:"product_id"`
	ProductName         string `json:"product_name"`
	Spec                string `json:"spec"`
	OriginalQty         int64  `json:"original_qty"`
	AdjustedQty         int64  `json:"adjusted_qty"`
	RequiredQty         int64  `json:"required_qty"`
	ReportedShortageQty int64  `json:"reported_shortage_qty"`
	ArrivedQualifiedQty int64  `json:"arrived_qualified_qty"`
	DeliveredQty        int64  `json:"delivered_qty"`
}

type PlanDetail struct {
	PurchasePlan
	Items       []PurchasePlanItem   `json:"items"`
	Summary     []PlanSKUSummary     `json:"summary"`
	Adjustments []PurchaseAdjustment `json:"adjustments"`
}

func buildPlanDetail(tx *gorm.DB, plan PurchasePlan) (PlanDetail, error) {
	var items []PurchasePlanItem
	if err := tx.Where("plan_id = ?", plan.ID).Order("sku_id, order_item_id").Find(&items).Error; err != nil {
		return PlanDetail{}, err
	}
	var adjs []PurchaseAdjustment
	if err := tx.Where("plan_id = ?", plan.ID).Order("id").Find(&adjs).Error; err != nil {
		return PlanDetail{}, err
	}
	for i := range adjs {
		adjs[i] = adjs[i].present()
	}

	// Arrived qualified qty for (group_id, pickup_point_id) by sku_id.
	var arrivedRows []struct {
		SKUID uint64 `gorm:"column:sku_id"`
		Qty   int64  `gorm:"column:qty"`
	}
	if err := tx.Table("t_arrival_item AS ai").
		Joins("JOIN t_arrival a ON a.id = ai.arrival_id").
		Select("ai.sku_id, COALESCE(SUM(ai.qualified_qty),0) AS qty").
		Where("a.group_id = ? AND a.pickup_point_id = ?", plan.GroupID, plan.PickupPointID).
		Group("ai.sku_id").Scan(&arrivedRows).Error; err != nil {
		return PlanDetail{}, err
	}
	arrivedBySKU := make(map[uint64]int64, len(arrivedRows))
	for _, r := range arrivedRows {
		arrivedBySKU[r.SKUID] = r.Qty
	}

	// Delivered qty from order items linked to this plan.
	orderItemIDs := make([]uint64, len(items))
	for i, it := range items {
		orderItemIDs[i] = it.OrderItemID
	}
	deliveredBySKU := map[uint64]int64{}
	if len(orderItemIDs) > 0 {
		var orderItems []trade.Item
		if err := tx.Where("id IN ?", orderItemIDs).Find(&orderItems).Error; err != nil {
			return PlanDetail{}, err
		}
		for _, oi := range orderItems {
			deliveredBySKU[oi.SKUID] += oi.DeliveredQty
		}
	}

	summaryMap := map[uint64]*PlanSKUSummary{}
	skuOrder := make([]uint64, 0)
	for _, it := range items {
		s, ok := summaryMap[it.SKUID]
		if !ok {
			s = &PlanSKUSummary{
				SKUID:               it.SKUID,
				ProductID:           it.ProductID,
				ProductName:         it.ProductName,
				Spec:                it.Spec,
				ArrivedQualifiedQty: arrivedBySKU[it.SKUID],
				DeliveredQty:        deliveredBySKU[it.SKUID],
			}
			summaryMap[it.SKUID] = s
			skuOrder = append(skuOrder, it.SKUID)
		}
		s.OriginalQty += it.OriginalQty
	}
	for _, a := range adjs {
		s, ok := summaryMap[a.SKUID]
		if !ok {
			continue
		}
		if a.Kind == AdjShortageReport && a.Status == AdjStatusReported {
			s.ReportedShortageQty += -a.DeltaQty
		}
		if (a.Kind == AdjShortage || a.Kind == AdjCorrection) &&
			(a.Status == AdjStatusConfirmed || a.Status == AdjStatusSettled) {
			s.AdjustedQty += a.DeltaQty
		}
	}
	slices.Sort(skuOrder)
	summary := make([]PlanSKUSummary, 0, len(skuOrder))
	for _, skuID := range skuOrder {
		s := summaryMap[skuID]
		s.RequiredQty = s.OriginalQty + s.AdjustedQty
		if s.RequiredQty < 0 {
			s.RequiredQty = 0
		}
		summary = append(summary, *s)
	}
	return PlanDetail{
		PurchasePlan: plan.present(),
		Items:        items,
		Summary:      summary,
		Adjustments:  adjs,
	}, nil
}

// @Summary C60 本团各点采购版本、应采和差异
// @Tags 小程序履约
// @Security UserBearer
// @Param id path int true "团 ID"
// @Param pickup_point_id query int false "点位 ID"
// @Success 200 {object} catalog.Response{data=[]PlanDetail}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /api/v1/leader/groups/{id}/purchase-plans [get]
func leaderPurchasePlans(c *gin.Context, db *gorm.DB) (any, error) {
	gid, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	uid := c.GetUint64("user_id")
	var pointID uint64
	if raw, ok := c.GetQuery("pickup_point_id"); ok {
		pointID, err = strconv.ParseUint(raw, 10, 63)
		if err != nil || pointID == 0 {
			return nil, catalog.ErrInvalid
		}
	}
	var out []PlanDetail
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := group.CheckLeaderGroup(tx, uid, gid, pointID); err != nil {
			return err
		}
		q := tx.Where("group_id = ?", gid)
		if pointID != 0 {
			q = q.Where("pickup_point_id = ?", pointID)
		}
		var plans []PurchasePlan
		if err := q.Order("pickup_point_id, version").Find(&plans).Error; err != nil {
			return err
		}
		out = make([]PlanDetail, 0, len(plans))
		for _, p := range plans {
			d, err := buildPlanDetail(tx, p)
			if err != nil {
				return err
			}
			out = append(out, d)
		}
		return nil
	})
	return out, err
}

type ConfirmPlanRequest struct {
	Version uint64 `json:"version"`
}

// @Summary C62 签认指定版本采购量
// @Tags 小程序履约
// @Security UserBearer
// @Accept json
// @Param id path int true "采购清单 ID"
// @Param body body ConfirmPlanRequest true "采购版本号"
// @Success 200 {object} catalog.Response{data=PurchasePlan}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /api/v1/leader/purchase-plans/{id}/confirm [post]
func leaderConfirmPlan(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var in ConfirmPlanRequest
	if !request.Decode(c, &in) || in.Version == 0 {
		return nil, catalog.ErrInvalid
	}
	uid := c.GetUint64("user_id")
	var out PurchasePlan
	err = db.Transaction(func(tx *gorm.DB) error {
		var ref PurchasePlan
		if err := tx.Select("group_id, pickup_point_id").Take(&ref, id).Error; err != nil {
			return err
		}
		var g group.Group
		if err := tx.Clauses(writeLock).Take(&g, ref.GroupID).Error; err != nil {
			return err
		}
		if err := group.CheckLeaderGroup(tx, uid, g.ID, ref.PickupPointID); err != nil {
			return err
		}
		var plan PurchasePlan
		if err := tx.Clauses(writeLock).Take(&plan, id).Error; err != nil {
			return err
		}
		if plan.Version != in.Version {
			return catalog.ErrConflict
		}
		if plan.Status == PlanConfirmed {
			out = plan.present()
			return nil
		}
		now := tx.NowFunc().UTC()
		if err := one(tx.Model(&plan).Where("status = ? AND version = ?", PlanPending, in.Version).Updates(map[string]any{
			"status":       PlanConfirmed,
			"confirmed_by": uid,
			"confirmed_at": now,
		})); err != nil {
			return err
		}
		plan.Status = PlanConfirmed
		plan.ConfirmedBy = uid
		plan.ConfirmedAt = &now
		if err := auditLeader(c, tx, "purchase_plan", plan.ID, "purchase_plan.confirm",
			fmt.Sprintf("status=%s version=%d", PlanPending, plan.Version),
			fmt.Sprintf("status=%s version=%d confirmed_by=%d", PlanConfirmed, plan.Version, uid), ""); err != nil {
			return err
		}
		out = plan.present()
		return nil
	})
	return out, err
}

type ShortageReportRequest struct {
	SKUID       uint64 `json:"sku_id"`
	ShortageQty int64  `json:"shortage_qty"`
	Reason      string `json:"reason"`
	Version     uint64 `json:"version"`
}

// @Summary C61 团长报告缺货（不直接退款）
// @Tags 小程序履约
// @Security UserBearer
// @Accept json
// @Param id path int true "采购清单 ID"
// @Param body body ShortageReportRequest true "缺货规格与数量"
// @Success 200 {object} catalog.Response{data=PurchaseAdjustment}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /api/v1/leader/purchase-plans/{id}/shortages [post]
func leaderReportShortage(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var in ShortageReportRequest
	if !request.Decode(c, &in) || !validID(in.SKUID) || in.ShortageQty <= 0 {
		return nil, catalog.ErrInvalid
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if in.Reason == "" || utf8.RuneCountInString(in.Reason) > 512 {
		return nil, catalog.ErrInvalid
	}
	uid := c.GetUint64("user_id")
	var out PurchaseAdjustment
	err = db.Transaction(func(tx *gorm.DB) error {
		var ref PurchasePlan
		if err := tx.Select("group_id, pickup_point_id").Take(&ref, id).Error; err != nil {
			return err
		}
		var g group.Group
		if err := tx.Clauses(writeLock).Take(&g, ref.GroupID).Error; err != nil {
			return err
		}
		if err := group.CheckLeaderGroup(tx, uid, g.ID, ref.PickupPointID); err != nil {
			return err
		}
		var plan PurchasePlan
		if err := tx.Clauses(writeLock).Take(&plan, id).Error; err != nil {
			return err
		}
		if in.Version != 0 && plan.Version != in.Version {
			return catalog.ErrConflict
		}
		var planItems []PurchasePlanItem
		if err := tx.Clauses(readLock).Where("plan_id = ? AND sku_id = ?", plan.ID, in.SKUID).Find(&planItems).Error; err != nil {
			return err
		}
		if len(planItems) == 0 {
			return gorm.ErrRecordNotFound
		}
		var originalTotal int64
		for _, pi := range planItems {
			originalTotal += pi.OriginalQty
		}
		var adjs []PurchaseAdjustment
		if err := tx.Clauses(readLock).Where("plan_id = ? AND sku_id = ?", plan.ID, in.SKUID).Find(&adjs).Error; err != nil {
			return err
		}
		var effectiveDelta int64
		for _, a := range adjs {
			if (a.Kind == AdjShortage || a.Kind == AdjCorrection) &&
				(a.Status == AdjStatusConfirmed || a.Status == AdjStatusSettled) {
				effectiveDelta += a.DeltaQty
			}
		}
		remaining := originalTotal + effectiveDelta
		if in.ShortageQty > remaining {
			return catalog.ErrConflict
		}
		rec := PurchaseAdjustment{
			EventNo:   foundation.Key(fmt.Sprintf("report:%d:%d:%s", plan.ID, in.SKUID, randomHex(8))),
			PlanID:    plan.ID,
			SKUID:     in.SKUID,
			Kind:      AdjShortageReport,
			DeltaQty:  -in.ShortageQty,
			Status:    AdjStatusReported,
			ActorType: "leader",
			ActorID:   uid,
			Reason:    in.Reason,
		}
		if err := tx.Create(&rec).Error; err != nil {
			return err
		}
		if err := auditLeader(c, tx, "purchase_plan", plan.ID, "purchase_plan.shortage_report",
			fmt.Sprintf("sku=%d remaining=%d", in.SKUID, remaining),
			fmt.Sprintf("adjustment_id=%d shortage_qty=%d", rec.ID, in.ShortageQty), in.Reason); err != nil {
			return err
		}
		out = rec.present()
		return nil
	})
	return out, err
}

// @Summary A115 查询团和点位的采购清单
// @Tags 后台履约
// @Security AdminBearer
// @Param group_id query int false "团 ID"
// @Param pickup_point_id query int false "点位 ID"
// @Param status query string false "pending 或 confirmed"
// @Param page query int false "页码"
// @Param page_size query int false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]PurchasePlan}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/purchase-plans [get]
func adminPurchasePlans(c *gin.Context, db *gorm.DB) (any, error) {
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	q := sc.apply(db.Model(&PurchasePlan{}))
	q, err = filterIDs(c, q, "group_id", "pickup_point_id")
	if err != nil {
		return nil, err
	}
	switch s := c.Query("status"); s {
	case "":
	case PlanPending, PlanConfirmed:
		q = q.Where("status = ?", s)
	default:
		return nil, catalog.ErrInvalid
	}
	var rows []PurchasePlan
	page, err := catalog.Paginate(c, q.Order("id DESC"), &rows)
	for i := range rows {
		rows[i] = rows[i].present()
	}
	return page, err
}

// @Summary A116 采购清单原始快照、订单行、差异和签认记录
// @Tags 后台履约
// @Security AdminBearer
// @Param id path int true "采购清单 ID"
// @Success 200 {object} catalog.Response{data=PlanDetail}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/purchase-plans/{id} [get]
func adminPurchasePlanDetail(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	var out PlanDetail
	err = db.Transaction(func(tx *gorm.DB) error {
		var plan PurchasePlan
		if err := tx.Take(&plan, id).Error; err != nil {
			return err
		}
		if err := sc.allowPoint(plan.PickupPointID); err != nil {
			return err
		}
		out, err = buildPlanDetail(tx, plan)
		return err
	})
	return out, err
}

type AdjustmentRequest struct {
	PlanItemID  uint64 `json:"plan_item_id"`
	OrderItemID uint64 `json:"order_item_id"`
	ReportID    uint64 `json:"report_id"`
	UnitSeq     int64  `json:"unit_seq"`
	Kind        string `json:"kind"`
	DeltaQty    int64  `json:"delta_qty"`
	EventNo     string `json:"event_no"`
	Reason      string `json:"reason"`
}

// @Summary A117 确认缺货或追加纠正，关联受影响明细
// @Tags 后台履约
// @Security AdminBearer
// @Accept json
// @Param id path int true "采购清单 ID"
// @Param body body AdjustmentRequest true "调整明细"
// @Success 200 {object} catalog.Response{data=PurchaseAdjustment}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/purchase-plans/{id}/adjustments [post]
func adminCreateAdjustment(c *gin.Context, db *gorm.DB) (any, error) {
	planID, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	key, err := idempotencyKey(c)
	if err != nil {
		return nil, err
	}
	var in AdjustmentRequest
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	if in.Kind == "" {
		in.Kind = AdjShortage
	}
	in.Reason = strings.TrimSpace(in.Reason)
	in.EventNo = strings.TrimSpace(in.EventNo)
	if (in.Kind != AdjShortage && in.Kind != AdjCorrection) ||
		in.DeltaQty == 0 ||
		(in.Kind == AdjShortage && in.DeltaQty > 0) ||
		(in.PlanItemID == 0 && in.OrderItemID == 0) ||
		in.UnitSeq < 0 ||
		(in.UnitSeq > 0 && in.Kind == AdjShortage && in.DeltaQty != -1) ||
		in.Reason == "" || utf8.RuneCountInString(in.Reason) > 512 ||
		len(in.EventNo) > 128 {
		return nil, catalog.ErrInvalid
	}

	run := func(tx *gorm.DB) (PurchaseAdjustment, error) {
		var piRef PurchasePlanItem
		q := tx.Where("plan_id = ?", planID)
		if in.PlanItemID != 0 {
			q = q.Where("id = ?", in.PlanItemID)
		}
		if in.OrderItemID != 0 {
			q = q.Where("order_item_id = ?", in.OrderItemID)
		}
		if err := q.Take(&piRef).Error; err != nil {
			return PurchaseAdjustment{}, err
		}

		// Follow trade lock order: group -> order -> order items (by sku_id).
		g, _, orderItems, err := trade.LockOrder(tx, piRef.OrderID)
		if err != nil {
			return PurchaseAdjustment{}, err
		}
		var plan PurchasePlan
		if err := tx.Clauses(writeLock).Take(&plan, planID).Error; err != nil {
			return PurchaseAdjustment{}, err
		}
		if plan.GroupID != g.ID {
			return PurchaseAdjustment{}, catalog.ErrConflict
		}
		if err := sc.allowPoint(plan.PickupPointID); err != nil {
			return PurchaseAdjustment{}, err
		}
		var pi PurchasePlanItem
		if err := tx.Clauses(writeLock).Take(&pi, piRef.ID).Error; err != nil {
			return PurchaseAdjustment{}, err
		}
		var oi trade.Item
		foundOI := false
		for _, item := range orderItems {
			if item.ID == pi.OrderItemID {
				oi = item
				foundOI = true
				break
			}
		}
		if !foundOI {
			return PurchaseAdjustment{}, catalog.ErrConflict
		}
		if in.ReportID != 0 {
			var rep PurchaseAdjustment
			if err := tx.Clauses(readLock).Where("id = ? AND plan_id = ? AND sku_id = ? AND kind = ?",
				in.ReportID, plan.ID, pi.SKUID, AdjShortageReport).Take(&rep).Error; err != nil {
				return PurchaseAdjustment{}, err
			}
		}

		var existing []PurchaseAdjustment
		if err := tx.Clauses(writeLock).Where("plan_item_id = ?", pi.ID).Order("id").Find(&existing).Error; err != nil {
			return PurchaseAdjustment{}, err
		}

		var effectiveDelta, activeShortage, settledShortage int64
		usedUnits := map[int64]bool{}
		for _, a := range existing {
			if a.Status != AdjStatusConfirmed && a.Status != AdjStatusSettled {
				continue
			}
			if a.Kind == AdjShortage || a.Kind == AdjCorrection {
				effectiveDelta += a.DeltaQty
			}
			if a.Kind == AdjShortage {
				activeShortage += -a.DeltaQty
				if a.Status == AdjStatusSettled {
					settledShortage += -a.DeltaQty
				}
				if a.UnitSeq > 0 {
					usedUnits[a.UnitSeq] = true
				}
			}
		}

		if in.Kind == AdjShortage {
			shortQty := -in.DeltaQty
			if in.UnitSeq > 0 {
				if in.UnitSeq > pi.OriginalQty || usedUnits[in.UnitSeq] {
					return PurchaseAdjustment{}, catalog.ErrConflict
				}
			}
			unlinkedRefunded := oi.RefundedQty - settledShortage
			if unlinkedRefunded < 0 {
				unlinkedRefunded = 0
			}
			maxShortage := pi.OriginalQty - oi.DeliveredQty - unlinkedRefunded
			if activeShortage+shortQty > maxShortage {
				return PurchaseAdjustment{}, catalog.ErrConflict
			}
		} else {
			nextRequired := pi.OriginalQty + effectiveDelta + in.DeltaQty
			if nextRequired < oi.DeliveredQty || nextRequired > pi.OriginalQty {
				return PurchaseAdjustment{}, catalog.ErrConflict
			}
		}

		eventNo := in.EventNo
		if eventNo == "" {
			eventNo = fmt.Sprintf("adj:%d:%d:%s", plan.ID, pi.ID, randomHex(8))
		} else {
			var dup int64
			if err := tx.Model(&PurchaseAdjustment{}).Where("event_no = ?", foundation.Key(eventNo)).Count(&dup).Error; err != nil {
				return PurchaseAdjustment{}, err
			}
			if dup > 0 {
				return PurchaseAdjustment{}, catalog.ErrConflict
			}
		}

		rec := PurchaseAdjustment{
			EventNo:     foundation.Key(eventNo),
			PlanID:      plan.ID,
			PlanItemID:  pi.ID,
			OrderItemID: pi.OrderItemID,
			SKUID:       pi.SKUID,
			ReportID:    in.ReportID,
			UnitSeq:     in.UnitSeq,
			Kind:        in.Kind,
			DeltaQty:    in.DeltaQty,
			Status:      AdjStatusConfirmed,
			ActorType:   "admin",
			ActorID:     sc.AdminID,
			Reason:      in.Reason,
		}
		if err := tx.Create(&rec).Error; err != nil {
			return PurchaseAdjustment{}, err
		}
		if err := catalog.Audit(c, tx, "purchase_plan", plan.ID, "purchase_plan.adjust",
			fmt.Sprintf("plan_item=%d original=%d delta_before=%d", pi.ID, pi.OriginalQty, effectiveDelta),
			fmt.Sprintf("adjustment_id=%d event_no=%s kind=%s delta=%d", rec.ID, rec.EventNo, rec.Kind, rec.DeltaQty)); err != nil {
			return PurchaseAdjustment{}, err
		}
		return rec.present(), nil
	}

	if key != "" {
		payload, _ := json.Marshal(struct {
			PlanID uint64
			AdjustmentRequest
		}{planID, in})
		var out PurchaseAdjustment
		ref, err := foundation.Do(c.Request.Context(), db, foundation.Request{
			ActorType:  "admin",
			ActorID:    sc.AdminID,
			Operation:  "A117",
			RequestKey: key,
			Payload:    payload,
		}, func(tx *gorm.DB) (string, error) {
			rec, err := run(tx)
			if err != nil {
				return "", err
			}
			out = rec
			return strconv.FormatUint(rec.ID, 10), nil
		})
		if err != nil {
			return nil, err
		}
		if out.ID == 0 {
			adjID, _ := strconv.ParseUint(ref, 10, 64)
			if err := db.Take(&out, adjID).Error; err != nil {
				return nil, err
			}
			out = out.present()
		}
		return out, nil
	}

	var out PurchaseAdjustment
	err = db.Transaction(func(tx *gorm.DB) error {
		var e error
		out, e = run(tx)
		return e
	})
	return out, err
}
