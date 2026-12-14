package fulfillment

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/trade"
)

func orderEligibleForPickup(g group.Group, o trade.Order, items []trade.Item) (bool, int64, []string) {
	var reasons []string
	if g.Decision != "success" || (g.Status != "closed" && g.Status != "ready") {
		reasons = append(reasons, "group_not_ready")
	}
	if o.Status == trade.Completed {
		reasons = append(reasons, "already_verified")
	} else if o.Status != trade.Paid && o.Status != trade.Ready {
		reasons = append(reasons, "order_not_ready")
	}
	if !trade.RefundClear(o) {
		reasons = append(reasons, "refund_in_progress")
	}
	var totalDue int64
	hasRefunding := false
	notAllocated := false
	alreadyDelivered := false
	for _, it := range items {
		if it.RefundingQty > 0 {
			hasRefunding = true
		}
		if it.DeliveredQty > 0 {
			alreadyDelivered = true
		}
		due := it.Quantity - it.RefundedQty
		if due < 0 {
			due = 0
		}
		totalDue += due
		if it.AllocatedQty != due {
			notAllocated = true
		}
	}
	if hasRefunding && !slices.Contains(reasons, "refund_in_progress") {
		reasons = append(reasons, "refund_in_progress")
	}
	if alreadyDelivered && !slices.Contains(reasons, "already_verified") {
		reasons = append(reasons, "already_verified")
	}
	if totalDue <= 0 {
		reasons = append(reasons, "zero_due_qty")
	}
	if notAllocated {
		reasons = append(reasons, "items_not_allocated")
	}
	return len(reasons) == 0, totalDue, reasons
}

// refreshOrderReadinessLocked updates order status (paid <-> ready), group
// status (closed -> ready on first ready order), pickup code status, and
// enqueues notify.Arrival on first whole-order readiness.
func refreshOrderReadinessLocked(tx *gorm.DB, g *group.Group, o *trade.Order, items []trade.Item) error {
	ready, totalDue, _ := orderEligibleForPickup(*g, *o, items)
	if ready {
		if o.Status == trade.Paid {
			if err := one(tx.Model(&trade.Order{}).Where("id = ? AND status = ?", o.ID, trade.Paid).
				Update("status", trade.Ready)); err != nil {
				return err
			}
			o.Status = trade.Ready
			if err := tx.Model(&PickupCode{}).Where("order_id = ? AND status = ?", o.ID, CodePaused).
				Update("status", CodeActive).Error; err != nil {
				return err
			}
			if !g.PickupEnd.IsZero() {
				if err := notify.Enqueue(tx, notify.Event{
					Type:       notify.Arrival,
					BusinessID: o.ID,
					UserID:     o.UserID,
					ExpiresAt:  g.PickupEnd.UTC(),
					Data: map[string]string{
						"order_no":        o.OrderNo,
						"pickup_point_id": strconv.FormatUint(o.PickupPointID, 10),
						"quantity":        strconv.FormatInt(totalDue, 10),
					},
				}); err != nil {
					return err
				}
			}
		}
		if g.Status == "closed" {
			if err := one(tx.Model(&group.Group{}).Where("id = ? AND status = ?", g.ID, "closed").
				Updates(map[string]any{"status": "ready", "version": gorm.Expr("version + 1")})); err != nil {
				return err
			}
			g.Status = "ready"
			g.Version++
		}
		return nil
	}

	if o.Status == trade.Ready {
		if err := one(tx.Model(&trade.Order{}).Where("id = ? AND status = ?", o.ID, trade.Ready).
			Update("status", trade.Paid)); err != nil {
			return err
		}
		o.Status = trade.Paid
	}
	if o.Status == trade.Cancelled {
		if err := tx.Model(&PickupCode{}).Where("order_id = ? AND status IN ?", o.ID, []string{CodeActive, CodePaused}).
			Update("status", CodeVoid).Error; err != nil {
			return err
		}
	} else if o.Status == trade.Paid {
		if err := tx.Model(&PickupCode{}).Where("order_id = ? AND status = ?", o.ID, CodeActive).
			Update("status", CodePaused).Error; err != nil {
			return err
		}
	}
	return nil
}

// RefreshOrderReadiness recalculates one order's pickup readiness inside the
// caller's transaction (e.g. after a refund settles or fails).
func RefreshOrderReadiness(tx *gorm.DB, orderID uint64) error {
	if err := transaction(tx); err != nil {
		return err
	}
	g, o, items, err := trade.LockOrder(tx, orderID)
	if err != nil {
		return err
	}
	return refreshOrderReadinessLocked(tx, &g, &o, items)
}

func sortOrdersForAllocation(orders []trade.Order) {
	sort.Slice(orders, func(i, j int) bool {
		ti := orders[i].CreatedAt
		if orders[i].PaidAt != nil {
			ti = *orders[i].PaidAt
		}
		tj := orders[j].CreatedAt
		if orders[j].PaidAt != nil {
			tj = *orders[j].PaidAt
		}
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		if orders[i].OrderNo != orders[j].OrderNo {
			return orders[i].OrderNo < orders[j].OrderNo
		}
		return orders[i].ID < orders[j].ID
	})
}

