package group

import (
	"context"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type CloseRequest struct {
	Version uint64 `json:"version"`
}

func manualClose(c *gin.Context, db *gorm.DB, admin bool) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	a := caller(c, admin)
	if !validID(a.id) {
		return nil, endpoint.ErrForbidden
	}
	var req CloseRequest
	if c.Request.ContentLength != 0 && !request.Decode(c, &req) {
		return nil, catalog.ErrInvalid
	}
	g, err := cutoff(db, a, id, req.Version)
	return g.present(db.NowFunc()), err
}

// A manual close advances the effective deadline. A late scheduler run never
// extends it. Only the trade module can resolve the pending decision.
func cutoff(db *gorm.DB, a actor, id, version uint64) (Group, error) {
	var g Group
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(writeLock).Take(&g, id).Error; err != nil {
			return err
		}
		if a.kind == "user" {
			if err := CheckLeaderGroup(tx, a.id, id, 0); err != nil {
				return err
			}
		}
		now := tx.NowFunc().UTC()
		if g.Status == "closed" || (a.kind == "system" && (g.Status != "open" || now.Before(g.CutoffAt))) {
			return nil
		}
		if g.Status != "open" || (version != 0 && version != g.Version) {
			return catalog.ErrConflict
		}
		before := snapshot{Group: g}
		if now.Before(g.CutoffAt) {
			g.CutoffAt = now.Truncate(time.Millisecond)
		}
		now = now.Truncate(time.Millisecond)
		g.Status, g.Decision, g.ClosedAt = "closed", "pending", &now
		g.Version++
		result := tx.Model(&Group{}).Where("id = ? AND status = ? AND version = ?", id, "open", before.Version).
			Updates(map[string]any{"status": g.Status, "decision": g.Decision, "version": g.Version,
				"closed_at": now, "cutoff_at": g.CutoffAt})
		if err := changed(result); err != nil {
			return err
		}
		// Replay the original reminder key, not a second event for a manually
		// advanced deadline. The worker suppresses closed or expired reminders.
		if err := before.enqueue(tx, notify.Cutoff); err != nil {
			return err
		}
		return a.audit(tx, "group.close", before, snapshot{Group: g})
	})
	return g, err
}

// CloseDue closes due groups in separate transactions. Each candidate's status
// and deadline are rechecked under lock, including after a concurrent edit.
func CloseDue(ctx context.Context, db *gorm.DB) error {
	db = db.WithContext(ctx)
	until := db.NowFunc().UTC()
	var last uint64
	for {
		var ids []uint64
		if err := db.Model(&Group{}).Where("status = ? AND cutoff_at <= ? AND id > ?", "open", until, last).
			Order("id").Limit(100).Pluck("id", &ids).Error; err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := cutoff(db, actor{kind: "system", trace: "group.close_due"}, id, 0); err != nil {
				return err
			}
			last = id
		}
		if len(ids) < 100 {
			return nil
		}
	}
}
