package marketing

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

func conflict(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, catalog.ErrConflict) {
		t.Fatalf("expected state conflict, got %v", err)
	}
}

func TestMarketingSwitchAndHistoricalSettlement(t *testing.T) {
	f := newFixture(t) // No rule snapshot: marketing starts disabled.
	id := f.template(Claim, 100, 5, 3)
	exchangeID := f.template(Exchange, 50, 4, 2)
	f.must(f.db.Model(&member.User{}).Where("id = 1").Update("points", 100).Error)
	f.must(f.db.Create(&PointsGoods{Config: Config{Enabled: true}, CouponID: exchangeID, Cost: 30}).Error)
	try := func(code string, id uint64, key string) error {
		_, err := f.call(code, 1, id, key, "{}")
		return err
	}
	conflict(t, try("C44", id, "claim"))
	conflict(t, try("C49", 1, "exchange"))
	f.balance(Balance{Points: 100})
	base := Input{UserID: 1, Lines: []Line{{1, 1, 500, 2}}}
	if p := f.reserve(1, base); p.PayableCents != 1000 {
		t.Fatal(p)
	}
	base.Enabled, base.PointsPerYuan, base.GrowthPerYuan = true, 1, 2
	_, err := Quote(f.db, base)
	conflict(t, err)
	f.setMarketing(true)
	f.must(try("C44", id, "claim"))
	f.must(try("C49", 1, "exchange"))
	f.balance(Balance{Points: 70})
	in := base
	in.UserCouponID = 1
	f.reserve(2, in)
	f.reserve(3, base)
	f.reserve(4, base)
	before, err := Quote(f.db, base)
	f.must(err)
	f.setMarketing(false)
	for _, code := range []string{"C42", "C43", "C48"} {
		if f.ok(code, 0, "").(catalog.Page).Total != 0 {
			t.Fatalf("%s exposes a disabled offer", code)
		}
	}
	for _, code := range []string{"C45", "C47", "A94", "A106"} {
		if f.ok(code, 0, "").(catalog.Page).Total == 0 {
			t.Fatalf("%s lost history", code)
		}
	}
	f.must(try("C44", id, "claim"))
	f.must(try("C49", 1, "exchange"))
	conflict(t, try("C44", id, "new"))
	conflict(t, try("C49", 1, "new"))
	f.balance(Balance{Points: 70})
	commitOld := func() error {
		return f.db.Transaction(func(tx *gorm.DB) error {
			_, err := Reserve(tx, 5, base, before.Version)
			return err
		})
	}
	conflict(t, commitOld())
	f.must(f.apply(2, Pay))
	f.must(f.apply(3, Pay))
	f.must(f.apply(4, Release))
	f.balance(Balance{Points: 70, PendingPoints: 19, PendingGrowth: 38})
	_, err = f.refund(2, "after-close", UnitKey{1, 1}, UnitKey{1, 2})
	f.must(err)
	f.status(1, Available)
	f.must(f.apply(3, Handover))
	f.balance(Balance{Points: 80, Growth: 20})
	f.setMarketing(true)
	conflict(t, commitOld()) // A new rules version invalidates pre-shutdown quotes.
	f.must(try("C44", id, "new"))
	f.must(try("C49", 1, "new"))
	f.balance(Balance{Points: 50, Growth: 20})
}

func TestReminderWindowRollbackAndDeliveryRecheck(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.must(f.db.Create(&notify.MessageTemplate{Code: notify.CouponExpiry, TemplateID: "coupon-template", EventType: notify.CouponExpiry, Enabled: true}).Error)
	c := f.coupon(100)
	in := Input{UserID: 1, UserCouponID: c.ID, Enabled: true, Lines: []Line{{1, 1, 500, 1}}}
	f.reserve(1, in)
	checkCount := func(want int64) {
		t.Helper()
		for _, model := range []any{&foundation.LocalMessage{}, &notify.PushRecord{}} {
			var n int64
			f.must(f.db.Model(model).Count(&n).Error)
			if n != want {
				t.Fatalf("%T: got %d, want %d", model, n, want)
			}
		}
	}
	f.must(Tick(ctx, f.db)) // Held at the inclusive boundary.
	checkCount(0)
	f.must(f.apply(1, Release))
	f.now = c.ExpiresAt.Add(-24*time.Hour - time.Second)
	f.must(Tick(ctx, f.db))
	checkCount(0)
	f.now = f.now.Add(time.Second)
	f.must(f.db.Exec(`CREATE TRIGGER reject_push BEFORE INSERT ON t_push_record BEGIN SELECT RAISE(ABORT,'push rejected'); END`).Error)
	if err := Tick(ctx, f.db); err == nil {
		t.Fatal("failed enqueue committed")
	}
	checkCount(0)
	var item UserCoupon
	f.must(f.db.Take(&item, c.ID).Error)
	if item.RemindedAt != nil {
		t.Fatal("failed enqueue consumed reminder")
	}
	f.must(f.db.Exec("DROP TRIGGER reject_push").Error)
	f.now = f.now.Add(37 * time.Minute)
	if n := race(t, 4, func(int) error { return Tick(ctx, f.db) }); n != 4 {
		t.Fatal(n)
	}
	checkCount(1)
	var msg foundation.LocalMessage
	f.must(f.db.Take(&msg).Error)
	var event notify.Event
	f.must(json.Unmarshal(msg.Payload, &event))
	if event.Type != notify.CouponExpiry || event.UserID != 1 || event.BusinessID != c.ID ||
		!event.ExpiresAt.Equal(c.ExpiresAt) || !event.NotBefore.Equal(c.ExpiresAt.Add(-24*time.Hour)) ||
		event.Data["name"] != c.Name || event.Data["expires_at"] != c.ExpiresAt.In(beijing).Format(time.DateTime) {
		t.Fatal(event)
	}
	// A non-atomic retry of the scan marker must not duplicate the outbox key.
	f.must(f.db.Model(&item).Update("reminded_at", nil).Error)
	f.must(Tick(ctx, f.db))
	checkCount(1)
	f.reserve(2, in)
	f.must(f.apply(2, Pay))
	f.must(notify.Tick(ctx, f.db, nil))
	var push notify.PushRecord
	f.must(f.db.Take(&push).Error)
	if push.Status != notify.Skipped || push.Reason != "ineligible" {
		t.Fatal(push)
	}
	expired := f.coupon(50)
	f.now = expired.ExpiresAt
	f.must(Tick(ctx, f.db))
	f.status(expired.ID, Expired)
	checkCount(1)
}

