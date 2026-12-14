// Package refund owns refund holds, approvals, channel callbacks, late-payment
// refunds, group cancellation freezes, and daily WeChat trade-bill reconciliation.
package refund

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

const (
	StatusPending    = "pending"
	StatusProcessing = "processing"
	StatusSuccess    = "success"
	StatusRejected   = "rejected"
	StatusFailed     = "failed"
	StatusAbnormal   = "abnormal"

	KindNormal = "normal"
	KindLate   = "late"

	ChannelWeChat = "wechat"

	ReconBalanced = "balanced"
	ReconMismatch = "mismatch"
	ReconResolved = "resolved"

	EventPayment = "payment"
	EventRefund  = "refund"

	DiffChannelOnly        = "channel_only"
	DiffLocalOnly          = "local_only"
	DiffAmountMismatch     = "amount_mismatch"
	DiffCrossDayProcessing = "cross_day_processing"

	DiffOpen       = "open"
	DiffInProgress = "in_progress"
	DiffResolved   = "resolved"
)

var (
	beijing   = time.FixedZone("CST", 8*3600)
	writeLock = clause.Locking{Strength: "UPDATE"}
	readLock  = clause.Locking{Strength: "SHARE"}
)

type Refund struct {
	ID              uint64     `gorm:"primaryKey" json:"id"`
	RefundNo        string     `gorm:"size:64;not null;uniqueIndex" json:"refund_no"`
	OrderID         uint64     `gorm:"not null;index:idx_refund_order_status" json:"order_id"`
	PaymentID       uint64     `gorm:"not null;index" json:"payment_id"`
	GroupID         uint64     `gorm:"not null;index" json:"group_id"`
	PickupPointID   uint64     `gorm:"not null;index" json:"pickup_point_id"`
	UserID          uint64     `gorm:"not null;index" json:"user_id"`
	Initiator       string     `gorm:"size:16;not null" json:"initiator"`
	InitiatorID     uint64     `gorm:"not null" json:"initiator_id"`
	Kind            string     `gorm:"size:16;not null" json:"kind"`
	Status          string     `gorm:"size:16;not null;index:idx_refund_order_status;index:idx_refund_query" json:"status"`
	AmountCents     int64      `gorm:"not null" json:"amount_cents"`
	Reason          string     `gorm:"size:256" json:"reason"`
	AdjustmentNo    string     `gorm:"size:64;index" json:"adjustment_no,omitempty"`
	ReviewerID      uint64     `gorm:"not null" json:"reviewer_id"`
	ReviewedAt      *time.Time `json:"reviewed_at"`
	RejectReason    string     `gorm:"size:256" json:"reject_reason,omitempty"`
	ChannelRefundID *string    `gorm:"size:64;uniqueIndex" json:"channel_refund_id"`
	ChannelStatus   string     `gorm:"size:16" json:"channel_status,omitempty"`
	Submitted       bool       `gorm:"not null;default:false" json:"-"`
	QueryFailures   int64      `gorm:"not null;default:0" json:"query_failures"`
	NextQueryAt     time.Time  `gorm:"not null;index:idx_refund_query" json:"-"`
	SuccessTime     *time.Time `gorm:"index" json:"success_time"`
	CreatedAt       time.Time  `gorm:"not null;index" json:"created_at"`
	UpdatedAt       time.Time  `json:"-"`
}

func (Refund) TableName() string { return "t_refund" }

type Item struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	RefundID     uint64    `gorm:"not null;uniqueIndex:uk_refund_order_item" json:"refund_id"`
	OrderID      uint64    `gorm:"not null;index" json:"order_id"`
	OrderItemID  uint64    `gorm:"not null;uniqueIndex:uk_refund_order_item;index" json:"order_item_id"`
	SKUID        uint64    `gorm:"column:sku_id;not null" json:"sku_id"`
	UnitSeqs     []int64   `gorm:"serializer:json;type:text;not null" json:"unit_seqs"`
	Quantity     int64     `gorm:"not null" json:"quantity"`
	AmountCents  int64     `gorm:"not null" json:"amount_cents"`
	AdjustmentNo string    `gorm:"size:64" json:"adjustment_no,omitempty"`
	CreatedAt    time.Time `json:"-"`
	UpdatedAt    time.Time `json:"-"`
}

func (Item) TableName() string { return "t_refund_item" }

type Reconciliation struct {
	ID                 uint64    `gorm:"primaryKey" json:"id"`
	BusinessDate       string    `gorm:"size:10;not null;uniqueIndex:uk_reconciliation_date_channel" json:"business_date"`
	Channel            string    `gorm:"size:32;not null;uniqueIndex:uk_reconciliation_date_channel" json:"channel"`
	BillHashType       string    `gorm:"size:16;not null" json:"bill_hash_type"`
	BillHashValue      string    `gorm:"size:128;not null" json:"bill_hash_value"`
	Version            uint64    `gorm:"not null;default:1" json:"version"`
	Status             string    `gorm:"size:16;not null;index" json:"status"`
	LocalPayCount      int64     `gorm:"not null" json:"local_pay_count"`
	LocalPayCents      int64     `gorm:"not null" json:"local_pay_cents"`
	ChannelPayCount    int64     `gorm:"not null" json:"channel_pay_count"`
	ChannelPayCents    int64     `gorm:"not null" json:"channel_pay_cents"`
	LocalRefundCount   int64     `gorm:"not null" json:"local_refund_count"`
	LocalRefundCents   int64     `gorm:"not null" json:"local_refund_cents"`
	ChannelRefundCount int64     `gorm:"not null" json:"channel_refund_count"`
	ChannelRefundCents int64     `gorm:"not null" json:"channel_refund_cents"`
	LocalNetCents      int64     `gorm:"not null" json:"local_net_cents"`
	ChannelNetCents    int64     `gorm:"not null" json:"channel_net_cents"`
	DiffCount          int64     `gorm:"not null" json:"diff_count"`
	OpenDiffCount      int64     `gorm:"not null" json:"open_diff_count"`
	CreatedAt          time.Time `gorm:"not null;index" json:"created_at"`
	UpdatedAt          time.Time `json:"-"`
}

