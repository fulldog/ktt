package trade

import (
	"fmt"
	"strconv"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/marketing"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
)

// RefundClear deliberately uses an allowlist: new or disputed refund states
// must not silently pass the procurement or handover gate.
func RefundClear(o Order) bool {
	return o.RefundingCents == 0 && (o.RefundStatus == RefundNone || o.RefundStatus == "" || o.RefundStatus == RefundPartial)
}

type Counts struct {
	Participants int64 `json:"participants"`
	Quantity     int64 `json:"quantity"`
	Orders       int64 `json:"orders"`
}

type decisionFacts struct {
	Counts
	blocked    bool
	activities []uint64
}

// The group lock excludes new reservations, cancellations, settlements and
// refunds. Use current reads even if the caller already opened an RR snapshot.
func inspect(tx *gorm.DB, gid uint64) (decisionFacts, error) {
	var f decisionFacts
	var orders []Order
	if err := tx.Clauses(writeLock).Select("id,user_id,status,refund_status,paid_cents,refunded_cents,refunding_cents,payable_cents,activity_id").
		Where("group_id = ?", gid).Order("id").Find(&orders).Error; err != nil {
		return f, err
	}
	for _, o := range orders {
		if o.Status == Pending || o.RefundingCents != 0 || o.RefundedCents < 0 || o.RefundedCents > o.PaidCents {
			f.blocked = true
			return f, nil
		}
	}
	var items []Item
	if err := tx.Clauses(readLock).Table("t_order_item AS i").
		Joins("JOIN t_order o ON o.id = i.order_id").Where("o.group_id = ?", gid).
		Select("i.order_id,i.quantity,i.refunded_qty,i.refunding_qty").
		Order("i.order_id,i.sku_id").Find(&items).Error; err != nil {
		return f, err
	}
	net := make(map[uint64]int64, len(orders))
	for _, it := range items {
		if it.RefundingQty != 0 || it.RefundedQty < 0 || it.RefundedQty > it.Quantity {
			f.blocked = true
			return f, nil
		}
		net[it.OrderID] += it.Quantity - it.RefundedQty
	}
	var receipts []Payment
	if err := tx.Clauses(readLock).Table("t_payment AS p").
		Joins("JOIN t_order o ON o.id = p.order_id").Where("o.group_id = ?", gid).
		Select("p.order_id,p.status,p.amount_cents,p.late").Order("p.order_id").Find(&receipts).Error; err != nil {
		return f, err
	}
	byOrder := make(map[uint64]Payment, len(receipts))
	for _, p := range receipts {
		if p.Status == PaymentPending {
			f.blocked = true
			return f, nil
		}
		byOrder[p.OrderID] = p
	}
	users := map[uint64]bool{}
	activities := map[uint64]bool{}
	for _, o := range orders {
		p := byOrder[o.ID]
		if o.Status == Cancelled {
			if o.PaidCents != o.RefundedCents || !(RefundClear(o) || o.RefundStatus == RefundFull) ||
				(p.Status == PaymentSuccess && p.AmountCents != o.PaidCents) {
				f.blocked = true
				return f, nil
			}
			continue
		}
		if (o.Status != Paid && o.Status != Ready && o.Status != Completed) || !RefundClear(o) ||
			p.Status != PaymentSuccess || p.Late || p.AmountCents != o.PaidCents || o.PaidCents != o.PayableCents {
			f.blocked = true
			return f, nil
		}
		if net[o.ID] <= 0 {
			f.blocked = true
			return f, nil
		}
		users[o.UserID] = true
		f.Quantity += net[o.ID]
		f.Orders++
		if o.ActivityID != 0 && !activities[o.ActivityID] {
			activities[o.ActivityID] = true
			f.activities = append(f.activities, o.ActivityID)
		}
	}
	f.Participants = int64(len(users))
	return f, nil
}

// Reevaluate runs inside the caller's transaction. Pending holds are normal:
// returning "pending", nil lets a refund commit without admitting procurement.
// A final decision never changes as a result of subsequent shortages.
func Reevaluate(tx *gorm.DB, groupID uint64) (string, error) {
	if err := transaction(tx); err != nil {
		return "", err
	}
	var g group.Group
	if err := tx.Clauses(writeLock).Take(&g, groupID).Error; err != nil {
		return "", err
	}
	if g.Status != "closed" || g.Decision != Pending {
		return g.Decision, nil
	}
	f, err := inspect(tx, g.ID)
	if err != nil {
		return "", err
	}
	if f.blocked {
		return Pending, nil
	}
	result := "success"
	if f.Quantity < g.MinQuantity {
		result = "review"
	}
	for _, id := range f.activities {
		var a marketing.Activity
		if err := tx.Clauses(writeLock).Where("group_id = ?", g.ID).Take(&a, id).Error; err != nil {
			return "", err
		}
		if a.Type == marketing.GroupBuy {
			d, err := marketing.Decide(tx, id)
			if err != nil {
				return "", err
			}
			if d.Status != marketing.Formed {
				result = "review"
			}
		}
	}
	if err := one(tx.Model(&g).Where("status = ? AND decision = ?", "closed", Pending).
		Updates(map[string]any{"decision": result, "version": gorm.Expr("version + 1")})); err != nil {
		return "", err
	}
	if err := tx.Create(&foundation.AuditLog{ActorType: "system", ObjectType: "group", ObjectID: g.ID,
		Action: "group.decide", BeforeSummary: Pending, TraceID: "trade.decide",
		AfterSummary: fmt.Sprintf("decision=%s minimum=%d quantity=%d participants=%d orders=%d", result, g.MinQuantity, f.Quantity, f.Participants, f.Orders),
	}).Error; err != nil {
		return "", err
	}
	if result == "success" && g.MinQuantity > 0 && f.Orders > 0 {
		if err := notify.Enqueue(tx, notify.Event{Type: notify.GroupSuccess, BusinessID: g.ID, ExpiresAt: g.PickupEnd,
			Data: map[string]string{"group_id": strconv.FormatUint(g.ID, 10), "quantity": strconv.FormatInt(f.Quantity, 10)}}); err != nil {
			return "", err
		}
	}
	return result, nil
}

// CheckProcurement must precede initial snapshot creation in the same tx.
// Even after formation, a new refund hold blocks the initial snapshot.
func CheckProcurement(tx *gorm.DB, groupID uint64) error {
	if err := transaction(tx); err != nil {
		return err
	}
	var g group.Group
	if err := tx.Clauses(writeLock).Take(&g, groupID).Error; err != nil {
		return err
	}
	if g.Status != "closed" || g.Decision != "success" {
		return catalog.ErrConflict
	}
	f, err := inspect(tx, g.ID)
	if err != nil {
		return err
	}
	if f.blocked || f.Quantity <= 0 {
		return catalog.ErrConflict
	}
	return nil
}