func TestLiveGroupCapacityAndVisibility(t *testing.T) {
	f := setup(t)
	in, body := f.activity(Flash, 0, 10, 10)
	item := f.db.Model(&group.Item{}).Where("group_id = 1 AND sku_id = 1")
	f.must(item.Updates(map[string]any{"limit_qty": 10, "reserved_qty": 3, "sold_qty": 5}).Error)
	available := func(want int64) {
		t.Helper()
		a := f.ok("C51", in.ActivityID, "").(Activity)
		if len(a.Products) == 0 || a.Products[0].SKUID != 1 || a.Products[0].Available != want {
			t.Fatal(a.Products)
		}
	}
	available(2)
	in.Lines[0].Qty = 3
	_, err := Quote(f.db, in)
	conflict(t, err)
	in.Lines[0].Qty = 2
	p, err := Quote(f.db, in)
	f.must(err)
	_, err = f.call("A99", 1, 0, "", body)
	conflict(t, err)
	f.must(f.db.Model(&variant.SKU{}).Where("id = 1").Updates(map[string]any{"available": 1, "frozen": 8}).Error)
	available(1)
	conflict(t, f.db.Transaction(func(tx *gorm.DB) error {
		_, err := Reserve(tx, 1, in, p.Version)
		return err
	}))
	f.inventory(10, 0, 0) // The activity pool is not itself a stock deduction.
	in.Lines[0].Qty = 1
	_, err = Quote(f.db, in)
	f.must(err)
	f.must(f.db.Model(&variant.SKU{}).Where("id = 1").Update("active", false).Error)
	_, err = Quote(f.db, in)
	conflict(t, err)
	a := f.ok("C51", in.ActivityID, "").(Activity)
	if len(a.Products) != 1 || a.Products[0].SKUID != 2 {
		t.Fatal(a)
	}
	f.must(f.db.Model(&variant.SKU{}).Where("id = 2").Update("product_id", 2).Error)
	if f.ok("C50", 0, "").(catalog.Page).Total != 0 {
		t.Fatal("invalid SKU binding visible")
	}
	if _, err = f.call("C51", 1, in.ActivityID, "", ""); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatal(err)
	}
	if f.ok("A98", 0, "").(catalog.Page).Total != 1 {
		t.Fatal("admin history must be retained")
	}
}

func TestPromotionPublishAndThresholdEdges(t *testing.T) {
	f := newFixture(t)
	body := `{"name":"九折","enabled":true,"starts_at":"2026-12-01T08:00:00+08:00","ends_at":"2026-12-02T08:00:00+08:00","source":"claim","type":"percent","min_cents":1000,"pay_bps":9000,"total":3,"per_user":1}`
	_, err := f.call("A95", 1, 0, "", body)
	conflict(t, err)
	id := f.ok("A95", 0, strings.Replace(body, "true", "false", 1)).(Result).ID
	update := strings.Replace(body, `"enabled":true`, `"enabled":true,"version":1`, 1)
	_, err = f.call("A96", 1, id, "", update)
	conflict(t, err)
	f.setMarketing(true)
	for _, rate := range []string{"0", "10000", "-1"} {
		if _, err := f.call("A96", 1, id, "", strings.Replace(update, "9000", rate, 1)); !errors.Is(err, catalog.ErrInvalid) {
			t.Fatal(rate, err)
		}
	}
	f.ok("A96", id, update)
	got, err := f.call("C44", 1, id, "coupon", "")
	f.must(err)
	in := Input{Enabled: true, UserID: 1, UserCouponID: got.(UserCoupon).ID, Lines: []Line{{1, 1, 999, 1}}}
	_, err = Quote(f.db, in)
	conflict(t, err)
	in.Lines[0].PriceCents = 1000
	p, err := Quote(f.db, in)
	f.must(err)
	if p.PayableCents != 900 {
		t.Fatal(p)
	}
	f.now = f.now.Add(24 * time.Hour)
	_, err = Quote(f.db, in)
	conflict(t, err)
	f.setMarketing(false)
	f.ok("A97", id, "")
}
