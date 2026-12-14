package notify

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

const (
	EventNotify  = "notify"
	GroupOpen    = "group_open"
	Payment      = "payment"
	GroupSuccess = "group_success"
	Cutoff       = "cutoff"
	Arrival      = "arrival"
	CouponExpiry = "coupon_expiry"
	Activity     = "activity"
)

// Event belongs to one business object: a group, order or user-coupon ID.
// Group events with UserID zero resolve their audience when the event is due.
// Cutoff.ExpiresAt must equal the original group cutoff; changing it creates
// a new reminder and invalidates the old one.
type Event struct {
	Type         string            `json:"event_type"`
	BusinessID   uint64            `json:"business_id"`
	UserID       uint64            `json:"user_id,omitempty"`
	TemplateCode string            `json:"template_code"`
	Page         string            `json:"page,omitempty"`
	Data         map[string]string `json:"data"`
	NotBefore    time.Time         `json:"not_before"`
	ExpiresAt    time.Time         `json:"expires_at"`
}

type task struct {
	Event
	BatchNo         string `json:"batch_no"`
	TemplateID      string `json:"template_id"`
	Cursor          uint64 `json:"cursor,omitempty"`
	SubscribersOnly bool   `json:"subscribers_only,omitempty"`
}

func validType(s string) bool {
	switch s {
	case GroupOpen, Payment, GroupSuccess, Cutoff, Arrival, CouponExpiry, Activity:
		return true
	}
	return false
}

var (
	fieldPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	pagePattern  = regexp.MustCompile(`^/?[A-Za-z0-9_-]+(/[A-Za-z0-9_-]+)*(\?[A-Za-z0-9_=%&.-]+)?$`)
)

func validID(id uint64) bool { return id > 0 && id <= math.MaxInt64 }

func (e Event) validate() error {
	if !validType(e.Type) || !validID(e.BusinessID) || e.UserID > math.MaxInt64 ||
		!codePattern.MatchString(e.TemplateCode) || e.ExpiresAt.IsZero() || !e.NotBefore.Before(e.ExpiresAt) ||
		len(e.Page) > 512 || e.Page != "" && !pagePattern.MatchString(e.Page) || len(e.Data) == 0 || len(e.Data) > 20 {
		return catalog.ErrInvalid
	}
	for k, v := range e.Data {
		if !fieldPattern.MatchString(k) || strings.TrimSpace(v) == "" || len(v) > 512 {
			return catalog.ErrInvalid
		}
	}
	return nil
}

func (t task) key() foundation.Key {
	// Opening announcements share an identity across first publication and
	// manual batches. Cutoff changes intentionally have a new identity.
	suffix := ""
	if t.Type == Cutoff {
		suffix = t.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	return foundation.Key(fmt.Sprintf("notify:%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d:%s:%s",
		t.Type, t.BusinessID, t.UserID, t.TemplateCode, suffix)))))
}

func snapshot(tx *gorm.DB, e Event, batch string) (task, error) {
	var tmpl MessageTemplate
	err := tx.Where("code = ? AND event_type = ? AND enabled = ?", e.TemplateCode, e.Type, true).
		Limit(1).Find(&tmpl).Error
	return task{Event: e, BatchNo: batch, TemplateID: tmpl.TemplateID, SubscribersOnly: e.Type == GroupOpen}, err
}

// Enqueue must run inside the transaction that changes the business object.
// Pass the error to the caller so a failed outbox insert rolls back both.
// Replaying an event preserves its original content, audience and retry state.
func Enqueue(tx *gorm.DB, e Event) error {
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return gorm.ErrInvalidTransaction
	}
	if e.Type == Activity || e.UserID == 0 && e.Type != GroupOpen && e.Type != GroupSuccess && e.Type != Cutoff {
		return catalog.ErrInvalid
	}
	if e.TemplateCode == "" {
		e.TemplateCode = e.Type
	}
	if err := e.validate(); err != nil {
		return err
	}
	t, err := snapshot(tx, e, fmt.Sprintf("%s:%d", e.Type, e.BusinessID))
	if err != nil {
		return err
	}
	return enqueue(tx, t, false)
}

func enqueue(tx *gorm.DB, t task, manual bool) error {
	body, err := json.Marshal(t)
	if err != nil {
		return err
	}
	next := tx.NowFunc()
	if t.NotBefore.After(next) {
		next = t.NotBefore.UTC()
	}
	msg := foundation.LocalMessage{
		EventType: EventNotify, EventKey: t.key(), RecipientID: t.UserID, Template: t.TemplateCode,
		BusinessRef: fmt.Sprintf("%s:%d", t.Type, t.BusinessID), Payload: body,
		Status: foundation.MessagePending, NextRunAt: next,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&msg).Error; err != nil {
		return err
	}
	var stored foundation.LocalMessage
	if err := tx.Clauses(lock).Where("event_key = ?", msg.EventKey).Take(&stored).Error; err != nil {
		return err
	}
	if stored.EventType != EventNotify || stored.RecipientID != t.UserID || stored.Template != t.TemplateCode ||
		stored.BusinessRef != msg.BusinessRef {
		return catalog.ErrConflict
	}
	if t.UserID == 0 {
		return nil
	}
	record := PushRecord{BatchNo: foundation.Key(t.BatchNo), EventType: t.Type, BusinessID: t.BusinessID,
		UserID: t.UserID, TemplateCode: t.TemplateCode, TemplateID: t.TemplateID, Status: Processing,
		MessageID: &stored.ID, NextRunAt: &next}
	var previous PushRecord
	if err := tx.Clauses(lock).Where("message_id = ?", stored.ID).Limit(1).Find(&previous).Error; err != nil {
		return err
	}
	if previous.ID != 0 {
		if !manual || previous.BatchNo == record.BatchNo {
			return nil
		}
		record.MessageID, record.NextRunAt = nil, nil
		record.Status, record.Reason = Skipped, "duplicate"
	}
	return tx.Create(&record).Error
}

// Expand group events in bounded transactions. The cursor and all children
// from a page commit together; a crash cannot lose half a page.
func expand(tx *gorm.DB, msg foundation.LocalMessage, t task) error {
	const chunk = 100
	now := tx.NowFunc()
	var ids []uint64
	if now.Before(t.ExpiresAt) {
		var q *gorm.DB
		if t.Type == GroupOpen {
			q = tx.Model(&ShopSubscription{}).Where("subscribed = ? AND updated_at <= ?", true, msg.CreatedAt)
		} else {
			q = participants(tx, t.BusinessID)
		}
		if err := q.Distinct("user_id").Where("user_id > ?", t.Cursor).Order("user_id").Limit(chunk).
			Pluck("user_id", &ids).Error; err != nil {
			return err
		}
	}
	for _, uid := range ids {
		child := t
		child.UserID, child.Cursor = uid, 0
		if err := enqueue(tx, child, false); err != nil {
			return err
		}
	}
	// Advance the claim generation even if the next page is due immediately.
	// Otherwise a worker holding an older cursor could overwrite a newer page.
	changes := map[string]any{"status": foundation.MessageDone, "attempts": msg.Attempts + 1}
	if len(ids) == chunk {
		t.Cursor = ids[len(ids)-1]
		body, err := json.Marshal(t)
		if err != nil {
			return err
		}
		changes["status"], changes["payload"], changes["next_run_at"] = foundation.MessagePending, body, now
	}
	return tx.Model(&msg).Updates(changes).Error
}
