// Package fulfillment owns procurement snapshots, shortage adjustments,
// batch arrivals, inventory exceptions, pickup codes and handover verification.
package fulfillment

import (
	"math"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

const (
	PlanPending   = "pending"
	PlanConfirmed = "confirmed"

	AdjShortageReport = "shortage_report"
	AdjShortage       = "shortage"
	AdjCorrection     = "correction"

	AdjStatusReported  = "reported"
	AdjStatusConfirmed = "confirmed"
	AdjStatusSettled   = "settled"
	AdjStatusCancelled = "cancelled"

	ExcOverage = "overage"
	ExcDamaged = "damaged"
	ExcWrong   = "wrong"

	ExcOpen     = "open"
	ExcResolved = "resolved"

	CodeActive = "active"
	CodePaused = "paused"
	CodeUsed   = "used"
	CodeVoid   = "void"

	MethodScan   = "scan"
	MethodDirect = "direct"

	VerifySuccess = "success"
	VerifyFailed  = "failed"
)

var (
	beijing   = time.FixedZone("CST", 8*3600)
	writeLock = clause.Locking{Strength: "UPDATE"}
	readLock  = clause.Locking{Strength: "SHARE"}
)

func validID(id uint64) bool { return id > 0 && id <= math.MaxInt64 }

func transaction(tx *gorm.DB) error {
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return gorm.ErrInvalidTransaction
	}
	return nil
}

func one(r *gorm.DB) error {
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 1 {
		return catalog.ErrConflict
	}
	return nil
}

func localTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	at := t.In(beijing)
	return &at
}

type PurchasePlan struct {
	ID            uint64     `gorm:"primaryKey" json:"id"`
	GroupID       uint64     `gorm:"not null;uniqueIndex:uk_plan_group_point_ver;index" json:"group_id"`
	PickupPointID uint64     `gorm:"not null;uniqueIndex:uk_plan_group_point_ver;index" json:"pickup_point_id"`
	Version       uint64     `gorm:"not null;uniqueIndex:uk_plan_group_point_ver" json:"version"`
	CutoffAt      time.Time  `gorm:"not null" json:"cutoff_at"`
	Status        string     `gorm:"size:16;not null" json:"status"`
	ConfirmedBy   uint64     `gorm:"not null;default:0" json:"confirmed_by"`
	ConfirmedAt   *time.Time `json:"confirmed_at"`
	CreatedAt     time.Time  `gorm:"not null" json:"created_at"`
	UpdatedAt     time.Time  `json:"-"`
}

func (PurchasePlan) TableName() string { return "t_purchase_plan" }

func (p PurchasePlan) present() PurchasePlan {
	p.CutoffAt = p.CutoffAt.In(beijing)
	p.ConfirmedAt = localTime(p.ConfirmedAt)
	p.CreatedAt = p.CreatedAt.In(beijing)
	return p
}

type PurchasePlanItem struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	PlanID      uint64    `gorm:"not null;uniqueIndex:uk_plan_order_item;index:idx_plan_sku" json:"plan_id"`
	OrderID     uint64    `gorm:"not null;index" json:"order_id"`
	OrderItemID uint64    `gorm:"not null;uniqueIndex:uk_plan_order_item;index" json:"order_item_id"`
	SKUID       uint64    `gorm:"column:sku_id;not null;index:idx_plan_sku" json:"sku_id"`
	ProductID   uint64    `gorm:"not null" json:"product_id"`
	ProductName string    `gorm:"size:128;not null" json:"product_name"`
	Spec        string    `gorm:"size:600;not null" json:"spec"`
	OriginalQty int64     `gorm:"not null" json:"original_qty"`
	CreatedAt   time.Time `json:"-"`
	UpdatedAt   time.Time `json:"-"`
}

func (PurchasePlanItem) TableName() string { return "t_purchase_plan_item" }

