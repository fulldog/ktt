package group

import (
	"fmt"
	"strconv"
	"time"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/notify"
)

func detailPath(id uint64) string { return fmt.Sprintf("/pages/group/detail?id=%d", id) }

// Audience and grant eligibility are resolved asynchronously by notify, never
// in the write transaction. No recipient is required to publish or close.
func (g Group) enqueue(tx *gorm.DB, eventType string) error {
	event := notify.Event{
		Type: eventType, BusinessID: g.ID, Page: detailPath(g.ID), ExpiresAt: g.CutoffAt,
		Data: map[string]string{
			"group_id": strconv.FormatUint(g.ID, 10), "title": g.Title,
			"cutoff_at": g.CutoffAt.In(beijing).Format("2006-01-02 15:04:05"),
		},
	}
	if eventType == notify.Cutoff {
		if g.CutoffReminderMinutes == 0 {
			return nil
		}
		event.NotBefore = g.CutoffAt.Add(-time.Duration(g.CutoffReminderMinutes) * time.Minute)
	}
	return notify.Enqueue(tx, event)
}