func allocateFromArrivalItemLocked(
	tx *gorm.DB,
	arrival Arrival,
	ai *ArrivalItem,
	qty int64,
	orders []trade.Order,
	itemsByOrder map[uint64][]trade.Item,
	eventPrefix string,
	reason string,
) (int64, []ArrivalAlloc, error) {
	if qty <= 0 {
		return 0, nil, nil
	}
	remaining := qty
	var allocs []ArrivalAlloc
	for _, o := range orders {
		if remaining <= 0 {
			break
		}
		ois := itemsByOrder[o.ID]
		for idx := range ois {
			it := &ois[idx]
			if it.SKUID != ai.SKUID {
				continue
			}
			due := it.Quantity - it.RefundedQty
			gap := due - it.AllocatedQty
			if gap <= 0 {
				continue
			}
			take := gap
			if remaining < take {
				take = remaining
			}
			alloc := ArrivalAlloc{
				EventNo:       foundation.Key(fmt.Sprintf("%s:%d:%d:%d", eventPrefix, arrival.ID, ai.ID, it.ID)),
				ArrivalID:     arrival.ID,
				ArrivalItemID: ai.ID,
				OrderID:       o.ID,
				OrderItemID:   it.ID,
				SKUID:         it.SKUID,
				DeltaQty:      take,
				Reason:        reason,
			}
			if err := tx.Create(&alloc).Error; err != nil {
				return 0, nil, err
			}
			if err := one(tx.Model(&trade.Item{}).Where("id = ? AND allocated_qty = ?", it.ID, it.AllocatedQty).
				Update("allocated_qty", gorm.Expr("allocated_qty + ?", take))); err != nil {
				return 0, nil, err
			}
			it.AllocatedQty += take
			if err := one(tx.Model(&ArrivalItem{}).Where("id = ? AND allocated_qty = ?", ai.ID, ai.AllocatedQty).
				Update("allocated_qty", gorm.Expr("allocated_qty + ?", take))); err != nil {
				return 0, nil, err
			}
			ai.AllocatedQty += take
			remaining -= take
			allocs = append(allocs, alloc.present())
			break
		}
	}
	return remaining, allocs, nil
}