func (Reconciliation) TableName() string { return "t_reconciliation" }

type ReconciliationDetail struct {
	ID                 uint64     `gorm:"primaryKey" json:"id"`
	ReconciliationID   uint64     `gorm:"not null;uniqueIndex:uk_recon_event_biz;index" json:"reconciliation_id"`
	EventType          string     `gorm:"size:16;not null;uniqueIndex:uk_recon_event_biz" json:"event_type"`
	BizNo              string     `gorm:"size:64;not null;uniqueIndex:uk_recon_event_biz" json:"biz_no"`
	ChannelNo          string     `gorm:"size:64" json:"channel_no"`
	DiffType           string     `gorm:"size:32;not null;index" json:"diff_type"`
	LocalAmountCents   int64      `gorm:"not null" json:"local_amount_cents"`
	ChannelAmountCents int64      `gorm:"not null" json:"channel_amount_cents"`
	LocalStatus        string     `gorm:"size:32" json:"local_status"`
	ChannelStatus      string     `gorm:"size:32" json:"channel_status"`
	OrderID            uint64     `gorm:"not null" json:"order_id"`
	AssigneeID         uint64     `gorm:"not null" json:"assignee_id"`
	DueAt              *time.Time `json:"due_at"`
	Evidence           string     `gorm:"size:1024" json:"evidence"`
	Status             string     `gorm:"size:16;not null;index" json:"status"`
	ReviewerID         uint64     `gorm:"not null" json:"reviewer_id"`
	ReviewNote         string     `gorm:"size:512" json:"review_note"`
	ReviewedAt         *time.Time `json:"reviewed_at"`
	CreatedAt          time.Time  `gorm:"not null" json:"created_at"`
	UpdatedAt          time.Time  `json:"-"`
}

func (ReconciliationDetail) TableName() string { return "t_reconciliation_detail" }

func Models() []any {
	return []any{&Refund{}, &Item{}, &Reconciliation{}, &ReconciliationDetail{}}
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

func available(ch any) bool {
	if ch == nil {
		return false
	}
	if p, ok := ch.(interface{ Enabled() bool }); ok {
		return p.Enabled()
	}
	return true
}

func local(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	at := t.In(beijing)
	return &at
}

func (r *Refund) present() {
	r.CreatedAt = r.CreatedAt.In(beijing)
	r.ReviewedAt = local(r.ReviewedAt)
	r.SuccessTime = local(r.SuccessTime)
}

func (r *Reconciliation) present() {
	r.CreatedAt = r.CreatedAt.In(beijing)
}

func (d *ReconciliationDetail) present() {
	d.CreatedAt = d.CreatedAt.In(beijing)
	d.DueAt = local(d.DueAt)
	d.ReviewedAt = local(d.ReviewedAt)
}

func newRefundNo(now time.Time) (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("RF%s%s", now.UTC().Format("20060102150405"), strings.ToUpper(hex.EncodeToString(raw[:]))), nil
}

type adminIdentity struct {
	ID            uint64
	RoleCode      string
	PointAssigned bool
	PickupPointID uint64
}

func (a adminIdentity) crossPoint() bool {
	return a.RoleCode == "admin" || strings.HasSuffix(a.RoleCode, "finance")
}

func loadAdmin(c *gin.Context, db *gorm.DB) (adminIdentity, error) {
	var a adminIdentity
	id := c.GetUint64("admin_id")
	if id == 0 {
		return a, endpoint.ErrForbidden
	}
	err := db.Table("t_admin a").
		Select("a.id, r.code AS role_code, a.point_assigned, a.pickup_point_id").
		Joins("JOIN t_role r ON a.role_id = r.id").
		Where("a.id = ? AND a.enabled = ?", id, true).
		Take(&a).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return a, endpoint.ErrForbidden
		}
		return a, err
	}
	if !a.crossPoint() && (!a.PointAssigned || a.PickupPointID == 0) {
		return a, endpoint.ErrForbidden
	}
	return a, nil
}

func requireCrossPointFinance(c *gin.Context, db *gorm.DB) (adminIdentity, error) {
	a, err := loadAdmin(c, db)
	if err != nil {
		return a, err
	}
	if !a.crossPoint() {
		return a, endpoint.ErrForbidden
	}
	return a, nil
}

func writeAudit(tx *gorm.DB, actorType string, actorID uint64, objectType string, objectID uint64, action, before, after, reason, trace string) error {
	return tx.Create(&foundation.AuditLog{
		ActorType:     actorType,
		ActorID:       actorID,
		ObjectType:    objectType,
		ObjectID:      objectID,
		Action:        action,
		BeforeSummary: before,
		AfterSummary:  after,
		Reason:        reason,
		TraceID:       trace,
	}).Error
}

func traceID(c *gin.Context) string {
	return c.Writer.Header().Get(response.TraceHeader)
}

func buildWXRequest(p wxpay.Payment, r Refund) wxpay.RefundRequest {
	req := wxpay.RefundRequest{
		Payment:     p,
		OutRefundNo: r.RefundNo,
		Amount:      r.AmountCents,
	}
	if r.ChannelRefundID != nil {
		req.RefundID = *r.ChannelRefundID
	}
	return req
}
