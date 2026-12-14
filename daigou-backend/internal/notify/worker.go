package notify

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/pkg/wechat"
)

// Sender returns nil only after channel acceptance. Wrap ErrPushTemporary
// only for a definite non-delivery; unknown outcomes require manual review.
type Sender interface {
	Send(context.Context, wechat.Push) error
}

const (
	maxAttempts = 5
	lease       = time.Minute
)

type delivery struct {
	message foundation.LocalMessage
	record  PushRecord
	push    wechat.Push
}

// Tick runs at most 100 due tasks including fan-out pages. It never owns a
// database transaction while calling WeChat. Other outbox types are untouched.
func Tick(ctx context.Context, db *gorm.DB, sender Sender) error {
	db = db.WithContext(ctx)
	enabled := sender != nil
	if switchable, ok := sender.(interface{ Enabled() bool }); ok {
		enabled = switchable.Enabled()
	}
	var report error
	for range 100 {
		var d delivery
		due := db.Where("event_type = ? AND status IN ? AND next_run_at <= ?", EventNotify,
			[]string{foundation.MessagePending, foundation.MessageRunning}, db.NowFunc()).
			Order("next_run_at, id").Limit(1).Find(&d.message)
		if due.Error != nil {
			return errors.Join(report, due.Error)
		}
		if due.RowsAffected == 0 {
			break
		}
		send := false
		err := db.Transaction(func(tx *gorm.DB) error {
			var err error
			send, err = d.prepare(tx, enabled)
			return err
		})
		if err != nil {
			return errors.Join(report, err)
		}
		if !send {
			switch d.record.Reason {
			case "channel_disabled":
				if !errors.Is(report, wechat.ErrPushDisabled) {
					report = errors.Join(report, wechat.ErrPushDisabled)
				}
			case "unconfirmed":
				report = errors.Join(report, wechat.ErrPushUnknown)
			}
			continue
		}
		sendCtx, cancel := context.WithTimeout(ctx, lease/2)
		result := sender.Send(sendCtx, d.push)
		cancel()
		// Even if the job was cancelled, persist the observed channel outcome.
		ackCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = db.WithContext(ackCtx).Transaction(func(tx *gorm.DB) error {
			return d.acknowledge(tx, result)
		})
		stop()
		if err != nil {
			return errors.Join(report, err)
		}
		if d.record.Status == Failed || d.record.Status == Processing {
			report = errors.Join(report, result)
			if d.record.Reason == "retry_limit" {
				report = errors.Join(report, foundation.ErrRetryLimit)
			}
		}
		if ctx.Err() != nil {
			return errors.Join(report, ctx.Err())
		}
	}
	return report
}