type PurchaseAdjustment struct {
	ID           uint64         `gorm:"primaryKey" json:"id"`
	EventNo      foundation.Key `gorm:"size:128;not null;uniqueIndex:uk_adj_event" json:"event_no"`
	PlanID       uint64         `gorm:"not null;index" json:"plan_id"`
	PlanItemID   uint64         `gorm:"not null;default:0;index" json:"plan_item_id"`
	OrderItemID  uint64         `gorm:"not null;default:0;index" json:"order_item_id"`
	SKUID        uint64         `gorm:"column:sku_id;not null;index" json:"sku_id"`
	ReportID     uint64         `gorm:"not null;default:0;index" json:"report_id"`
	UnitSeq      int64          `gorm:"not null;default:0" json:"unit_seq"`
	Kind         string         `gorm:"size:24;not null" json:"kind"`
	DeltaQty     int64          `gorm:"not null" json:"delta_qty"`
	Status       string         `gorm:"size:24;not null" json:"status"`
	RefundItemID *uint64        `gorm:"index" json:"refund_item_id"`
	RefundNo     string         `gorm:"size:64;not null;default:''" json:"refund_no"`
	ActorType    string         `gorm:"size:16;not null" json:"actor_type"`
	ActorID      uint64         `gorm:"not null" json:"actor_id"`
	Reason       string         `gorm:"size:512;not null" json:"reason"`
	CreatedAt    time.Time      `gorm:"not null" json:"created_at"`
	UpdatedAt    time.Time      `json:"-"`
}

func (PurchaseAdjustment) TableName() string { return "t_purchase_adjustment" }

func (a PurchaseAdjustment) present() PurchaseAdjustment {
	a.CreatedAt = a.CreatedAt.In(beijing)
	return a
}

type Arrival struct {
	ID            uint64         `gorm:"primaryKey" json:"id"`
	GroupID       uint64         `gorm:"not null;index" json:"group_id"`
	PickupPointID uint64         `gorm:"not null;uniqueIndex:uk_arrival_point_batch;index" json:"pickup_point_id"`
	BatchNo       foundation.Key `gorm:"size:64;not null;uniqueIndex:uk_arrival_point_batch" json:"batch_no"`
	OperatorID    uint64         `gorm:"not null" json:"operator_id"`
	Remark        string         `gorm:"size:512;not null" json:"remark"`
	ReceivedAt    time.Time      `gorm:"not null;index" json:"received_at"`
	CreatedAt     time.Time      `gorm:"not null" json:"created_at"`
	UpdatedAt     time.Time      `json:"-"`
}

func (Arrival) TableName() string { return "t_arrival" }

func (a Arrival) present() Arrival {
	a.ReceivedAt = a.ReceivedAt.In(beijing)
	a.CreatedAt = a.CreatedAt.In(beijing)
	return a
}

type ArrivalItem struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	ArrivalID    uint64    `gorm:"not null;uniqueIndex:uk_arrival_sku" json:"arrival_id"`
	SKUID        uint64    `gorm:"column:sku_id;not null;uniqueIndex:uk_arrival_sku;index" json:"sku_id"`
	ReceivedQty  int64     `gorm:"not null" json:"received_qty"`
	DamagedQty   int64     `gorm:"not null" json:"damaged_qty"`
	WrongQty     int64     `gorm:"not null" json:"wrong_qty"`
	QualifiedQty int64     `gorm:"not null" json:"qualified_qty"`
	AllocatedQty int64     `gorm:"not null;default:0" json:"allocated_qty"`
	DisposedQty  int64     `gorm:"not null;default:0" json:"disposed_qty"`
	CreatedAt    time.Time `json:"-"`
	UpdatedAt    time.Time `json:"-"`
}

func (ArrivalItem) TableName() string { return "t_arrival_item" }

type ArrivalAlloc struct {
	ID            uint64         `gorm:"primaryKey" json:"id"`
	EventNo       foundation.Key `gorm:"size:128;not null;uniqueIndex:uk_alloc_event" json:"event_no"`
	ArrivalID     uint64         `gorm:"not null;index" json:"arrival_id"`
	ArrivalItemID uint64         `gorm:"not null;index" json:"arrival_item_id"`
	OrderID       uint64         `gorm:"not null;index" json:"order_id"`
	OrderItemID   uint64         `gorm:"not null;index:idx_alloc_order_item" json:"order_item_id"`
	SKUID         uint64         `gorm:"column:sku_id;not null;index" json:"sku_id"`
	DeltaQty      int64          `gorm:"not null" json:"delta_qty"`
	RefAllocID    *uint64        `gorm:"index" json:"ref_alloc_id"`
	Reason        string         `gorm:"size:256;not null" json:"reason"`
	CreatedAt     time.Time      `gorm:"not null" json:"created_at"`
	UpdatedAt     time.Time      `json:"-"`
}

func (ArrivalAlloc) TableName() string { return "t_arrival_alloc" }

func (a ArrivalAlloc) present() ArrivalAlloc {
	a.CreatedAt = a.CreatedAt.In(beijing)
	return a
}

