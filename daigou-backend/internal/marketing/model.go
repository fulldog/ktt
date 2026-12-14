// Package marketing owns promotions, coupon issues and member asset ledgers.
package marketing

import "time"

func Models() []any {
	return []any{&DiscountRule{}, &DiscountRuleProduct{}, &Coupon{}, &UserCoupon{},
		&PointsRecord{}, &PointsGoods{}, &PointsExchange{}, &Activity{}, &ActivityProduct{}}
}

type Row struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Config struct {
	Row
	Name    string `gorm:"size:100;not null" json:"name"`
	Enabled bool   `gorm:"not null" json:"enabled"`
	Version uint64 `gorm:"not null" json:"version"`
}

type Window struct {
	StartsAt time.Time `gorm:"not null" json:"starts_at"`
	EndsAt   time.Time `gorm:"not null" json:"ends_at"`
}

func (w Window) active(now time.Time) bool {
	return !now.Before(w.StartsAt) && now.Before(w.EndsAt)
}

type DiscountRule struct {
	Config
	Window
	MinQty     int64    `gorm:"not null" json:"min_qty"`
	PayBPS     int64    `gorm:"not null" json:"pay_bps"`
	ProductIDs []uint64 `gorm:"-" json:"product_ids"`
}

func (DiscountRule) TableName() string { return "t_discount_rule" }

type DiscountRuleProduct struct {
	Row
	RuleID    uint64 `gorm:"not null;uniqueIndex:uk_rule_product" json:"rule_id"`
	ProductID uint64 `gorm:"not null;uniqueIndex:uk_rule_product" json:"product_id"`
}

func (DiscountRuleProduct) TableName() string { return "t_discount_rule_product" }

const (
	Cash      = "cash"
	Percent   = "percent"
	Claim     = "claim"
	Exchange  = "exchange"
	Available = "available"
	Held      = "held"
	Used      = "used"
	Expired   = "expired"
	GroupBuy  = "group_buy"
	Flash     = "flash"
	Formed    = "formed"
	Review    = "review"
)

// Terms are copied on issue. Stopping or editing a template never reprices a wallet.
type Terms struct {
	Type     string `gorm:"size:16;not null" json:"type"`
	MinCents int64  `gorm:"not null" json:"min_cents"`
	OffCents int64  `gorm:"not null" json:"off_cents"`
	PayBPS   int64  `gorm:"not null" json:"pay_bps"`
}

type Coupon struct {
	Config
	Window
	Terms
	Source  string `gorm:"size:16;not null" json:"source"`
	Total   int64  `gorm:"not null" json:"total"`
	Issued  int64  `gorm:"not null" json:"issued"`
	PerUser int64  `gorm:"not null" json:"per_user"`
}

func (Coupon) TableName() string { return "t_coupon" }

type UserCoupon struct {
	Row
	Terms
	IssueNo    string     `gorm:"size:64;not null;uniqueIndex" json:"issue_no"`
	UserID     uint64     `gorm:"not null;index:idx_wallet" json:"user_id"`
	CouponID   uint64     `gorm:"not null;index:idx_wallet" json:"coupon_id"`
	Name       string     `gorm:"size:100;not null" json:"name"`
	Version    uint64     `gorm:"not null" json:"version"`
	Source     string     `gorm:"size:16;not null" json:"source"`
	OrderID    uint64     `gorm:"not null" json:"order_id,omitempty"`
	Status     string     `gorm:"size:16;not null;index:idx_coupon_expiry" json:"status"`
	ExpiresAt  time.Time  `gorm:"not null;index:idx_coupon_expiry" json:"expires_at"`
	RemindedAt *time.Time `json:"-"`
}

func (UserCoupon) TableName() string { return "t_user_coupon" }

// PointsRecord entries are deltas. A zero-value reservation anchors an order's
// entitlement lifecycle (including the activity quota) before payment. Only
// its state and outstanding quantity, and earned lots' remaining points mutate.
type PointsRecord struct {
	Row
	UserID        uint64     `gorm:"not null;uniqueIndex:uk_asset_event;index:idx_activity_user,priority:2" json:"user_id"`
	EventNo       string     `gorm:"size:128;not null;uniqueIndex:uk_asset_event" json:"event_no"`
	AssetType     string     `gorm:"size:16;not null;uniqueIndex:uk_asset_event" json:"asset_type"`
	Kind          string     `gorm:"size:16;not null" json:"kind"`
	OrderID       uint64     `gorm:"not null;index" json:"order_id,omitempty"`
	Delta         int64      `gorm:"not null" json:"delta"`
	PendingDelta  int64      `gorm:"not null" json:"pending_delta"`
	Remaining     int64      `gorm:"not null" json:"remaining,omitempty"`
	ExpiresAt     *time.Time `gorm:"index" json:"expires_at,omitempty"`
	ReservationID *uint64    `gorm:"uniqueIndex" json:"-"`
	State         string     `gorm:"size:16;not null" json:"-"`
	ActivityID    uint64     `gorm:"not null;index:idx_activity_user,priority:1" json:"-"`
	Quantity      int64      `gorm:"not null" json:"-"`
	NetCents      int64      `gorm:"not null" json:"-"`
	Snapshot      string     `gorm:"type:longtext" json:"-"`
}

func (PointsRecord) TableName() string { return "t_points_record" }

type PointsGoods struct {
	Config
	CouponID uint64 `gorm:"not null" json:"coupon_id"`
	Cost     int64  `gorm:"not null" json:"cost"`
}

func (PointsGoods) TableName() string { return "t_points_goods" }

type PointsExchange struct {
	Row
	ExchangeNo   string `gorm:"size:64;not null;uniqueIndex" json:"exchange_no"`
	UserID       uint64 `gorm:"not null;index" json:"user_id"`
	GoodsID      uint64 `gorm:"not null" json:"goods_id"`
	Cost         int64  `gorm:"not null" json:"cost"`
	RecordID     uint64 `gorm:"not null;uniqueIndex" json:"record_id"`
	UserCouponID uint64 `gorm:"not null;uniqueIndex" json:"user_coupon_id"`
}

func (PointsExchange) TableName() string { return "t_points_exchange" }

type Activity struct {
	Config
	Window
	Type       string            `gorm:"size:16;not null" json:"type"`
	GroupID    uint64            `gorm:"not null;index" json:"group_id"`
	MinQty     int64             `gorm:"not null" json:"min_qty"`
	PerUser    int64             `gorm:"not null" json:"per_user"`
	Decision   string            `gorm:"size:16;not null" json:"decision,omitempty"`
	DecidedQty int64             `gorm:"not null" json:"decided_qty,omitempty"`
	Products   []ActivityProduct `gorm:"-" json:"products"`
}

func (Activity) TableName() string { return "t_activity" }

type ActivityProduct struct {
	Row
	ActivityID uint64 `gorm:"not null;uniqueIndex:uk_activity_sku" json:"activity_id"`
	SKUID      uint64 `gorm:"column:sku_id;not null;uniqueIndex:uk_activity_sku" json:"sku_id"`
	PriceCents int64  `gorm:"not null" json:"price_cents"`
	Available  int64  `gorm:"not null" json:"available"`
	Frozen     int64  `gorm:"not null" json:"frozen"`
	Sold       int64  `gorm:"not null" json:"sold"`
}

func (ActivityProduct) TableName() string { return "t_activity_product" }