func (d *delivery) prepare(tx *gorm.DB, enabled bool) (bool, error) {
	m := &d.message
	now := tx.NowFunc()
	claim := tx.Model(&foundation.LocalMessage{}).
		Where("id = ? AND event_type = ? AND status = ? AND attempts = ? AND next_run_at <= ?",
			m.ID, EventNotify, m.Status, m.Attempts, now).
		Updates(map[string]any{"status": foundation.MessageRunning, "next_run_at": now.Add(lease)})
	if claim.Error != nil || claim.RowsAffected == 0 {
		return false, claim.Error
	}
	var t task
	bad := json.Unmarshal(m.Payload, &t) != nil || t.validate() != nil || t.key() != m.EventKey || t.UserID != m.RecipientID
	if m.RecipientID == 0 {
		if bad || (t.Type != GroupOpen && t.Type != GroupSuccess && t.Type != Cutoff) {
			return false, tx.Model(m).Updates(map[string]any{"status": foundation.MessageManual, "last_error": "invalid_event"}).Error
		}
		return false, expand(tx, *m, t)
	}
	r := &d.record
	if err := tx.Clauses(lock).Where("message_id = ?", m.ID).Take(r).Error; err != nil {
		return false, err
	}
	if m.Status == foundation.MessageRunning {
		// A worker may have died just after sending a non-idempotent POST.
		// Reclaiming the lease for another POST would risk duplicate delivery.
		return false, d.finish(tx, Failed, "unconfirmed")
	}
	if bad || t.UserID != r.UserID || t.TemplateID != r.TemplateID || t.TemplateCode != r.TemplateCode {
		return false, d.finish(tx, Failed, "invalid_event")
	}
	if m.Attempts >= maxAttempts {
		return false, d.finish(tx, Failed, "retry_limit")
	}
	reason, err := check(tx, t, &d.push)
	if err != nil {
		return false, err
	}
	if reason != "" {
		return false, d.finish(tx, Skipped, reason)
	}
	grantID, err := availableGrant(tx, *r)
	if err != nil {
		return false, err
	}
	if grantID == 0 {
		return false, d.finish(tx, Skipped, "unauthorized")
	}
	if !enabled {
		return false, d.finish(tx, Processing, "channel_disabled")
	}
	if r.GrantID == 0 {
		reserve := tx.Model(&MessageGrant{}).Where("id = ? AND reserved_by = 0 AND available = ?", grantID, true).
			Update("reserved_by", r.ID)
		if reserve.Error != nil {
			return false, reserve.Error
		}
		if reserve.RowsAffected != 1 {
			return false, foundation.ErrLeaseLost
		}
		r.GrantID = grantID
	}
	m.Attempts++
	deadline := now.Add(lease)
	r.Attempts, r.NextRunAt, r.Reason = m.Attempts, &deadline, "sending"
	if err := tx.Model(m).Update("attempts", m.Attempts).Error; err != nil {
		return false, err
	}
	return true, tx.Save(r).Error
}

func (d *delivery) acknowledge(tx *gorm.DB, result error) error {
	var m foundation.LocalMessage
	if err := tx.Clauses(lock).Take(&m, d.message.ID).Error; err != nil {
		return err
	}
	if m.Status != foundation.MessageRunning || m.Attempts != d.message.Attempts {
		return foundation.ErrLeaseLost
	}
	switch {
	case result == nil:
		return d.finish(tx, Accepted, "")
	case errors.Is(result, wechat.ErrPushDenied):
		return d.finish(tx, Skipped, "channel_denied")
	case errors.Is(result, wechat.ErrPushRejected):
		return d.finish(tx, Failed, "channel_rejected")
	case errors.Is(result, wechat.ErrPushTemporary):
		if m.Attempts >= maxAttempts {
			return d.finish(tx, Failed, "retry_limit")
		}
		return d.finish(tx, Processing, "temporary")
	case errors.Is(result, wechat.ErrPushDisabled):
		return d.finish(tx, Processing, "channel_disabled")
	default:
		return d.finish(tx, Failed, "unconfirmed")
	}
}

// finish updates both projections atomically. Only an accepted, denied or
// unconfirmed POST consumes the reservation. Revoked grants stay revoked.
func (d *delivery) finish(tx *gorm.DB, status, reason string) error {
	r := &d.record
	r.Status, r.Reason, r.NextRunAt = status, reason, nil
	changes := map[string]any{"status": foundation.MessageDone, "last_error": reason}
	switch status {
	case Processing:
		delay := time.Minute
		if reason == "temporary" {
			delay <<= r.Attempts - 1
		}
		next := tx.NowFunc().Add(delay)
		changes["status"], changes["next_run_at"] = foundation.MessagePending, next
		r.NextRunAt = &next
	case Failed:
		changes["status"] = foundation.MessageManual
	}
	if status != Processing && r.GrantID != 0 {
		cols := map[string]any{"reserved_by": 0}
		if status == Accepted || reason == "channel_denied" || reason == "unconfirmed" {
			cols["available"] = false
		}
		if err := tx.Model(&MessageGrant{}).Where("id = ? AND reserved_by = ?", r.GrantID, r.ID).Updates(cols).Error; err != nil {
			return err
		}
	}
	if err := tx.Model(&d.message).Updates(changes).Error; err != nil {
		return err
	}
	return tx.Save(r).Error
}