// ReleaseAllocationForRefund reverses excess allocations on an order after a
// refund has reduced its net due quantity, re-allocates freed qualified units
// within the same group and pickup point, or logs an overage exception.
func ReleaseAllocationForRefund(tx *gorm.DB, orderID uint64, refundNo string, qty map[uint64]int64) error {
	if err := transaction(tx); err != nil {
		return err
	}
	refundNo = strings.TrimSpace(refundNo)
	if !validID(orderID) || refundNo == "" || len(refundNo) > 64 {
		return catalog.ErrInvalid
	}
	g, o, items, err := trade.LockOrder(tx, orderID)
	if err != nil {
		return err
	}
	if o.Status == trade.Completed {
		return catalog.ErrConflict
	}

	// Lock sibling orders in the same group+point in ascending ID order so we
	// can re-allocate any freed units without violating lock order.
	var peerOrders []trade.Order
	if err := tx.Clauses(writeLock).
		Where("group_id = ? AND pickup_point_id = ? AND status IN ? AND id <> ?",
			g.ID, o.PickupPointID, []string{trade.Paid, trade.Ready}, o.ID).
		Order("id").Find(&peerOrders).Error; err != nil {
		return err
	}
	peerItemsByOrder := make(map[uint64][]trade.Item, len(peerOrders))
	if len(peerOrders) > 0 {
		ids := make([]uint64, len(peerOrders))
		for i, po := range peerOrders {
			ids[i] = po.ID
		}
		var peerItems []trade.Item
		if err := tx.Clauses(writeLock).Where("order_id IN ?", ids).Order("order_id, sku_id").Find(&peerItems).Error; err != nil {
			return err
		}
		for _, pi := range peerItems {
			peerItemsByOrder[pi.OrderID] = append(peerItemsByOrder[pi.OrderID], pi)
		}
		sortOrdersForAllocation(peerOrders)
	}

	for idx := range items {
		it := &items[idx]
		if len(qty) > 0 {
			if _, ok := qty[it.ID]; !ok {
				continue
			}
		}
		due := it.Quantity - it.RefundedQty
		if due < 0 {
			due = 0
		}
		excess := it.AllocatedQty - due
		if excess <= 0 {
			continue
		}

		var origAllocs []ArrivalAlloc
		if err := tx.Clauses(writeLock).Where("order_item_id = ?", it.ID).Order("id DESC").Find(&origAllocs).Error; err != nil {
			return err
		}
		// Compute remaining reversible quantity per positive alloc.
		reversed := map[uint64]int64{}
		for _, a := range origAllocs {
			if a.DeltaQty < 0 && a.RefAllocID != nil {
				reversed[*a.RefAllocID] += -a.DeltaQty
			}
		}
		toRelease := excess
		for _, a := range origAllocs {
			if toRelease <= 0 {
				break
			}
			if a.DeltaQty <= 0 {
				continue
			}
			avail := a.DeltaQty - reversed[a.ID]
			if avail <= 0 {
				continue
			}
			take := avail
			if toRelease < take {
				take = toRelease
			}
			refID := a.ID
			rev := ArrivalAlloc{
				EventNo:       foundation.Key(fmt.Sprintf("release:%s:%d:%d", refundNo, it.ID, a.ID)),
				ArrivalID:     a.ArrivalID,
				ArrivalItemID: a.ArrivalItemID,
				OrderID:       o.ID,
				OrderItemID:   it.ID,
				SKUID:         it.SKUID,
				DeltaQty:      -take,
				RefAllocID:    &refID,
				Reason:        "refund_release",
			}
			if err := tx.Create(&rev).Error; err != nil {
				return err
			}
			if err := one(tx.Model(&trade.Item{}).Where("id = ? AND allocated_qty >= ?", it.ID, take).
				Update("allocated_qty", gorm.Expr("allocated_qty - ?", take))); err != nil {
				return err
			}
			it.AllocatedQty -= take

			var ai ArrivalItem
			if err := tx.Clauses(writeLock).Take(&ai, a.ArrivalItemID).Error; err != nil {
				return err
			}
			if err := one(tx.Model(&ArrivalItem{}).Where("id = ? AND allocated_qty >= ?", ai.ID, take).
				Update("allocated_qty", gorm.Expr("allocated_qty - ?", take))); err != nil {
				return err
			}
			ai.AllocatedQty -= take

			var arr Arrival
			if err := tx.Take(&arr, a.ArrivalID).Error; err != nil {
				return err
			}
			leftover, _, err := allocateFromArrivalItemLocked(
				tx, arr, &ai, take, peerOrders, peerItemsByOrder,
				fmt.Sprintf("realloc:%s:%d", refundNo, rev.ID), "refund_reallocate",
			)
			if err != nil {
				return err
			}
			if leftover > 0 {
				exc := InventoryException{
					ArrivalID:     arr.ID,
					ArrivalItemID: ai.ID,
					GroupID:       g.ID,
					PickupPointID: o.PickupPointID,
					SKUID:         ai.SKUID,
					Type:          ExcOverage,
					Quantity:      leftover,
					Status:        ExcOpen,
					Remark:        "refund_release_surplus:" + refundNo,
				}
				if err := tx.Create(&exc).Error; err != nil {
					return err
				}
			}
			toRelease -= take
		}
		if toRelease != 0 {
			return catalog.ErrConflict
		}
	}

	if err := refreshOrderReadinessLocked(tx, &g, &o, items); err != nil {
		return err
	}
	for i := range peerOrders {
		po := &peerOrders[i]
		if err := refreshOrderReadinessLocked(tx, &g, po, peerItemsByOrder[po.ID]); err != nil {
			return err
		}
	}
	return nil
}

type ArrivalItemInput struct {
	SKUID        uint64 `json:"sku_id"`
	ReceivedQty  int64  `json:"received_qty"`
	DamagedQty   int64  `json:"damaged_qty"`
	WrongQty     int64  `json:"wrong_qty"`
	QualifiedQty *int64 `json:"qualified_qty,omitempty"`
}

type ArrivalRequest struct {
	GroupID       uint64             `json:"group_id"`
	PickupPointID uint64             `json:"pickup_point_id"`
	BatchNo       string             `json:"batch_no"`
	ReceivedAt    *time.Time         `json:"received_at,omitempty"`
	Remark        string             `json:"remark"`
	Items         []ArrivalItemInput `json:"items"`
}

type ArrivalDetail struct {
	Arrival
	Items       []ArrivalItem        `json:"items"`
	Allocations []ArrivalAlloc       `json:"allocations"`
	Exceptions  []InventoryException `json:"exceptions"`
}

func loadArrivalDetail(tx *gorm.DB, arrival Arrival) (ArrivalDetail, error) {
	var items []ArrivalItem
	if err := tx.Where("arrival_id = ?", arrival.ID).Order("sku_id").Find(&items).Error; err != nil {
		return ArrivalDetail{}, err
	}
	var allocs []ArrivalAlloc
	if err := tx.Where("arrival_id = ?", arrival.ID).Order("id").Find(&allocs).Error; err != nil {
		return ArrivalDetail{}, err
	}
	for i := range allocs {
		allocs[i] = allocs[i].present()
	}
	var excs []InventoryException
	if err := tx.Where("arrival_id = ?", arrival.ID).Order("id").Find(&excs).Error; err != nil {
		return ArrivalDetail{}, err
	}
	for i := range excs {
		excs[i] = excs[i].present()
	}
	return ArrivalDetail{
		Arrival:     arrival.present(),
		Items:       items,
		Allocations: allocs,
		Exceptions:  excs,
	}, nil
}

