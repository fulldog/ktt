package foundation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	EventDemo      = "demo"
	MessagePending = "pending"
	MessageRunning = "running"
	MessageDone    = "done"
	MessageManual  = "manual"

	leaseDuration = time.Minute
	retryDelay    = time.Minute
	maxAttempts   = 5
)

var (
	ErrLeaseLost  = errors.New("foundation: message reclaimed by another worker")
	ErrRetryLimit = errors.New("foundation: message requires manual review")
)

// EnqueueDemo must run in the transaction that writes the business change.
// Re-enqueuing the same event does not reset its status or retry schedule.
func EnqueueDemo(tx *gorm.DB, eventKey string, payload []byte) error {
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return gorm.ErrInvalidTransaction
	}
	if eventKey == "" || len(eventKey) > 128 {
		return gorm.ErrInvalidData
	}
	msg := LocalMessage{
		EventKey: Key(eventKey), EventType: EventDemo, Payload: payload,
		Status: MessagePending, NextRunAt: tx.NowFunc(),
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&msg).Error; err != nil {
		return fmt.Errorf("enqueue demo: %w", err)
	}
	var stored LocalMessage
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("event_key = ?", eventKey).Take(&stored).Error; err != nil {
		return fmt.Errorf("read queued event: %w", err)
	}
	if stored.EventType != EventDemo || !bytes.Equal(stored.Payload, payload) {
		return ErrConflict
	}
	return nil
}

// DemoConsumer makes local database effects replay-safe even if the worker
// crashes after committing them but before acknowledging the message.
func DemoConsumer(db *gorm.DB, apply func(*gorm.DB, string, []byte) error) func(context.Context, string, []byte) error {
	if apply == nil {
		return nil
	}
	return func(ctx context.Context, key string, payload []byte) error {
		req := Request{ActorType: "consumer", Operation: EventDemo, RequestKey: key, Payload: payload}
		_, err := Do(ctx, db, req, func(tx *gorm.DB) (string, error) {
			return key, apply(tx, key, payload)
		})
		return err
	}
}

// RunOnce claims at most one due demo. The bool reports whether a claim was
// won, even when processing fails. External effects must deduplicate by event key.
func RunOnce(ctx context.Context, db *gorm.DB, handle func(context.Context, string, []byte) error) (bool, error) {
	if handle == nil {
		return false, gorm.ErrInvalidData
	}
	db = db.WithContext(ctx)
	now := db.NowFunc()
	// While running, next_run_at is the lease deadline. Each successful claim
	// increments attempts, fencing late acknowledgements from previous workers.
	due := db.Model(&LocalMessage{}).
		Where("event_type = ? AND status IN ? AND next_run_at <= ?",
			EventDemo, []string{MessagePending, MessageRunning}, now)
	var msg LocalMessage
	candidate := due.Session(&gorm.Session{}).Order("next_run_at, id").Limit(1).Find(&msg)
	if candidate.Error != nil || candidate.RowsAffected == 0 {
		return false, candidate.Error
	}
	claim := due.Where("id = ? AND attempts = ?", msg.ID, msg.Attempts).Updates(map[string]any{
		"status": MessageRunning, "attempts": msg.Attempts + 1, "next_run_at": now.Add(leaseDuration),
	})
	if claim.Error != nil || claim.RowsAffected == 0 {
		return false, claim.Error
	}
	msg.Attempts++

	// No database lock is held across handle.
	workCtx, cancel := context.WithTimeout(ctx, leaseDuration)
	defer cancel()
	err := handle(workCtx, string(msg.EventKey), msg.Payload)
	changes := map[string]any{"status": MessageDone, "last_error": ""}
	if err != nil {
		changes["last_error"] = fmt.Sprintf("%.512s", err.Error())
		changes["status"] = MessagePending
		changes["next_run_at"] = db.NowFunc().Add(retryDelay)
		if msg.Attempts >= maxAttempts {
			changes["status"] = MessageManual
			err = errors.Join(err, ErrRetryLimit)
		}
	}
	ack := db.Model(&LocalMessage{}).
		Where("id = ? AND status = ? AND attempts = ?", msg.ID, MessageRunning, msg.Attempts).
		Updates(changes)
	if ack.Error != nil {
		return true, errors.Join(err, fmt.Errorf("acknowledge demo: %w", ack.Error))
	}
	if ack.RowsAffected == 0 {
		return true, errors.Join(err, ErrLeaseLost)
	}
	return true, err
}
