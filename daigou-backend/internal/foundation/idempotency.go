package foundation

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrConflict = errors.New("foundation: key already used for different input")

const (
	requestPending = "pending"
	requestDone    = "done"
)

type Request struct {
	ActorType  string
	ActorID    uint64
	Operation  string
	RequestKey string
	Payload    []byte     // Canonical request bytes, hashed but not stored.
	ExpiresAt  *time.Time // Retention metadata; never silently recycle a key.
}

// Do commits fn's database changes and result reference together. Replays return
// the committed reference without running fn. Use only the supplied tx inside fn.
func Do(ctx context.Context, db *gorm.DB, req Request, fn func(tx *gorm.DB) (string, error)) (string, error) {
	if req.ActorType == "" || len(req.ActorType) > 32 || req.Operation == "" || len(req.Operation) > 64 ||
		req.RequestKey == "" || len(req.RequestKey) > 128 || fn == nil {
		return "", gorm.ErrInvalidData
	}

	row := Idempotency{
		ActorType: Key(req.ActorType), ActorID: req.ActorID,
		Operation: Key(req.Operation), RequestKey: Key(req.RequestKey),
		Digest: fmt.Sprintf("%x", sha256.Sum256(req.Payload)),
		Status: requestPending, ExpiresAt: req.ExpiresAt,
	}
	var ref string
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The unique insert serializes contenders. Read the locked current row,
		// not a MySQL repeatable-read snapshot or a driver-specific affected count.
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
			return fmt.Errorf("reserve request: %w", err)
		}
		var stored Idempotency
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("actor_type = ? AND actor_id = ? AND operation = ? AND request_key = ?",
				req.ActorType, req.ActorID, req.Operation, req.RequestKey).
			Take(&stored).Error
		if err != nil {
			return fmt.Errorf("read request: %w", err)
		}
		if stored.Digest != row.Digest {
			return ErrConflict
		}
		switch stored.Status {
		case requestDone:
			ref = stored.ResultRef
			return nil
		case requestPending:
			// Pending is never committed: both the reservation and fn roll back on error.
			ref, err = fn(tx)
			if err != nil {
				return err
			}
			return tx.Model(&stored).Updates(map[string]any{"status": requestDone, "result_ref": ref}).Error
		default:
			return fmt.Errorf("unexpected request status %q", stored.Status)
		}
	})
	if err != nil {
		return "", err
	}
	return ref, nil
}
