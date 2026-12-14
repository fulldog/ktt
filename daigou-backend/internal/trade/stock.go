package trade

import (
	"fmt"
	"math"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

var writeLock = clause.Locking{Strength: "UPDATE"}
var readLock = clause.Locking{Strength: "SHARE"}

func one(r *gorm.DB) error {
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 1 {
		return catalog.ErrConflict
	}
	return nil
}

func transaction(tx *gorm.DB) error {
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return gorm.ErrInvalidTransaction
	}
	return nil
}

// LockOrder is the common refund/fulfillment lock order. The initial lookup
// only resolves the immutable parent ID. All decisions use current reads.
func LockOrder(tx *gorm.DB, id uint64) (group.Group, Order, []Item, error) {
	var g group.Group
	var o Order
	var items []Item
	if err := transaction(tx); err != nil {
		return g, o, nil, err
	}
	var ref Order
	if err := tx.Select("group_id").Take(&ref, id).Error; err != nil {
		return g, o, nil, err
	}
	if err := tx.Clauses(writeLock).Take(&g, ref.GroupID).Error; err != nil {
		return g, o, nil, err
	}
	if err := tx.Clauses(writeLock).Where("group_id = ?", g.ID).Take(&o, id).Error; err != nil {
		return g, o, nil, err
	}
	if err := tx.Clauses(writeLock).Where("order_id = ?", o.ID).Order("sku_id").Find(&items).Error; err != nil {
		return g, o, nil, err
	}
	if len(items) == 0 {
		return g, o, nil, catalog.ErrConflict
	}
	return g, o, items, nil
}

const (
	reserve = "reserve"
	deduct  = "deduct"
	release = "release"
	restore = "refund"
)

// The locked group serializes group counters. Shared SKUs across unrelated
// groups are always written in ascending SKU order, including refund releases.
func moveStock(tx *gorm.DB, o Order, items []Item, kind, event string) error {
	for _, line := range items {
		q := line.Quantity
		if q <= 0 || line.OrderID != o.ID {
			return catalog.ErrConflict
		}
		gi := tx.Model(&group.Item{}).Where("group_id = ? AND sku_id = ?", o.GroupID, line.SKUID)
		var available, frozen, sold int64
		switch kind {
		case reserve:
			gi = gi.Where("limit_qty - reserved_qty - sold_qty >= ? AND price_cents = ?", q, line.PriceCents)
			available, frozen = -q, q
		case deduct:
			gi = gi.Where("reserved_qty >= ?", q)
			frozen, sold = -q, q
		case release:
			gi = gi.Where("reserved_qty >= ?", q)
			available, frozen = q, -q
		case restore:
			gi = gi.Where("sold_qty >= ?", q)
			available, sold = q, -q
		default:
			return catalog.ErrInvalid
		}
		if err := one(gi.Updates(map[string]any{
			"reserved_qty": gorm.Expr("reserved_qty + ?", frozen), "sold_qty": gorm.Expr("sold_qty + ?", sold),
		})); err != nil {
			return err
		}
		sku := tx.Model(&variant.SKU{}).Where("id = ? AND product_id = ?", line.SKUID, line.ProductID).
			Where("available >= ? AND frozen >= ?", max(-available, 0), max(-frozen, 0)).
			Where("available <= ? AND frozen <= ?", math.MaxInt64-max(available, 0), math.MaxInt64-max(frozen, 0))
		if kind == reserve {
			sku = sku.Where("active = ? AND price_cents = ?", true, line.ListPriceCents)
		}
		if err := one(sku.Updates(map[string]any{"available": gorm.Expr("available + ?", available),
			"frozen": gorm.Expr("frozen + ?", frozen), "version": gorm.Expr("version + 1")})); err != nil {
			return err
		}
		var after variant.SKU
		if err := tx.Clauses(writeLock).Take(&after, line.SKUID).Error; err != nil {
			return err
		}
		if err := tx.Create(&variant.StockLedger{SKUID: line.SKUID, EventNo: fmt.Sprintf("order:%d:%s:%s", o.ID, kind, event),
			Kind: kind, Source: "order", SourceID: o.ID, DeltaAvailable: available, DeltaFrozen: frozen,
			AvailableAfter: after.Available, FrozenAfter: after.Frozen, PriceCentsAfter: after.PriceCents}).Error; err != nil {
			return err
		}
	}
	return nil
}

// RestoreRefund returns whether this verified refund is before cutoff. Supply
// quantities by order item ID before consuming the refund holds. The caller
// deduplicates by refund state and updates item/order totals in the same tx.
func RestoreRefund(tx *gorm.DB, orderID uint64, refundNo string, qty map[uint64]int64) (bool, error) {
	if len(qty) == 0 || refundNo == "" || len(refundNo) > 64 {
		return false, catalog.ErrInvalid
	}
	g, o, items, err := LockOrder(tx, orderID)
	if err != nil {
		return false, err
	}
	if o.Status != Paid && o.Status != Ready {
		return false, catalog.ErrConflict
	}
	var changed []Item
	for _, it := range items {
		n, ok := qty[it.ID]
		if !ok {
			continue
		}
		if n <= 0 || n > it.RefundingQty || n > it.Quantity-it.RefundedQty || it.DeliveredQty != 0 {
			return false, catalog.ErrConflict
		}
		it.Quantity = n
		changed = append(changed, it)
	}
	if len(changed) != len(qty) {
		return false, catalog.ErrConflict
	}
	if g.Status != "open" || !tx.NowFunc().Before(g.CutoffAt) {
		return false, nil
	}
	return true, moveStock(tx, o, changed, restore, refundNo)
}