func sameArrivalInput(existing Arrival, existingItems []ArrivalItem, groupID uint64, normalized []ArrivalItemInput) bool {
	if existing.GroupID != groupID || len(existingItems) != len(normalized) {
		return false
	}
	for i, it := range normalized {
		e := existingItems[i]
		q := it.ReceivedQty - it.DamagedQty - it.WrongQty
		if e.SKUID != it.SKUID || e.ReceivedQty != it.ReceivedQty ||
			e.DamagedQty != it.DamagedQty || e.WrongQty != it.WrongQty || e.QualifiedQty != q {
			return false
		}
	}
	return true
}

// @Summary A64 登记实收并分配
// @Tags 后台履约
// @Security AdminBearer
// @Accept json
// @Param Idempotency-Key header string false "幂等键"
// @Param body body ArrivalRequest true "到货批次明细"
// @Success 200 {object} catalog.Response{data=ArrivalDetail}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/arrivals [post]
func adminCreateArrival(c *gin.Context, db *gorm.DB) (any, error) {
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	key, err := idempotencyKey(c)
	if err != nil {
		return nil, err
	}
	var in ArrivalRequest
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	in.BatchNo = strings.TrimSpace(in.BatchNo)
	in.Remark = strings.TrimSpace(in.Remark)
	if !validID(in.GroupID) || !validID(in.PickupPointID) ||
		in.BatchNo == "" || len(in.BatchNo) > 64 ||
		utf8.RuneCountInString(in.Remark) > 512 ||
		len(in.Items) == 0 || len(in.Items) > 500 {
		return nil, catalog.ErrInvalid
	}
	if err := sc.allowPoint(in.PickupPointID); err != nil {
		return nil, err
	}

	seenSKU := map[uint64]bool{}
	normalized := make([]ArrivalItemInput, 0, len(in.Items))
	for _, it := range in.Items {
		if !validID(it.SKUID) || seenSKU[it.SKUID] ||
			it.ReceivedQty <= 0 || it.DamagedQty < 0 || it.WrongQty < 0 ||
			it.DamagedQty+it.WrongQty > it.ReceivedQty {
			return nil, catalog.ErrInvalid
		}
		q := it.ReceivedQty - it.DamagedQty - it.WrongQty
		if it.QualifiedQty != nil && *it.QualifiedQty != q {
			return nil, catalog.ErrInvalid
		}
		seenSKU[it.SKUID] = true
		normalized = append(normalized, it)
	}
	sort.Slice(normalized, func(i, j int) bool { return normalized[i].SKUID < normalized[j].SKUID })

	run := func(tx *gorm.DB) (ArrivalDetail, error) {
		// Lock group first (follows trade lock order: group -> order -> SKU).
		var g group.Group
		if err := tx.Clauses(writeLock).Take(&g, in.GroupID).Error; err != nil {
			return ArrivalDetail{}, err
		}
		if !slices.Contains(g.PickupPointIDs, in.PickupPointID) {
			return ArrivalDetail{}, catalog.ErrConflict
		}

		// Check (pickup_point_id, batch_no) replay before modifying anything.
		var existing Arrival
		res := tx.Clauses(writeLock).
			Where("pickup_point_id = ? AND batch_no = ?", in.PickupPointID, foundation.Key(in.BatchNo)).
			Limit(1).Find(&existing)
		if res.Error != nil {
			return ArrivalDetail{}, res.Error
		}
		if res.RowsAffected > 0 {
			var existingItems []ArrivalItem
			if err := tx.Where("arrival_id = ?", existing.ID).Order("sku_id").Find(&existingItems).Error; err != nil {
				return ArrivalDetail{}, err
			}
			if !sameArrivalInput(existing, existingItems, in.GroupID, normalized) {
				return ArrivalDetail{}, catalog.ErrConflict
			}
			return loadArrivalDetail(tx, existing)
		}

		if g.Decision != "success" || (g.Status != "closed" && g.Status != "ready") {
			return ArrivalDetail{}, catalog.ErrConflict
		}

		// Validate all SKUs belong to this group.
		var groupSKUs []uint64
		if err := tx.Model(&group.Item{}).Where("group_id = ?", g.ID).Pluck("sku_id", &groupSKUs).Error; err != nil {
			return ArrivalDetail{}, err
		}
		groupSKUSet := make(map[uint64]bool, len(groupSKUs))
		for _, sid := range groupSKUs {
			groupSKUSet[sid] = true
		}
		for _, it := range normalized {
			if !groupSKUSet[it.SKUID] {
				return ArrivalDetail{}, catalog.ErrConflict
			}
		}

		// Lock eligible orders in this group+point in ascending ID order, then order items.
		var orders []trade.Order
		if err := tx.Clauses(writeLock).
			Where("group_id = ? AND pickup_point_id = ? AND status IN ?", g.ID, in.PickupPointID, []string{trade.Paid, trade.Ready}).
			Order("id").Find(&orders).Error; err != nil {
			return ArrivalDetail{}, err
		}
		itemsByOrder := make(map[uint64][]trade.Item, len(orders))
		if len(orders) > 0 {
			ids := make([]uint64, len(orders))
			for i, o := range orders {
				ids[i] = o.ID
			}
			var orderItems []trade.Item
			if err := tx.Clauses(writeLock).
				Where("order_id IN ?", ids).
				Order("order_id, sku_id").Find(&orderItems).Error; err != nil {
				return ArrivalDetail{}, err
			}
			for _, oi := range orderItems {
				itemsByOrder[oi.OrderID] = append(itemsByOrder[oi.OrderID], oi)
			}
			sortOrdersForAllocation(orders)
		}

		receivedAt := tx.NowFunc().UTC()
		if in.ReceivedAt != nil {
			receivedAt = in.ReceivedAt.UTC()
		}
		arr := Arrival{
			GroupID:       g.ID,
			PickupPointID: in.PickupPointID,
			BatchNo:       foundation.Key(in.BatchNo),
			OperatorID:    sc.AdminID,
			Remark:        in.Remark,
			ReceivedAt:    receivedAt,
		}
		if err := tx.Create(&arr).Error; err != nil {
			return ArrivalDetail{}, err
		}

		var createdItems []ArrivalItem
		var createdAllocs []ArrivalAlloc
		var createdExcs []InventoryException
		for _, it := range normalized {
			q := it.ReceivedQty - it.DamagedQty - it.WrongQty
			ai := ArrivalItem{
				ArrivalID:    arr.ID,
				SKUID:        it.SKUID,
				ReceivedQty:  it.ReceivedQty,
				DamagedQty:   it.DamagedQty,
				WrongQty:     it.WrongQty,
				QualifiedQty: q,
			}
			if err := tx.Create(&ai).Error; err != nil {
				return ArrivalDetail{}, err
			}

			// Damaged and wrong items are quarantined and never participate in allocation.
			if it.DamagedQty > 0 {
				exc := InventoryException{
					ArrivalID:     arr.ID,
					ArrivalItemID: ai.ID,
					GroupID:       g.ID,
					PickupPointID: in.PickupPointID,
					SKUID:         it.SKUID,
					Type:          ExcDamaged,
					Quantity:      it.DamagedQty,
					Status:        ExcOpen,
				}
				if err := tx.Create(&exc).Error; err != nil {
					return ArrivalDetail{}, err
				}
				createdExcs = append(createdExcs, exc.present())
			}
			if it.WrongQty > 0 {
				exc := InventoryException{
					ArrivalID:     arr.ID,
					ArrivalItemID: ai.ID,
					GroupID:       g.ID,
					PickupPointID: in.PickupPointID,
					SKUID:         it.SKUID,
					Type:          ExcWrong,
					Quantity:      it.WrongQty,
					Status:        ExcOpen,
				}
				if err := tx.Create(&exc).Error; err != nil {
					return ArrivalDetail{}, err
				}
				createdExcs = append(createdExcs, exc.present())
			}

			leftover, allocs, err := allocateFromArrivalItemLocked(
				tx, arr, &ai, q, orders, itemsByOrder, "alloc", "arrival_allocate",
			)
			if err != nil {
				return ArrivalDetail{}, err
			}
			createdAllocs = append(createdAllocs, allocs...)

			// Over-receipt does not reject the batch; surplus is tracked as an overage exception.
			if leftover > 0 {
				exc := InventoryException{
					ArrivalID:     arr.ID,
					ArrivalItemID: ai.ID,
					GroupID:       g.ID,
					PickupPointID: in.PickupPointID,
					SKUID:         it.SKUID,
					Type:          ExcOverage,
					Quantity:      leftover,
					Status:        ExcOpen,
				}
				if err := tx.Create(&exc).Error; err != nil {
					return ArrivalDetail{}, err
				}
				createdExcs = append(createdExcs, exc.present())
			}
			createdItems = append(createdItems, ai)
		}

		for i := range orders {
			o := &orders[i]
			if err := refreshOrderReadinessLocked(tx, &g, o, itemsByOrder[o.ID]); err != nil {
				return ArrivalDetail{}, err
			}
		}

		if err := catalog.Audit(c, tx, "arrival", arr.ID, "arrival.create", "",
			fmt.Sprintf("group=%d point=%d batch=%s items=%d allocs=%d exceptions=%d",
				arr.GroupID, arr.PickupPointID, arr.BatchNo, len(createdItems), len(createdAllocs), len(createdExcs))); err != nil {
			return ArrivalDetail{}, err
		}
		return ArrivalDetail{
			Arrival:     arr.present(),
			Items:       createdItems,
			Allocations: createdAllocs,
			Exceptions:  createdExcs,
		}, nil
	}

	if key != "" {
		payload, _ := json.Marshal(struct {
			GroupID       uint64
			PickupPointID uint64
			BatchNo       string
			Remark        string
			Items         []ArrivalItemInput
		}{in.GroupID, in.PickupPointID, in.BatchNo, in.Remark, normalized})
		var out ArrivalDetail
		ref, err := foundation.Do(c.Request.Context(), db, foundation.Request{
			ActorType:  "admin",
			ActorID:    sc.AdminID,
			Operation:  "A64",
			RequestKey: key,
			Payload:    payload,
		}, func(tx *gorm.DB) (string, error) {
			d, err := run(tx)
			if err != nil {
				return "", err
			}
			out = d
			return strconv.FormatUint(d.ID, 10), nil
		})
		if err != nil {
			return nil, err
		}
		if out.ID == 0 {
			arrID, _ := strconv.ParseUint(ref, 10, 64)
			var arr Arrival
			if err := db.Take(&arr, arrID).Error; err != nil {
				return nil, err
			}
			return loadArrivalDetail(db, arr)
		}
		return out, nil
	}

	var out ArrivalDetail
	err = db.Transaction(func(tx *gorm.DB) error {
		var e error
		out, e = run(tx)
		return e
	})
	return out, err
}