type InventoryException struct {
	ID            uint64     `gorm:"primaryKey" json:"id"`
	ArrivalID     uint64     `gorm:"not null;index" json:"arrival_id"`
	ArrivalItemID uint64     `gorm:"not null;index" json:"arrival_item_id"`
	GroupID       uint64     `gorm:"not null;index" json:"group_id"`
	PickupPointID uint64     `gorm:"not null;index" json:"pickup_point_id"`
	SKUID         uint64     `gorm:"column:sku_id;not null;index" json:"sku_id"`
	Type          string     `gorm:"size:24;not null" json:"type"`
	Quantity      int64      `gorm:"not null" json:"quantity"`
	Status        string     `gorm:"size:16;not null;index:idx_inv_exc_status_time" json:"status"`
	Action        string     `gorm:"size:32;not null;default:''" json:"action"`
	Evidence      string     `gorm:"size:512;not null;default:''" json:"evidence"`
	Remark        string     `gorm:"size:512;not null;default:''" json:"remark"`
	ResolvedBy    uint64     `gorm:"not null;default:0" json:"resolved_by"`
	ResolvedAt    *time.Time `json:"resolved_at"`
	CreatedAt     time.Time  `gorm:"not null;index:idx_inv_exc_status_time" json:"created_at"`
	UpdatedAt     time.Time  `json:"-"`
}

func (InventoryException) TableName() string { return "t_inventory_exception" }

func (e InventoryException) present() InventoryException {
	e.ResolvedAt = localTime(e.ResolvedAt)
	e.CreatedAt = e.CreatedAt.In(beijing)
	return e
}

type PickupCode struct {
	ID            uint64         `gorm:"primaryKey" json:"id"`
	OrderID       uint64         `gorm:"not null;uniqueIndex:uk_pickup_order" json:"order_id"`
	GroupID       uint64         `gorm:"not null;index" json:"group_id"`
	PickupPointID uint64         `gorm:"not null;index" json:"pickup_point_id"`
	UserID        uint64         `gorm:"not null;index" json:"user_id"`
	Code          string         `gorm:"size:32;not null" json:"code"`
	CodeDigest    foundation.Key `gorm:"size:64;not null;uniqueIndex:uk_pickup_code_digest" json:"-"`
	Status        string         `gorm:"size:16;not null" json:"status"`
	ExpiresAt     time.Time      `gorm:"not null" json:"expires_at"`
	CreatedAt     time.Time      `gorm:"not null" json:"created_at"`
	UpdatedAt     time.Time      `json:"-"`
}

func (PickupCode) TableName() string { return "t_pickup_code" }

func (p PickupCode) present() PickupCode {
	p.ExpiresAt = p.ExpiresAt.In(beijing)
	p.CreatedAt = p.CreatedAt.In(beijing)
	return p
}

type Verification struct {
	ID             uint64    `gorm:"primaryKey" json:"id"`
	OrderID        uint64    `gorm:"not null;index" json:"order_id"`
	OrderNo        string    `gorm:"size:32;not null;index" json:"order_no"`
	GroupID        uint64    `gorm:"not null;index" json:"group_id"`
	UserID         uint64    `gorm:"not null;index" json:"user_id"`
	PickupPointID  uint64    `gorm:"not null;index" json:"pickup_point_id"`
	Method         string    `gorm:"size:16;not null" json:"method"`
	OperatorID     uint64    `gorm:"not null;index" json:"operator_id"`
	Evidence       string    `gorm:"size:512;not null;default:''" json:"evidence"`
	Reason         string    `gorm:"size:512;not null;default:''" json:"reason"`
	Result         string    `gorm:"size:16;not null;index" json:"result"`
	FailReason     string    `gorm:"size:256;not null;default:''" json:"fail_reason"`
	SuccessOrderID *uint64   `gorm:"uniqueIndex:uk_verify_success_order" json:"-"`
	DeliveredQty   int64     `gorm:"not null;default:0" json:"delivered_qty"`
	ExceptionNote  string    `gorm:"type:text;not null" json:"exception_note"`
	VerifiedAt     time.Time `gorm:"not null;index" json:"verified_at"`
	CreatedAt      time.Time `gorm:"not null" json:"created_at"`
	UpdatedAt      time.Time `json:"-"`
}

func (Verification) TableName() string { return "t_verification" }

func (v Verification) present() Verification {
	v.VerifiedAt = v.VerifiedAt.In(beijing)
	v.CreatedAt = v.CreatedAt.In(beijing)
	return v
}

func Models() []any {
	return []any{
		&PurchasePlan{},
		&PurchasePlanItem{},
		&PurchaseAdjustment{},
		&Arrival{},
		&ArrivalItem{},
		&ArrivalAlloc{},
		&InventoryException{},
		&PickupCode{},
		&Verification{},
	}
}
