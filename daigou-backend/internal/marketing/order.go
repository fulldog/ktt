package marketing

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
)

const (
	reserved  = "reserved"
	released  = "released"
	paid      = "paid"
	refunded  = "refunded"
	delivered = "delivered"
	points    = "points"
	growth    = "growth"
)

type snapshot struct {
	Input
	Pricing
	Returned []UnitKey `json:"returned"`
}

func sortedIDs(m map[uint64]int64) []uint64 {
	ids := make([]uint64, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func quantities(lines []Line) map[uint64]int64 {
	m := make(map[uint64]int64, len(lines))
	for _, l := range lines {
		m[l.SKUID] = l.Qty
	}
	return m
}

func lockUser(tx *gorm.DB, id uint64, newTrade bool) (member.User, error) {
	var u member.User
	if err := current(tx, true).Take(&u, id).Error; err != nil {
		return u, err
	}
	if u.Blacklisted && newTrade {
		return u, endpoint.ErrForbidden
	}
	return u, nil
}

// Reserve must run inside the caller's idempotent C30 transaction, before
// deducting ordinary inventory. Persist the returned allocations on that order.
func Reserve(tx *gorm.DB, orderID uint64, in Input, version string) (Pricing, error) {
	var p Pricing
	if err := transaction(tx); err != nil {
		return p, err
	}
	if !validID(orderID) || !validID(in.UserID) || version == "" {
		return p, catalog.ErrInvalid
	}
	if in.Enabled {
		if _, err := lockUser(tx, in.UserID, true); err != nil {
			return p, err
		}
	}
	p, err := price(tx, in, true)
	if err != nil {
		return Pricing{}, err
	}
	if version != p.Version {
		return Pricing{}, catalog.ErrConflict
	}
	if !in.Enabled {
		return p, nil
	}
	if in.UserCouponID != 0 {
		if err := one(tx.Model(&UserCoupon{}).Where("id = ? AND user_id = ? AND status = ? AND expires_at > ?", in.UserCouponID, in.UserID, Available, tx.NowFunc().UTC()).
			Updates(map[string]any{"status": Held, "order_id": orderID})); err != nil {
			return Pricing{}, err
		}
	}
	if err := moveStock(tx, in.ActivityID, quantities(in.Lines), reserved, false); err != nil {
		return Pricing{}, err
	}
	raw, err := json.Marshal(snapshot{Input: in, Pricing: p})
	if err != nil {
		return Pricing{}, err
	}
	r := PointsRecord{UserID: in.UserID, OrderID: orderID, ReservationID: &orderID, EventNo: fmt.Sprintf("reserve:%d", orderID),
		AssetType: points, Kind: reserved, State: reserved, ActivityID: in.ActivityID, Quantity: int64(len(p.Units)), NetCents: p.PayableCents, Snapshot: string(raw)}
	if err := tx.Create(&r).Error; err != nil {
		return Pricing{}, err
	}
	return p, nil
}

type orderState struct {
	PointsRecord
	s        snapshot
	activity Activity
	user     member.User
}

func loadOrder(tx *gorm.DB, id uint64) (orderState, error) {
	var o orderState
	if err := transaction(tx); err != nil {
		return o, err
	}
	if !validID(id) {
		return o, catalog.ErrInvalid
	}
	// As in Reserve, take the member lock before the activity and quota. This
	// also serializes handover with expiry and redemption for the same wallet.
	var ref PointsRecord
	if err := tx.Select("user_id", "activity_id").Where("reservation_id = ?", id).Take(&ref).Error; err != nil {
		return o, err
	}
	u, err := lockUser(tx, ref.UserID, false)
	if err != nil {
		return o, err
	}
	o.user = u
	if ref.ActivityID != 0 {
		if err := current(tx, true).Take(&o.activity, ref.ActivityID).Error; err != nil {
			return o, err
		}
	}
	if err := current(tx, true).Where("reservation_id = ?", id).Take(&o.PointsRecord).Error; err != nil {
		return o, err
	}
	if err := json.Unmarshal([]byte(o.Snapshot), &o.s); err != nil {
		return o, err
	}
	return o, nil
}

func (o *orderState) transition(tx *gorm.DB, next string) error {
	raw, err := json.Marshal(o.s)
	if err != nil {
		return err
	}
	return one(tx.Model(&o.PointsRecord).Where("state = ?", o.State).Updates(map[string]any{
		"state": next, "quantity": o.Quantity, "net_cents": o.NetCents, "snapshot": string(raw),
	}))
}

func (o *orderState) coupon(tx *gorm.DB, from, to string) error {
	if o.s.UserCouponID == 0 {
		return nil
	}
	var c UserCoupon
	if err := current(tx, true).Where("user_id = ? AND order_id = ? AND status = ?", o.UserID, o.OrderID, from).
		Take(&c, o.s.UserCouponID).Error; err != nil {
		return err
	}
	orderID := o.OrderID
	if to == Available {
		orderID = 0
		if !tx.NowFunc().Before(c.ExpiresAt) {
			to = Expired
		}
	}
	return one(tx.Model(&c).Where("status = ?", from).Updates(map[string]any{"status": to, "order_id": orderID}))
}

// Release is only for channel-confirmed unpaid cancellations, including timeout.
func Release(tx *gorm.DB, orderID uint64) error {
	o, err := loadOrder(tx, orderID)
	if err != nil || o.State == released {
		return err
	}
	if o.State != reserved {
		return catalog.ErrConflict
	}
	if err := o.coupon(tx, Held, Available); err != nil {
		return err
	}
	if err := moveStock(tx, o.ActivityID, quantities(o.s.Lines), released, true); err != nil {
		return err
	}
	o.Quantity, o.NetCents = 0, 0
	return o.transition(tx, released)
}

func (o *orderState) ledger(tx *gorm.DB, kind, event string, before, after int64, details string) error {
	for _, asset := range []string{points, growth} {
		rate := o.s.PointsPerYuan
		if asset == growth {
			rate = o.s.GrowthPerYuan
		}
		old, _ := divProduct(before, rate, 100)
		next, _ := divProduct(after, rate, 100)
		r := PointsRecord{UserID: o.UserID, OrderID: o.OrderID, EventNo: event, AssetType: asset,
			Kind: kind, PendingDelta: next - old, Snapshot: details}
		if kind == delivered {
			r.Delta = old
			if asset == points {
				r.Remaining = old
				if o.s.ValidDays > 0 {
					deadline := tx.NowFunc().UTC().AddDate(0, 0, o.s.ValidDays)
					r.ExpiresAt = &deadline
				}
			}
		}
		if err := tx.Create(&r).Error; err != nil {
			return err
		}
	}
	return nil
}

// Pay follows verified payment, never a client-side payment notification.
func Pay(tx *gorm.DB, orderID uint64) error {
	o, err := loadOrder(tx, orderID)
	if err != nil {
		return err
	}
	switch o.State {
	case paid, refunded, delivered:
		return nil
	case reserved:
	default:
		return catalog.ErrConflict
	}
	if err := o.coupon(tx, Held, Used); err != nil {
		return err
	}
	if err := moveStock(tx, o.ActivityID, quantities(o.s.Lines), paid, false); err != nil {
		return err
	}
	if err := o.ledger(tx, paid, fmt.Sprintf("pay:%d", orderID), 0, o.NetCents, ""); err != nil {
		return err
	}
	return o.transition(tx, paid)
}

type RefundResult struct {
	RefundCents int64 `json:"refund_cents"`
	NetCents    int64 `json:"net_cents"`
	Quantity    int64 `json:"quantity"`
}

type refundReceipt struct {
	RefundResult
	Units []UnitKey `json:"units"`
}

// Refund applies one successful channel refund. Idempotent replays return its
// original receipt even if more refunds or handover have since occurred.
func Refund(tx *gorm.DB, orderID uint64, refundNo string, units []UnitKey, beforeCutoff bool) (RefundResult, error) {
	var zero RefundResult
	if strings.TrimSpace(refundNo) == "" || len(refundNo) > 96 || len(units) == 0 || len(units) > 10000 {
		return zero, catalog.ErrInvalid
	}
	o, err := loadOrder(tx, orderID)
	if err != nil {
		return zero, err
	}
	keys := append([]UnitKey(nil), units...)
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].SKUID != keys[j].SKUID {
			return keys[i].SKUID < keys[j].SKUID
		}
		return keys[i].Seq < keys[j].Seq
	})
	event := "refund:" + refundNo
	var existing PointsRecord
	res := current(tx, true).Where("user_id = ? AND event_no = ? AND asset_type = ?", o.UserID, event, points).Limit(1).Find(&existing)
	if res.Error != nil {
		return zero, res.Error
	}
	if res.RowsAffected != 0 {
		var r refundReceipt
		if err := json.Unmarshal([]byte(existing.Snapshot), &r); err != nil {
			return zero, err
		}
		if existing.OrderID != orderID || fingerprint(keys) != fingerprint(r.Units) {
			return zero, catalog.ErrConflict
		}
		return r.RefundResult, nil
	}
	if o.State != paid {
		return zero, catalog.ErrConflict
	}
	available := map[UnitKey]int64{}
	for _, unit := range o.s.Units {
		available[unit.UnitKey] = unit.NetCents
	}
	for _, key := range o.s.Returned {
		delete(available, key)
	}
	quantity := map[uint64]int64{}
	before := o.NetCents
	for _, key := range keys {
		cents, ok := available[key]
		if !ok {
			return zero, catalog.ErrConflict
		}
		delete(available, key)
		o.NetCents -= cents
		o.Quantity--
		quantity[key.SKUID]++
	}
	o.s.Returned = append(o.s.Returned, keys...)
	next := paid
	if o.Quantity == 0 {
		if err := o.coupon(tx, Used, Available); err != nil {
			return zero, err
		}
		next = refunded
	}
	if err := moveStock(tx, o.ActivityID, quantity, refunded, beforeCutoff); err != nil {
		return zero, err
	}
	out := RefundResult{before - o.NetCents, o.NetCents, o.Quantity}
	raw, err := json.Marshal(refundReceipt{out, keys})
	if err != nil {
		return zero, err
	}
	if err := o.ledger(tx, refunded, event, before, o.NetCents, string(raw)); err != nil {
		return zero, err
	}
	return out, o.transition(tx, next)
}

// Handover converts the outstanding rewards exactly once in the verification transaction.
func Handover(tx *gorm.DB, orderID uint64) error {
	o, err := loadOrder(tx, orderID)
	if err != nil || o.State == delivered {
		return err
	}
	if o.State != paid || o.Quantity <= 0 || o.activity.Type == GroupBuy && o.activity.Decision != Formed {
		return catalog.ErrConflict
	}
	u := o.user
	p, _ := divProduct(o.NetCents, o.s.PointsPerYuan, 100)
	g, _ := divProduct(o.NetCents, o.s.GrowthPerYuan, 100)
	if u.Points > math.MaxInt64-p || u.Growth > math.MaxInt64-g {
		return catalog.ErrConflict
	}
	if err := o.ledger(tx, delivered, fmt.Sprintf("handover:%d", orderID), o.NetCents, 0, ""); err != nil {
		return err
	}
	if err := tx.Model(&u).Updates(map[string]any{"points": u.Points + p, "growth": u.Growth + g}).Error; err != nil {
		return err
	}
	return o.transition(tx, delivered)
}