// @Summary A63 到货批次列表
// @Tags 后台履约
// @Security AdminBearer
// @Param group_id query int false "团 ID"
// @Param pickup_point_id query int false "点位 ID"
// @Param batch_no query string false "批次号"
// @Param from query string false "收货时间（含，RFC3339）"
// @Param to query string false "收货时间（不含，RFC3339）"
// @Param page query int false "页码"
// @Param page_size query int false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Arrival}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/arrivals [get]
func adminArrivals(c *gin.Context, db *gorm.DB) (any, error) {
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	q := sc.apply(db.Model(&Arrival{}))
	q, err = filterIDs(c, q, "group_id", "pickup_point_id")
	if err != nil {
		return nil, err
	}
	if b := strings.TrimSpace(c.Query("batch_no")); b != "" {
		q = q.Where("batch_no = ?", foundation.Key(b))
	}
	q, err = window(c, q, "received_at")
	if err != nil {
		return nil, err
	}
	var rows []Arrival
	page, err := catalog.Paginate(c, q.Order("received_at DESC"), &rows)
	for i := range rows {
		rows[i] = rows[i].present()
	}
	return page, err
}

// @Summary A65 到货批次明细、分配和异常
// @Tags 后台履约
// @Security AdminBearer
// @Param id path int true "批次 ID"
// @Success 200 {object} catalog.Response{data=ArrivalDetail}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/arrivals/{id} [get]
func adminArrivalDetail(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	var arr Arrival
	if err := db.Take(&arr, id).Error; err != nil {
		return nil, err
	}
	if err := sc.allowPoint(arr.PickupPointID); err != nil {
		return nil, err
	}
	return loadArrivalDetail(db, arr)
}

