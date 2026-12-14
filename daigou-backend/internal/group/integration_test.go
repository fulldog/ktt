package group

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
)

func TestPublicPointsFilteredAndUnfiltered(t *testing.T) {
	f := setup(t)
	g := f.create(t)
	const url = "/api/v1/pickup-points"
	var page struct {
		List  []pickup.Point
		Total int
	}
	f.call(t, 0, "GET", url, nil, 200, &page)
	if page.Total != 2 {
		t.Fatalf("general directory: %+v", page)
	}
	for _, id := range []string{"", "0", "-1", "bogus", "1&group_id=2"} {
		f.call(t, 0, "GET", url+"?group_id="+id, nil, 400, nil)
	}
	f.call(t, 0, "GET", url+"?group_id=2", nil, 404, nil)
	f.call(t, 0, "GET", url+"?group_id=1", nil, 200, &page)
	if page.Total != 1 || len(page.List) != 1 || page.List[0].ID != 3 {
		t.Fatalf("group directory: %+v", page)
	}
	f.call(t, 0, "GET", url+"?group_id=1&page=2&page_size=1", nil, 200, &page)
	if page.Total != 1 || len(page.List) != 0 {
		t.Fatalf("pagination before group scope: %+v", page)
	}
	f.grant(t, 7)
	f.call(t, 0, "GET", url+"?group_id=1", nil, 200, &page)
	if page.Total != 0 || page.List == nil || len(page.List) != 0 {
		t.Fatalf("revoked group broadened to store: %+v", page)
	}
	f.grant(t, 7, apple)
	f.now = g.CutoffAt.UTC()
	f.call(t, 0, "GET", url+"?group_id=1", nil, 200, &page)
	if page.Total != 0 || len(page.List) != 0 {
		t.Fatalf("expired group points: %+v", page)
	}
}

func (f *fixture) events(t *testing.T) []notify.Event {
	t.Helper()
	var msgs []foundation.LocalMessage
	must(t, f.db.Where("event_type = ?", notify.EventNotify).Order("id").Find(&msgs).Error)
	events := make([]notify.Event, len(msgs))
	for i, msg := range msgs {
		must(t, json.Unmarshal(msg.Payload, &events[i]))
		if msg.RecipientID != 0 || events[i].UserID != 0 {
			t.Fatal("group notification must use deferred audience selection")
		}
	}
	return events
}

func TestNotificationScheduleRescheduleAndClose(t *testing.T) {
	for _, mode := range []string{"manual", "scheduler"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t)
			// No subscriptions, template mappings or message grants are seeded.
			g := f.create(t)
			events := f.events(t)
			if len(events) != 2 || events[0].Type != notify.GroupOpen || events[0].BusinessID != g.ID ||
				events[0].Data["title"] != g.Title || events[0].Page != "/pages/group/detail?id=1" ||
				events[1].Type != notify.Cutoff || !events[1].ExpiresAt.Equal(g.CutoffAt) ||
				!events[1].NotBefore.Equal(g.CutoffAt.Add(-30*time.Minute)) {
				t.Fatalf("initial events: %+v", events)
			}
			r := f.input()
			r.Version = g.Version
			r.CutoffAt = r.CutoffAt.Add(10 * time.Minute)
			f.call(t, 7, "PUT", "/api/v1/groups/1", r, 200, nil)
			r.Version++
			r.Title = "改名不重发"
			f.call(t, 7, "PUT", "/api/v1/groups/1", r, 200, nil)
			if mode == "manual" {
				f.call(t, 7, "POST", "/api/v1/groups/1/close", nil, 200, nil)
			} else {
				f.now = r.CutoffAt
				must(t, CloseDue(context.Background(), f.db))
			}
			events = f.events(t)
			if len(events) != 3 || events[2].Type != notify.Cutoff ||
				!events[2].ExpiresAt.Equal(r.CutoffAt) || !events[2].NotBefore.Equal(r.CutoffAt.Add(-30*time.Minute)) {
				t.Fatalf("reschedule or close duplicated an event: %+v", events)
			}
		})
	}
}

func TestNotificationOutboxFailureRollsBackWrites(t *testing.T) {
	f := setup(t)
	f.grant(t, 7, apple)
	const reject = `CREATE TRIGGER reject_reminder BEFORE INSERT ON t_local_message
		WHEN NEW.template = 'cutoff' BEGIN SELECT RAISE(ABORT, 'outbox unavailable'); END`
	must(t, f.db.Exec(reject).Error)
	f.call(t, 7, "POST", "/api/v1/groups", f.input(), 500, nil)
	var count int64
	must(t, f.db.Model(&Group{}).Count(&count).Error)
	if count != 0 || len(f.events(t)) != 0 {
		t.Fatal("a partial announcement or group survived outbox failure")
	}
	must(t, f.db.Exec("DROP TRIGGER reject_reminder").Error)
	g := f.create(t)
	must(t, f.db.Exec(reject).Error)
	f.call(t, 0, "POST", "/admin/v1/groups/1/close", nil, 500, nil)
	f.now = g.CutoffAt.UTC()
	if err := CloseDue(context.Background(), f.db); err == nil {
		t.Fatal("scheduler ignored outbox failure")
	}
	var stored Group
	must(t, f.db.Take(&stored, g.ID).Error)
	if stored.Status != "open" || stored.Version != g.Version || !stored.CutoffAt.Equal(g.CutoffAt) {
		t.Fatalf("close committed despite failure: %+v", stored)
	}
}

func TestReminderDisabledByRules(t *testing.T) {
	f := setup(t)
	must(t, f.db.Create(&foundation.SystemConfig{
		ConfigKey: "rules", Version: 1, EffectiveAt: f.now,
		Parameters: `{"version":1,"cutoff_reminder_minutes":0,"payment_minutes":15,"pickup_window_minutes":1440,"payment_channel_ref":"server_default"}`,
	}).Error)
	f.create(t)
	f.call(t, 0, "POST", "/admin/v1/groups/1/close", nil, 200, nil)
	if events := f.events(t); len(events) != 1 || events[0].Type != notify.GroupOpen {
		t.Fatalf("disabled cutoff reminder: %+v", events)
	}
}
