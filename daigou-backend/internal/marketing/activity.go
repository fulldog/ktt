package marketing

import (
	"time"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
)

func one(result *gorm.DB) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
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

// The order service alone writes the group and SKU inventory. These projections
// validate the binding without creating a group/order import cycle.
type groupGate struct {
	Status   string
	CutoffAt time.Time
}

func gate(db *gorm.DB, id uint64, lock bool) (groupGate, error) {
	var g groupGate
	if !validID(id) {
		return g, catalog.ErrInvalid
	}
	err := current(db, lock).Table("t_group").Select("status, cutoff_at").Where("id = ?", id).Take(&g).Error
	return g, err
}

type offer struct {
	SKUID      uint64 `gorm:"column:sku_id"`
	ProductID  uint64
	PriceCents int64
	Capacity
}

// Capacity mirrors the group detail calculation: SKU available already
// excludes frozen reservations, while the group cap counts both holds and sales.
type Capacity struct {
	LimitQty     int64
	ReservedQty  int64
	SoldQty      int64
	SKUAvailable int64 `gorm:"column:sku_available"`
}

func (c Capacity) remaining() int64 {
	return max(0, min(c.SKUAvailable, c.LimitQty-c.ReservedQty-c.SoldQty))
}

const capacityColumns = "gi.limit_qty, gi.reserved_qty, gi.sold_qty, s.available AS sku_available"

func groupOffers(db *gorm.DB) *gorm.DB {
	return db.Table("t_group_item AS gi").
		Joins("JOIN t_sku AS s ON s.id = gi.sku_id AND s.product_id = gi.product_id").
		Where("s.active = ? AND s.price_cents > 0 AND gi.price_cents > 0", true)
}

func liveProducts(db *gorm.DB) *gorm.DB {
	return groupOffers(db).
		Joins("JOIN t_activity AS a ON a.group_id = gi.group_id").
		Joins("JOIN t_activity_product AS ap ON ap.activity_id = a.id AND ap.sku_id = gi.sku_id").
		Where("ap.price_cents <= gi.price_cents")
}

func offers(db *gorm.DB, groupID uint64, ids []uint64, lock bool) (map[uint64]offer, error) {
	var rows []offer
	err := groupOffers(current(db, lock)).
		Select("gi.sku_id, gi.product_id, gi.price_cents, "+capacityColumns).
		Where("gi.group_id = ? AND gi.sku_id IN ?", groupID, ids).
		Order("gi.sku_id").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) != len(ids) {
		return nil, catalog.ErrConflict
	}
	result := make(map[uint64]offer, len(rows))
	for _, r := range rows {
		result[r.SKUID] = r
	}
	return result, nil
}

func checkActivity(db *gorm.DB, in Input, qty int64, lock bool) (Activity, error) {
	var a Activity
	g, err := gate(db, in.GroupID, lock)
	if err != nil {
		return a, err
	}
	ids := make([]uint64, len(in.Lines))
	for i, l := range in.Lines {
		ids[i] = l.SKUID
	}
	all, err := offers(db, in.GroupID, ids, lock)
	if err != nil {
		return a, err
	}
	if err := current(db, lock).Take(&a, in.ActivityID).Error; err != nil {
		return a, err
	}
	now := db.NowFunc()
	if g.Status != "open" || !now.Before(g.CutoffAt) || a.GroupID != in.GroupID || !a.Enabled || !a.active(now) || a.Decision != "" {
		return a, catalog.ErrConflict
	}
	if err := current(db, lock).Where("activity_id = ? AND sku_id IN ?", a.ID, ids).
		Order("sku_id").Find(&a.Products).Error; err != nil {
		return a, err
	}
	if len(a.Products) != len(ids) {
		return a, catalog.ErrConflict
	}
	for i, item := range a.Products {
		l := in.Lines[i]
		o := all[l.SKUID]
		if item.SKUID != l.SKUID || item.PriceCents > l.PriceCents || item.Available < l.Qty ||
			o.ProductID != l.ProductID || o.PriceCents != l.PriceCents || o.remaining() < l.Qty {
			return a, catalog.ErrConflict
		}
	}
	// Locking read, not an old repeatable-read snapshot after waiting for the
	// activity mutex. Reserved and paid units both count against the person cap.
	var reservations []PointsRecord
	if err := current(db, lock).Select("quantity").Where("activity_id = ? AND user_id = ? AND quantity > 0", a.ID, in.UserID).
		Find(&reservations).Error; err != nil {
		return a, err
	}
	for _, r := range reservations {
		qty += r.Quantity
	}
	if qty > a.PerUser {
		return a, catalog.ErrConflict
	}
	return a, nil
}