type FulfillmentLine struct {
	PickupPointID           uint64 `json:"pickup_point_id"`
	SKUID                   uint64 `json:"sku_id"`
	OriginalQty             int64  `json:"original_qty"`
	AdjustedQty             int64  `json:"adjusted_qty"`
	RequiredQty             int64  `json:"required_qty"`
	ReceivedQty             int64  `json:"received_qty"`
	DamagedQty              int64  `json:"damaged_qty"`
	WrongQty                int64  `json:"wrong_qty"`
	QualifiedQty            int64  `json:"qualified_qty"`
	AllocatedQty            int64  `json:"allocated_qty"`
	DeliveredQty            int64  `json:"delivered_qty"`
	AllocatedUndeliveredQty int64  `json:"allocated_undelivered_qty"`
	UnallocatedQty          int64  `json:"unallocated_qty"`
	DisposedQty             int64  `json:"disposed_qty"`
	QuarantinedQty          int64  `json:"quarantined_qty"`
}

type GroupFulfillment struct {
	GroupID         uint64            `json:"group_id"`
	GroupStatus     string            `json:"group_status"`
	Decision        string            `json:"decision"`
	ReadyOrders     int64             `json:"ready_orders"`
	CompletedOrders int64             `json:"completed_orders"`
	Lines           []FulfillmentLine `json:"lines"`
}

