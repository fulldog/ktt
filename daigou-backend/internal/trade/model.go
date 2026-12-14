// Package trade owns reservations, payment settlement and the procurement gate.
package trade

import (
	"time"

	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/settings"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

const (
	Pending   = "pending"
	Paid      = "paid"
	Ready     = "ready"
	Completed = "completed"
	Cancelled = "cancelled"

	PaymentPending = "pending"
	PaymentSuccess = "success"
	PaymentClosed  = "closed"

	RefundNone       = "none"
	RefundPartial    = "partial"
	RefundFull       = "full"
	RefundLate       = "late_pending"
	EventLatePayment = "trade.late_payment"
)

var beijing = time.FixedZone("CST", 8*3600)

type Snapshot struct {
	Title            string         `json:"title"`
	GroupVersion     uint64         `json:"group_version"`
	MinQuantity      int64          `json:"min_quantity"`
	CutoffAt         time.Time      `json:"cutoff_at"`
	PickupStart      time.Time      `json:"pickup_start"`
	PickupEnd        time.Time      `json:"pickup_end"`
	PickupNote       string         `json:"pickup_note"`
	Point            pickup.Point   `json:"pickup_point"`
	Rules            settings.Rules `json:"rules"`
	PromotionVersion uint64         `json:"promotion_version"`
}

type Order struct {
	ID               uint64     `gorm:"primaryKey" json:"id"`
	OrderNo          string     `gorm:"size:32;not null;uniqueIndex" json:"order_no"`
	UserID           uint64     `gorm:"not null;index:idx_order_user_status" json:"user_id"`
	GroupID          uint64     `gorm:"not null;index:idx_order_group_point" json:"group_id"`
	PickupPointID    uint64     `gorm:"not null;index:idx_order_group_point" json:"pickup_point_id"`
	Status           string     `gorm:"size:16;not null;index:idx_order_user_status;index:idx_order_status_time" json:"status"`
	RefundStatus     string     `gorm:"size:32;not null" json:"refund_status"`
	OriginalCents    int64      `gorm:"not null" json:"original_cents"`
	DiscountCents    int64      `gorm:"not null" json:"discount_cents"`
	PayableCents     int64      `gorm:"not null" json:"payable_cents"`
	PaidCents        int64      `gorm:"not null" json:"paid_cents"`
	RefundedCents    int64      `gorm:"not null" json:"refunded_cents"`
	RefundingCents   int64      `gorm:"not null" json:"refunding_cents"`
	MarketingEnabled bool       `gorm:"not null" json:"marketing_enabled"`
	ActivityID       uint64     `gorm:"not null" json:"activity_id"`
	UserCouponID     uint64     `gorm:"not null" json:"user_coupon_id"`
	RuleID           uint64     `gorm:"not null" json:"rule_id"`
	QuoteVersion     string     `gorm:"size:160;not null" json:"quote_version"`
	Snapshot         Snapshot   `gorm:"serializer:json;type:text;not null" json:"snapshot"`
	Remark           string     `gorm:"size:512" json:"-"`
	ExpiresAt        time.Time  `gorm:"not null;index" json:"expires_at"`
	PaidAt           *time.Time `gorm:"index" json:"paid_at"`
	CancelledAt      *time.Time `json:"cancelled_at"`
	CompletedAt      *time.Time `json:"completed_at"`
	CreatedAt        time.Time  `gorm:"not null;index:idx_order_status_time" json:"created_at"`
	UpdatedAt        time.Time  `json:"-"`
}

func (Order) TableName() string { return "t_order" }

type Item struct {
	ID             uint64    `gorm:"primaryKey" json:"id"`
	OrderID        uint64    `gorm:"not null;uniqueIndex:uk_trade_order_sku" json:"order_id"`
	SKUID          uint64    `gorm:"column:sku_id;not null;uniqueIndex:uk_trade_order_sku" json:"sku_id"`
	ProductID      uint64    `gorm:"not null" json:"product_id"`
	ProductName    string    `gorm:"size:128;not null" json:"product_name"`
	SpecKey        string    `gorm:"size:176;not null" json:"spec_key"`
	Spec           string    `gorm:"size:600;not null" json:"spec"`
	ListPriceCents int64     `gorm:"not null" json:"list_price_cents"`
	PriceCents     int64     `gorm:"not null" json:"price_cents"`
	DiscountCents  int64     `gorm:"not null" json:"discount_cents"`
	NetCents       int64     `gorm:"not null" json:"net_cents"`
	Quantity       int64     `gorm:"not null" json:"quantity"`
	RefundedQty    int64     `gorm:"not null" json:"refunded_qty"`
	RefundingQty   int64     `gorm:"not null" json:"refunding_qty"`
	AllocatedQty   int64     `gorm:"not null" json:"allocated_qty"`
	DeliveredQty   int64     `gorm:"not null" json:"delivered_qty"`
	CreatedAt      time.Time `json:"-"`
	UpdatedAt      time.Time `json:"-"`
}

func (Item) TableName() string { return "t_order_item" }

type Alloc struct {
	ID            uint64    `gorm:"primaryKey" json:"id"`
	OrderItemID   uint64    `gorm:"not null;uniqueIndex:uk_order_unit" json:"order_item_id"`
	UnitSeq       int64     `gorm:"not null;uniqueIndex:uk_order_unit" json:"unit_seq"`
	Source        string    `gorm:"size:16;not null" json:"source"`
	SourceID      uint64    `gorm:"not null" json:"source_id"`
	DiscountCents int64     `gorm:"not null" json:"discount_cents"`
	NetCents      int64     `gorm:"not null" json:"net_cents"`
	CreatedAt     time.Time `json:"-"`
	UpdatedAt     time.Time `json:"-"`
}

func (Alloc) TableName() string { return "t_order_discount_alloc" }

type Payment struct {
	ID            uint64     `gorm:"primaryKey" json:"id"`
	OrderID       uint64     `gorm:"not null;uniqueIndex" json:"order_id"`
	OutTradeNo    string     `gorm:"size:32;not null;uniqueIndex" json:"out_trade_no"`
	OpenID        string     `gorm:"column:openid;type:varbinary(128);not null" json:"-"`
	AmountCents   int64      `gorm:"not null" json:"amount_cents"`
	Status        string     `gorm:"size:16;not null;index:idx_trade_query" json:"status"`
	TransactionID *string    `gorm:"size:64;uniqueIndex" json:"transaction_id"`
	AppID         string     `gorm:"size:64" json:"-"`
	MchID         string     `gorm:"size:64" json:"-"`
	Currency      string     `gorm:"size:8;not null" json:"currency"`
	SuccessTime   *time.Time `gorm:"index" json:"success_time"`
	Late          bool       `gorm:"not null;index" json:"late"`
	Closing       bool       `gorm:"not null" json:"closing"`
	QueryFailures int64      `gorm:"not null" json:"query_failures"`
	NextQueryAt   time.Time  `gorm:"not null;index:idx_trade_query" json:"-"`
	CreatedAt     time.Time  `gorm:"not null" json:"created_at"`
	UpdatedAt     time.Time  `json:"-"`
}

func (Payment) TableName() string { return "t_payment" }

func (p Payment) channelOrder() wxpay.Order {
	return wxpay.Order{OpenID: p.OpenID, OutTradeNo: p.OutTradeNo, Total: p.AmountCents}
}

// ChannelPayment reconstructs the verified original receipt for wxpay.RefundRequest.
func (p Payment) ChannelPayment() (wxpay.Payment, error) {
	if p.Status != PaymentSuccess || p.TransactionID == nil || p.SuccessTime == nil || p.MchID == "" || p.AppID == "" || p.Currency != "CNY" {
		return wxpay.Payment{}, wxpay.ErrMismatch
	}
	return wxpay.Payment{Order: p.channelOrder(), MchID: p.MchID, AppID: p.AppID, Currency: p.Currency,
		TransactionID: *p.TransactionID, State: "SUCCESS", SuccessTime: *p.SuccessTime}, nil
}

func Models() []any { return []any{&Order{}, &Item{}, &Alloc{}, &Payment{}} }