func moveStock(tx *gorm.DB, id uint64, qty map[uint64]int64, operation string, restore bool) error {
	if id == 0 {
		return nil
	}
	for _, sku := range sortedIDs(qty) {
		n := qty[sku]
		q := tx.Model(&ActivityProduct{}).Where("activity_id = ? AND sku_id = ?", id, sku)
		changes := map[string]any{}
		switch operation {
		case reserved:
			q = q.Where("available >= ?", n)
			changes["available"] = gorm.Expr("available - ?", n)
			changes["frozen"] = gorm.Expr("frozen + ?", n)
		case released, paid:
			q = q.Where("frozen >= ?", n)
			changes["frozen"] = gorm.Expr("frozen - ?", n)
			if operation == paid {
				changes["sold"] = gorm.Expr("sold + ?", n)
			} else {
				changes["available"] = gorm.Expr("available + ?", n)
			}
		case refunded:
			q = q.Where("sold >= ?", n)
			changes["sold"] = gorm.Expr("sold - ?", n)
			if restore {
				changes["available"] = gorm.Expr("available + ?", n)
			}
		default:
			return catalog.ErrInvalid
		}
		if err := one(q.Updates(changes)); err != nil {
			return err
		}
	}
	return nil
}

type Decision struct {
	Status   string          `json:"status"`
	Quantity int64           `json:"quantity"`
	Orders   []OrderProgress `json:"orders"`
}

type OrderProgress struct {
	OrderID  uint64 `json:"order_id"`
	State    string `json:"state"`
	Quantity int64  `json:"quantity"`
	NetCents int64  `json:"net_cents"`
}

// Decide freezes the first result after sales close. Review is a procurement
// block, not permission to refund. Subsequent calls return live order progress
// without re-evaluating the threshold after a shortage.
func Decide(tx *gorm.DB, activityID uint64) (Decision, error) {
	var out Decision
	if err := transaction(tx); err != nil {
		return out, err
	}
	var a Activity
	if err := tx.Select("group_id").Take(&a, activityID).Error; err != nil {
		return out, err
	}
	g, err := gate(tx, a.GroupID, true)
	if err != nil {
		return out, err
	}
	if err := current(tx, true).Take(&a, activityID).Error; err != nil {
		return out, err
	}
	if a.Type != GroupBuy {
		return out, catalog.ErrInvalid
	}
	now := tx.NowFunc()
	if a.Enabled && now.Before(a.EndsAt) && g.Status == "open" && now.Before(g.CutoffAt) {
		return out, catalog.ErrConflict
	}
	if err := current(tx, true).Model(&PointsRecord{}).Select("order_id, state, quantity, net_cents").
		Where("activity_id = ? AND state <> ?", a.ID, released).Order("order_id").Find(&out.Orders).Error; err != nil {
		return out, err
	}
	out.Status, out.Quantity = a.Decision, a.DecidedQty
	if out.Status != "" {
		return out, nil
	}
	for _, o := range out.Orders {
		if o.State == reserved {
			return Decision{}, catalog.ErrConflict
		}
		out.Quantity += o.Quantity
	}
	out.Status = Review
	if out.Quantity >= a.MinQty && g.Status != "cancelled" {
		out.Status = Formed
	}
	err = one(tx.Model(&a).Where("decision = ?", "").Updates(map[string]any{"decision": out.Status, "decided_qty": out.Quantity, "enabled": false}))
	return out, err
}