// @Summary A66 按点位和规格核对应采、实收、待提与已交
// @Tags 后台履约
// @Security AdminBearer
// @Param id path int true "团 ID"
// @Param pickup_point_id query int false "点位 ID"
// @Success 200 {object} catalog.Response{data=GroupFulfillment}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/groups/{id}/fulfillment [get]
func adminGroupFulfillment(c *gin.Context, db *gorm.DB) (any, error) {
	gid, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	var filterPoint uint64
	if raw, ok := c.GetQuery("pickup_point_id"); ok {
		filterPoint, err = strconv.ParseUint(raw, 10, 63)
		if err != nil || filterPoint == 0 {
			return nil, catalog.ErrInvalid
		}
		if err := sc.allowPoint(filterPoint); err != nil {
			return nil, err
		}
	} else if !sc.AllPoints {
		filterPoint = sc.PointID
	}

	var g group.Group
	if err := db.Take(&g, gid).Error; err != nil {
		return nil, err
	}

	type key struct {
		PointID uint64
		SKUID   uint64
	}
	lines := map[key]*FulfillmentLine{}
	ensure := func(pid, sid uint64) *FulfillmentLine {
		k := key{pid, sid}
		l, ok := lines[k]
		if !ok {
			l = &FulfillmentLine{PickupPointID: pid, SKUID: sid}
			lines[k] = l
		}
		return l
	}

	// Purchase plan originals and effective adjustments.
	pq := db.Model(&PurchasePlan{}).Where("group_id = ?", gid)
	if filterPoint != 0 {
		pq = pq.Where("pickup_point_id = ?", filterPoint)
	}
	var plans []PurchasePlan
	if err := pq.Find(&plans).Error; err != nil {
		return nil, err
	}
	if len(plans) > 0 {
		planPoint := make(map[uint64]uint64, len(plans))
		planIDs := make([]uint64, len(plans))
		for i, p := range plans {
			planPoint[p.ID] = p.PickupPointID
			planIDs[i] = p.ID
		}
		var pis []PurchasePlanItem
		if err := db.Where("plan_id IN ?", planIDs).Find(&pis).Error; err != nil {
			return nil, err
		}
		for _, pi := range pis {
			ensure(planPoint[pi.PlanID], pi.SKUID).OriginalQty += pi.OriginalQty
		}
		var adjs []PurchaseAdjustment
		if err := db.Where("plan_id IN ? AND kind IN ? AND status IN ?",
			planIDs, []string{AdjShortage, AdjCorrection}, []string{AdjStatusConfirmed, AdjStatusSettled}).
			Find(&adjs).Error; err != nil {
			return nil, err
		}
		for _, a := range adjs {
			ensure(planPoint[a.PlanID], a.SKUID).AdjustedQty += a.DeltaQty
		}
	}

	// Orders and order items (due, allocated, delivered).
	oq := db.Model(&trade.Order{}).Where("group_id = ? AND status IN ?", gid, []string{trade.Paid, trade.Ready, trade.Completed})
	if filterPoint != 0 {
		oq = oq.Where("pickup_point_id = ?", filterPoint)
	}
	var orders []trade.Order
	if err := oq.Find(&orders).Error; err != nil {
		return nil, err
	}
	var readyOrders, completedOrders int64
	if len(orders) > 0 {
		orderPoint := make(map[uint64]uint64, len(orders))
		orderIDs := make([]uint64, len(orders))
		for i, o := range orders {
			orderPoint[o.ID] = o.PickupPointID
			orderIDs[i] = o.ID
			if o.Status == trade.Ready {
				readyOrders++
			} else if o.Status == trade.Completed {
				completedOrders++
			}
		}
		var ois []trade.Item
		if err := db.Where("order_id IN ?", orderIDs).Find(&ois).Error; err != nil {
			return nil, err
		}
		for _, oi := range ois {
			l := ensure(orderPoint[oi.OrderID], oi.SKUID)
			l.RequiredQty += oi.Quantity - oi.RefundedQty
			l.DeliveredQty += oi.DeliveredQty
		}
	}

	// Arrivals and arrival items.
	aq := db.Model(&Arrival{}).Where("group_id = ?", gid)
	if filterPoint != 0 {
		aq = aq.Where("pickup_point_id = ?", filterPoint)
	}
	var arrivals []Arrival
	if err := aq.Find(&arrivals).Error; err != nil {
		return nil, err
	}
	if len(arrivals) > 0 {
		arrPoint := make(map[uint64]uint64, len(arrivals))
		arrIDs := make([]uint64, len(arrivals))
		for i, a := range arrivals {
			arrPoint[a.ID] = a.PickupPointID
			arrIDs[i] = a.ID
		}
		var ais []ArrivalItem
		if err := db.Where("arrival_id IN ?", arrIDs).Find(&ais).Error; err != nil {
			return nil, err
		}
		for _, ai := range ais {
			l := ensure(arrPoint[ai.ArrivalID], ai.SKUID)
			l.ReceivedQty += ai.ReceivedQty
			l.DamagedQty += ai.DamagedQty
			l.WrongQty += ai.WrongQty
			l.QualifiedQty += ai.QualifiedQty
			l.AllocatedQty += ai.AllocatedQty
			l.DisposedQty += ai.DisposedQty
		}
	}

	outLines := make([]FulfillmentLine, 0, len(lines))
	for _, l := range lines {
		l.AllocatedUndeliveredQty = l.AllocatedQty - l.DeliveredQty
		l.UnallocatedQty = l.QualifiedQty - l.AllocatedQty - l.DisposedQty
		l.QuarantinedQty = l.DamagedQty + l.WrongQty
		outLines = append(outLines, *l)
	}
	sort.Slice(outLines, func(i, j int) bool {
		if outLines[i].PickupPointID != outLines[j].PickupPointID {
			return outLines[i].PickupPointID < outLines[j].PickupPointID
		}
		return outLines[i].SKUID < outLines[j].SKUID
	})
	return GroupFulfillment{
		GroupID:         g.ID,
		GroupStatus:     g.Status,
		Decision:        g.Decision,
		ReadyOrders:     readyOrders,
		CompletedOrders: completedOrders,
		Lines:           outLines,
	}, nil
}

