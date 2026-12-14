package group

import (
	"maps"
	"slices"
	"time"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

func keys(set map[uint64]bool) []uint64 { return slices.Sorted(maps.Keys(set)) }

func productIDs(items []Item) []uint64 {
	set := make(map[uint64]bool, len(items))
	for _, item := range items {
		set[item.ProductID] = true
	}
	return keys(set)
}

// Grant setup (zoneID == 0) can precede publication. Group configuration
// and new trades additionally require a live zone and published products.
func lockReferences(tx *gorm.DB, products, points []uint64, zoneID uint64) error {
	var ids []uint64
	query := tx.Model(&catalog.Product{}).Clauses(readLock).Where("id IN ?", products)
	if zoneID != 0 {
		query = query.Where("zone_id = ? AND published = ?", zoneID, true)
	}
	if err := query.Order("id").Pluck("id", &ids).Error; err != nil {
		return err
	}
	if len(ids) != len(products) {
		return catalog.ErrConflict
	}
	if zoneID != 0 {
		var zone catalog.Zone
		if err := tx.Clauses(readLock).Take(&zone, zoneID).Error; err != nil {
			return err
		}
		if !zone.Enabled {
			return catalog.ErrConflict
		}
	}
	if err := tx.Model(&pickup.Point{}).Clauses(readLock).Where("id IN ? AND enabled = ?", points, true).
		Order("id").Pluck("id", &ids).Error; err != nil {
		return err
	}
	if len(ids) != len(points) {
		return catalog.ErrConflict
	}
	return nil
}

func covers(active map[pair]bool, products []uint64, pointID uint64) bool {
	for _, productID := range products {
		if !active[pair{productID, pointID}] {
			return false
		}
	}
	return len(products) != 0
}

func authorize(tx *gorm.DB, userID uint64, products, points []uint64) error {
	if !validID(userID) || len(points) == 0 {
		return endpoint.ErrForbidden
	}
	set, err := scopeSet(tx, userID, readLock)
	if err != nil {
		return err
	}
	return set.check(tx.NowFunc(), products, points)
}

func (set ScopeResult) check(now time.Time, products, points []uint64) error {
	active := set.grants(now)
	for _, id := range points {
		if !covers(active, products, id) {
			return endpoint.ErrForbidden
		}
	}
	return nil
}

// An expiring grant may lapse while waiting on a product or SKU lock. Check
// both before and after acquiring those locks, using the locked grant set.
func lockOffer(tx *gorm.DB, g Group, items []Item, points []uint64, publishing bool) error {
	products := productIDs(items)
	set, err := scopeSet(tx, g.LeaderID, readLock)
	if err != nil {
		return err
	}
	if err := set.check(tx.NowFunc(), products, points); err != nil {
		return err
	}
	if err := lockReferences(tx, products, points, g.ZoneID); err != nil {
		return err
	}
	ids := make([]uint64, len(items))
	for i, item := range items {
		ids[i] = item.SKUID
	}
	// A stock writer must not upgrade shared SKU locks after competing
	// transactions have already locked the same SKUs for another group.
	lock := writeLock
	if publishing {
		lock = readLock
	}
	var skus []variant.SKU
	if err := tx.Clauses(lock).Where("id IN ?", ids).Order("id").Find(&skus).Error; err != nil {
		return err
	}
	byID := make(map[uint64]variant.SKU, len(skus))
	for _, sku := range skus {
		byID[sku.ID] = sku
	}
	for _, item := range items {
		sku := byID[item.SKUID]
		if !sku.Active || sku.ProductID != item.ProductID || sku.PriceCents <= 0 || (publishing && item.LimitQty > sku.Available) {
			return catalog.ErrConflict
		}
	}
	return set.check(tx.NowFunc(), products, points)
}

// CheckLeader verifies the current role and one exact grant. Pass the caller's
// transaction so the share locks protect the subsequent operation.
func CheckLeader(tx *gorm.DB, userID, productID, pointID uint64) error {
	if !validID(productID) || !validID(pointID) {
		return catalog.ErrInvalid
	}
	return authorize(tx, userID, []uint64{productID}, []uint64{pointID})
}

func lockedItems(tx *gorm.DB, groupID uint64, exclusive bool) ([]Item, error) {
	lock := readLock
	if exclusive {
		lock = writeLock
	}
	var rows []Item
	err := tx.Clauses(lock).Where("group_id = ?", groupID).Order("sku_id").Find(&rows).Error
	return rows, err
}

// CheckLeaderGroup authorizes a leader's own group, including after cutoff.
// A zero pointID requires coverage of all configured points.
func CheckLeaderGroup(tx *gorm.DB, userID, groupID, pointID uint64) error {
	if !validID(groupID) {
		return catalog.ErrInvalid
	}
	var g Group
	if err := tx.Clauses(readLock).Take(&g, groupID).Error; err != nil {
		return err
	}
	if userID != g.LeaderID {
		return endpoint.ErrForbidden
	}
	points := g.PickupPointIDs
	if pointID != 0 {
		if !slices.Contains(points, pointID) {
			return endpoint.ErrForbidden
		}
		points = []uint64{pointID}
	}
	rows, err := lockedItems(tx, groupID, false)
	if err != nil {
		return err
	}
	return authorize(tx, userID, productIDs(rows), points)
}

func (g Group) open(now time.Time) bool {
	return g.Status == "open" && now.Before(g.CutoffAt)
}

// LockForTrade serializes a new trade with edits and cutoff. Call inside the
// order transaction, before adjusting SKUs. The caller still checks the quote
// version, requested SKU membership, available stock, prices and quantities.
func LockForTrade(tx *gorm.DB, groupID, pointID uint64) (Group, error) {
	if !validID(groupID) || !validID(pointID) {
		return Group{}, catalog.ErrInvalid
	}
	var g Group
	if err := tx.Clauses(writeLock).Take(&g, groupID).Error; err != nil {
		return Group{}, err
	}
	if !g.open(tx.NowFunc()) || !slices.Contains(g.PickupPointIDs, pointID) {
		return Group{}, catalog.ErrConflict
	}
	items, err := lockedItems(tx, groupID, true)
	if err != nil {
		return Group{}, err
	}
	if err := lockOffer(tx, g, items, []uint64{pointID}, false); err != nil {
		return Group{}, err
	}
	if !g.open(tx.NowFunc()) {
		return Group{}, catalog.ErrConflict
	}
	return g, nil
}

// MarkTraded freezes terms even after all reservations have been released.
// Call in the same transaction as the first successful reservation.
func MarkTraded(tx *gorm.DB, groupID uint64) error {
	if !validID(groupID) {
		return catalog.ErrInvalid
	}
	return tx.Model(&Group{}).Where("id = ? AND trade_locked = ?", groupID, false).
		Update("trade_locked", true).Error
}