// @Summary A118 余货、破损及错货列表
// @Tags 后台履约
// @Security AdminBearer
// @Param group_id query int false "团 ID"
// @Param pickup_point_id query int false "点位 ID"
// @Param arrival_id query int false "到货批次 ID"
// @Param type query string false "overage、damaged 或 wrong"
// @Param status query string false "open 或 resolved"
// @Param page query int false "页码"
// @Param page_size query int false "每页数量"
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]InventoryException}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/inventory-exceptions [get]
func adminInventoryExceptions(c *gin.Context, db *gorm.DB) (any, error) {
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	q := sc.apply(db.Model(&InventoryException{}))
	q, err = filterIDs(c, q, "group_id", "pickup_point_id", "arrival_id")
	if err != nil {
		return nil, err
	}
	switch t := c.Query("type"); t {
	case "":
	case ExcOverage, ExcDamaged, ExcWrong:
		q = q.Where("type = ?", t)
	default:
		return nil, catalog.ErrInvalid
	}
	switch s := c.Query("status"); s {
	case "":
	case ExcOpen, ExcResolved:
		q = q.Where("status = ?", s)
	default:
		return nil, catalog.ErrInvalid
	}
	var rows []InventoryException
	page, err := catalog.Paginate(c, q.Order("created_at DESC"), &rows)
	for i := range rows {
		rows[i] = rows[i].present()
	}
	return page, err
}

type ResolveExceptionRequest struct {
	Action   string `json:"action"`
	Evidence string `json:"evidence"`
	Remark   string `json:"remark"`
}

// @Summary A119 登记调出、隔离或处理结果
// @Tags 后台履约
// @Security AdminBearer
// @Accept json
// @Param id path int true "异常记录 ID"
// @Param body body ResolveExceptionRequest true "处理结果与凭证"
// @Success 200 {object} catalog.Response{data=InventoryException}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/inventory-exceptions/{id}/resolve [post]
func adminResolveException(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	sc, err := adminScope(c, db)
	if err != nil {
		return nil, err
	}
	var in ResolveExceptionRequest
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	in.Action = strings.TrimSpace(in.Action)
	in.Evidence = strings.TrimSpace(in.Evidence)
	in.Remark = strings.TrimSpace(in.Remark)
	switch in.Action {
	case "transfer_out", "quarantine", "dispose", "keep":
	default:
		return nil, catalog.ErrInvalid
	}
	if in.Evidence == "" || utf8.RuneCountInString(in.Evidence) > 512 || utf8.RuneCountInString(in.Remark) > 512 {
		return nil, catalog.ErrInvalid
	}

	var out InventoryException
	err = db.Transaction(func(tx *gorm.DB) error {
		var exc InventoryException
		if err := tx.Clauses(writeLock).Take(&exc, id).Error; err != nil {
			return err
		}
		if err := sc.allowPoint(exc.PickupPointID); err != nil {
			return err
		}
		if exc.Status != ExcOpen {
			return catalog.ErrConflict
		}
		// Qualified overage transferred out or disposed reduces unallocated qualified balance.
		if exc.Type == ExcOverage && (in.Action == "transfer_out" || in.Action == "dispose") {
			var ai ArrivalItem
			if err := tx.Clauses(writeLock).Take(&ai, exc.ArrivalItemID).Error; err != nil {
				return err
			}
			unalloc := ai.QualifiedQty - ai.AllocatedQty - ai.DisposedQty
			if unalloc < exc.Quantity {
				return catalog.ErrConflict
			}
			if err := one(tx.Model(&ArrivalItem{}).Where("id = ? AND disposed_qty = ?", ai.ID, ai.DisposedQty).
				Update("disposed_qty", gorm.Expr("disposed_qty + ?", exc.Quantity))); err != nil {
				return err
			}
		}
		now := tx.NowFunc().UTC()
		if err := one(tx.Model(&exc).Where("status = ?", ExcOpen).Updates(map[string]any{
			"status":      ExcResolved,
			"action":      in.Action,
			"evidence":    in.Evidence,
			"remark":      in.Remark,
			"resolved_by": sc.AdminID,
			"resolved_at": now,
		})); err != nil {
			return err
		}
		exc.Status = ExcResolved
		exc.Action = in.Action
		exc.Evidence = in.Evidence
		exc.Remark = in.Remark
		exc.ResolvedBy = sc.AdminID
		exc.ResolvedAt = &now
		if err := catalog.Audit(c, tx, "inventory_exception", exc.ID, "inventory_exception.resolve",
			fmt.Sprintf("type=%s qty=%d status=%s", exc.Type, exc.Quantity, ExcOpen),
			fmt.Sprintf("status=%s action=%s evidence=%s", ExcResolved, in.Action, in.Evidence)); err != nil {
			return err
		}
		out = exc.present()
		return nil
	})
	return out, err
}
