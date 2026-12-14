package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/pkg/wechat"
)

type fixture struct {
	*testing.T
	db  *gorm.DB
	now time.Time
}

func (f *fixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{T: t, now: time.Date(2026, 12, 14, 4, 0, 0, 0, time.UTC)}
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent), NowFunc: func() time.Time { return f.now },
	})
	f.must(err)
	f.db = db
	pool, err := db.DB()
	f.must(err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	f.must(db.AutoMigrate(foundation.Models()...))
	f.must(db.AutoMigrate(Models()...))
	f.must(db.AutoMigrate(&member.User{}))
	for _, sql := range []string{
		"CREATE TABLE t_user_label_rel(user_id INTEGER,label_id INTEGER)",
		"CREATE TABLE t_group(id INTEGER PRIMARY KEY,status TEXT,decision TEXT,min_quantity INTEGER,cutoff_at DATETIME)",
		"CREATE TABLE t_order(id INTEGER PRIMARY KEY,user_id INTEGER,group_id INTEGER,status TEXT,refund_status TEXT)",
		"CREATE TABLE t_user_coupon(id INTEGER PRIMARY KEY,user_id INTEGER,status TEXT,expires_at DATETIME)",
		"INSERT INTO t_user_label_rel VALUES (1,1),(1,2),(2,2)",
		"INSERT INTO t_order VALUES (1,1,1,'ready','none'),(2,1,1,'paid','none'),(3,2,1,'cancelled','full')",
	} {
		f.must(db.Exec(sql).Error)
	}
	f.must(db.Exec("INSERT INTO t_group VALUES (1,'open','pending',2,?)", f.now.Add(time.Hour)).Error)
	for i := 1; i <= 3; i++ {
		f.must(db.Create(&member.User{OpenID: fmt.Sprintf("wx-%d", i)}).Error)
	}
	return f
}

func (f *fixture) call(op string, id uint64, body string) (any, error) {
	f.Helper()
	code, query, _ := strings.Cut(op, "?")
	for _, r := range Routes() {
		if r.Code != code {
			continue
		}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(r.Method, "/"+code+"?"+query, strings.NewReader(body))
		c.Request.Header.Set("Idempotency-Key", "batch1")
		c.Params = gin.Params{{Key: "id", Value: "1"}}
		if code[0] == 'A' {
			c.Set("admin_id", id)
		} else {
			c.Set("user_id", id)
		}
		return r.Handler(c, f.db)
	}
	f.Fatalf("no route %s", code)
	return nil, nil
}

func (f *fixture) ok(op string, id uint64, body string) any {
	f.Helper()
	out, err := f.call(op, id, body)
	f.must(err)
	return out
}

func (f *fixture) template(kind string) {
	f.Helper()
	f.ok("A71", 10, fmt.Sprintf(`{"code":"%s","template_id":"wx_%s","event_type":"%s","enabled":true}`, kind, kind, kind))
}

func (f *fixture) grant(kind string, user uint64, key, result string) MessageGrant {
	f.Helper()
	b, err := json.Marshal(GrantRequest{TemplateCode: kind, TemplateID: "wx_" + kind, GrantEvent: key, Result: result})
	f.must(err)
	return f.ok("C55", user, string(b)).(MessageGrant)
}

func (f *fixture) event(kind string, user, business uint64) Event {
	return Event{Type: kind, UserID: user, BusinessID: business, Data: map[string]string{"thing1": "通知"}, ExpiresAt: f.now.Add(time.Hour)}
}

func (f *fixture) enqueue(e Event) {
	f.Helper()
	f.must(f.db.Transaction(func(tx *gorm.DB) error { return Enqueue(tx, e) }))
}

func (f *fixture) record(kind string, user, business uint64) PushRecord {
	f.Helper()
	var r PushRecord
	f.must(f.db.Where("event_type = ? AND user_id = ? AND business_id = ?", kind, user, business).Take(&r).Error)
	return r
}

type offline struct {
	calls []wechat.Push
	err   error
}

func (s *offline) Send(_ context.Context, p wechat.Push) error {
	s.calls = append(s.calls, p)
	return s.err
}

func TestSubscriptionAndGrant(t *testing.T) {
	f := setup(t)
	if len(Models()) != 4 || len(Routes()) != 9 {
		t.Fatal("unexpected registration count")
	}
	for _, r := range Routes() {
		if r.Public || r.Path[0] != '/' {
			t.Fatalf("bad route %+v", r)
		}
		if _, err := f.call(r.Code, 0, ""); !errors.Is(err, endpoint.ErrForbidden) {
			t.Fatalf("%s: %v", r.Code, err)
		}
	}
	f.template(GroupOpen)
	if p := f.ok("A70", 10, "").(catalog.Page); p.Total != 1 {
		t.Fatal(p)
	}
	state := f.ok("C53", 1, "").(SubscriptionState)
	if state.Subscribed || len(state.Templates) != 1 {
		t.Fatal(state)
	}
	for i := uint64(1); i <= 3; i++ {
		f.ok("C52", i, "")
	}
	f.ok("C54", 3, "")
	f.grant(GroupOpen, 1, "first", "accept")
	f.grant(GroupOpen, 2, "first", "reject")
	f.grant(GroupOpen, 3, "first", "accept")
	if _, err := f.call("C55", 1, `{"template_code":"group_open","template_id":"wx_group_open","grant_event":"first","result":"reject"}`); !errors.Is(err, catalog.ErrConflict) {
		t.Fatalf("grant replay changed result: %v", err)
	}
	e := f.event(GroupOpen, 0, 1)
	if err := Enqueue(f.db, e); !errors.Is(err, gorm.ErrInvalidTransaction) {
		t.Fatal(err)
	}
	f.enqueue(e)
	f.enqueue(e)
	f.must(f.db.Transaction(func(tx *gorm.DB) error { return foundation.EnqueueDemo(tx, "demo", nil) }))
	s := &offline{}
	f.must(Tick(context.Background(), f.db, s))
	f.enqueue(e)
	f.must(Tick(context.Background(), f.db, s))
	if len(s.calls) != 1 || s.calls[0].OpenID != "wx-1" || s.calls[0].TemplateID != "wx_group_open" {
		t.Fatalf("calls=%v", s.calls)
	}
	if f.record(GroupOpen, 1, 1).Status != Accepted || f.record(GroupOpen, 2, 1).Reason != "unauthorized" {
		t.Fatal("wrong recipients")
	}
	if f.grant(GroupOpen, 1, "first", "accept").Available {
		t.Fatal("grant replay restored consumed permission")
	}
	var demo foundation.LocalMessage
	f.must(f.db.Where("event_type = ?", foundation.EventDemo).Take(&demo).Error)
	if demo.Status != foundation.MessagePending {
		t.Fatal("demo consumed")
	}
	f.ok("A72", 10, `{"code":"group_open","event_type":"group_open","template_id":"changed","enabled":false}`)
	if len(f.ok("C53", 1, "").(SubscriptionState).Templates) != 0 {
		t.Fatal("disabled template exposed")
	}
}

func TestBroadcastAndAudit(t *testing.T) {
	f := setup(t)
	f.template(Activity)
	f.grant(Activity, 1, "g1", "accept")
	const body = `{"event_type":"activity","business_id":101,"template_code":"activity","audience":"labels","label_ids":[1,2],"data":{"thing1":"活动"},"expires_at":"2026-12-14T14:00:00+08:00"}`
	out := f.ok("A73", 9, body).(Batch)
	if out.Recipients != 2 || f.ok("A73", 9, body).(Batch) != out {
		t.Fatal(out)
	}
	if _, err := f.call("A73", 9, strings.Replace(body, "101", "102", 1)); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	if p := f.ok("A74?status=processing&batch_no="+out.BatchNo, 9, "").(catalog.Page); p.Total != 2 {
		t.Fatal(p)
	}
	s := &offline{}
	f.must(Tick(context.Background(), f.db, s))
	if len(s.calls) != 1 || f.record(Activity, 2, 101).Reason != "unauthorized" {
		t.Fatal(s.calls)
	}
	f.ok("A73", 8, body)
	f.must(Tick(context.Background(), f.db, s))
	if p := f.ok("A74?status=skipped&user_id=1", 9, "").(catalog.Page); p.Total != 1 || len(s.calls) != 1 {
		t.Fatal(p)
	}
	f.ok("A73", 7, strings.Replace(strings.Replace(body, "101", "102", 1), `"template_code":"activity"`, `"template_code":"missing"`, 1))
	f.must(Tick(context.Background(), f.db, s))
	if f.record(Activity, 1, 102).Reason != "no_template" || len(s.calls) != 1 {
		t.Fatal("missing template sent")
	}
	f.must(f.db.Migrator().DropTable(&foundation.AuditLog{}))
	if _, err := f.call("A73", 6, strings.Replace(body, "101", "103", 1)); err == nil {
		t.Fatal("expected audit failure")
	}
	if p := f.ok("A74?batch_no=admin:6:batch1", 6, "").(catalog.Page); p.Total != 0 {
		t.Fatal("audit failure committed batch")
	}
	if _, err := f.call("C52", 1, ""); err == nil || f.ok("C53", 1, "").(SubscriptionState).Subscribed {
		t.Fatal("audit failure committed subscription")
	}
}

func TestRecheckOrderCouponAndGroup(t *testing.T) {
	f := setup(t)
	for _, kind := range []string{Payment, Arrival, Cutoff, GroupSuccess, CouponExpiry} {
		f.template(kind)
		f.grant(kind, 1, "g1", "accept")
	}
	f.must(f.db.Exec("INSERT INTO t_user_coupon VALUES (1,1,'available',?),(2,1,'used',?)", f.now.Add(time.Hour), f.now.Add(time.Hour)).Error)
	for _, kind := range []string{Arrival, CouponExpiry, Payment} {
		f.enqueue(f.event(kind, 1, 1))
		f.enqueue(f.event(kind, 1, 2))
	}
	e := f.event(Cutoff, 0, 1)
	e.NotBefore = f.now.Add(10 * time.Minute)
	f.enqueue(e)
	s := &offline{}
	f.must(Tick(context.Background(), f.db, s))
	if len(s.calls) != 3 || f.record(Arrival, 1, 2).Reason != "ineligible" || f.record(CouponExpiry, 1, 2).Reason != "ineligible" ||
		f.record(Payment, 1, 2).Reason != "unauthorized" {
		t.Fatalf("eligibility mismatch: %v", s.calls)
	}
	f.now = f.now.Add(10 * time.Minute)
	f.must(f.db.Exec("UPDATE t_group SET cutoff_at = ?", f.now.Add(time.Hour)).Error)
	f.must(Tick(context.Background(), f.db, s))
	if f.record(Cutoff, 1, 1).Reason != "cutoff_changed" {
		t.Fatal("old cutoff still valid")
	}
	e.ExpiresAt = f.now.Add(time.Hour)
	f.enqueue(e)
	f.must(Tick(context.Background(), f.db, s))
	f.must(f.db.Exec("UPDATE t_group SET status='closed',decision='success'").Error)
	f.enqueue(f.event(GroupSuccess, 0, 1))
	f.must(Tick(context.Background(), f.db, s))
	if len(s.calls) != 5 || f.record(GroupSuccess, 1, 1).Status != Accepted {
		t.Fatal(s.calls)
	}
}

func TestRetriesAndManualReview(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		sendErr                error
		wantStatus, wantReason string
		calls                  int
	}{
		{"temporary", wechat.ErrPushTemporary, Failed, "retry_limit", 5},
		{"unknown", wechat.ErrPushUnknown, Failed, "unconfirmed", 1},
		{"denied", wechat.ErrPushDenied, Skipped, "channel_denied", 1},
		{"rejected", wechat.ErrPushRejected, Failed, "channel_rejected", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.template(Arrival)
			f.grant(Arrival, 1, "g1", "accept")
			f.enqueue(f.event(Arrival, 1, 1))
			if err := Tick(context.Background(), f.db, nil); !errors.Is(err, wechat.ErrPushDisabled) || f.record(Arrival, 1, 1).Attempts != 0 {
				t.Fatal(err)
			}
			s := &offline{err: tc.sendErr}
			for i := 0; i < 6; i++ {
				f.now = f.now.Add(9 * time.Minute)
				err := Tick(context.Background(), f.db, s)
				if i < tc.calls && tc.wantStatus == Failed && !errors.Is(err, tc.sendErr) {
					t.Fatalf("attempt %d: %v", i, err)
				}
				if i == 4 && tc.calls == 5 && !errors.Is(err, foundation.ErrRetryLimit) {
					t.Fatalf("missing manual escalation: %v", err)
				}
			}
			r := f.record(Arrival, 1, 1)
			if r.Status != tc.wantStatus || r.Reason != tc.wantReason || len(s.calls) != tc.calls || int(r.Attempts) != tc.calls {
				t.Fatal(r, len(s.calls))
			}
		})
	}
}

func TestRetryRevalidates(t *testing.T) {
	for _, reason := range []string{"expired", "unauthorized", "ineligible", "template_changed", "accepted", "unconfirmed"} {
		t.Run(reason, func(t *testing.T) {
			f := setup(t)
			f.template(Arrival)
			f.grant(Arrival, 1, "g1", "accept")
			f.enqueue(f.event(Arrival, 1, 1))
			s := &offline{err: wechat.ErrPushTemporary}
			if err := Tick(context.Background(), f.db, s); !errors.Is(err, wechat.ErrPushTemporary) {
				t.Fatal(err)
			}
			s.err = nil
			f.must(Tick(context.Background(), f.db, s))
			f.now = f.now.Add(time.Minute)
			switch reason {
			case "expired":
				f.now = f.now.Add(time.Hour)
			case "unauthorized":
				f.grant(Arrival, 1, "g2", "reject")
			case "ineligible":
				f.must(f.db.Exec("UPDATE t_order SET refund_status='processing'").Error)
			case "template_changed":
				f.ok("A72", 9, `{"code":"arrival","event_type":"arrival","template_id":"new","enabled":true}`)
			case "unconfirmed":
				f.must(f.db.Exec("UPDATE t_local_message SET status='running'").Error)
			}
			err := Tick(context.Background(), f.db, s)
			r := f.record(Arrival, 1, 1)
			if reason == "accepted" {
				if err != nil || len(s.calls) != 2 || r.Status != Accepted {
					t.Fatal(err, r)
				}
			} else if len(s.calls) != 1 || r.Reason != reason {
				t.Fatal(reason, r, err)
			}
		})
	}
}

func TestOutboxRollbackAndCompetingClaims(t *testing.T) {
	f := setup(t)
	f.template(Payment)
	f.grant(Payment, 1, "once", "accept")
	e := f.event(Payment, 1, 1)
	stop := errors.New("business rollback")
	err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := Enqueue(tx, e); err != nil {
			return err
		}
		return stop
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	for _, model := range []any{&PushRecord{}, &foundation.LocalMessage{}} {
		var count int64
		f.must(f.db.Model(model).Count(&count).Error)
		if count != 0 {
			t.Fatal("orphaned notification after rollback")
		}
	}
	f.enqueue(e)
	f.enqueue(f.event(Payment, 1, 2))
	// Two workers read the same candidate before either acquired its lease.
	var first delivery
	f.must(f.db.Order("id").Take(&first.message).Error)
	second := first
	for i, worker := range []*delivery{&first, &second} {
		f.must(f.db.Transaction(func(tx *gorm.DB) error {
			send, err := worker.prepare(tx, true)
			if send != (i == 0) {
				t.Fatalf("worker %d: send=%t", i, send)
			}
			return err
		}))
	}
	// A different order cannot spend the grant reserved by that first worker.
	s := &offline{}
	f.must(Tick(context.Background(), f.db, s))
	if len(s.calls) != 0 || f.record(Payment, 1, 2).Reason != "unauthorized" {
		t.Fatal(s.calls)
	}
	f.must(f.db.Transaction(func(tx *gorm.DB) error { return first.acknowledge(tx, nil) }))
	err = f.db.Transaction(func(tx *gorm.DB) error { return first.acknowledge(tx, wechat.ErrPushRejected) })
	if !errors.Is(err, foundation.ErrLeaseLost) || f.record(Payment, 1, 1).Status != Accepted {
		t.Fatal(err)
	}
}

func TestFanoutCursorAndValidation(t *testing.T) {
	f := setup(t)
	var subs []ShopSubscription
	for id := uint64(1); id <= 101; id++ {
		subs = append(subs, ShopSubscription{UserID: id, Subscribed: true})
	}
	f.must(f.db.Create(&subs).Error)
	f.enqueue(f.event(GroupOpen, 0, 1))
	for range 2 {
		f.must(Tick(context.Background(), f.db, nil))
	}
	if p := f.ok("A74?status=skipped", 1, "").(catalog.Page); p.Total != 101 {
		t.Fatal(p.Total)
	}
	f.template(GroupOpen)
	for _, tc := range []struct {
		code, body string
		want       error
	}{
		{"A71", `{"code":"another","event_type":"activity","template_id":"wx_group_open","enabled":true}`, catalog.ErrConflict},
		{"A72", `{"code":"group_open","event_type":"payment","template_id":"new","enabled":true}`, catalog.ErrConflict},
		{"C55", `{"template_code":"group_open","template_id":"other","grant_event":"one","result":"accept"}`, catalog.ErrConflict},
		{"C55", `{"user_id":2}`, catalog.ErrInvalid},
		{"A74?status=read", "", catalog.ErrInvalid},
		{"A73", `{"event_type":"payment"}`, catalog.ErrInvalid},
	} {
		if _, err := f.call(tc.code, 1, tc.body); !errors.Is(err, tc.want) {
			t.Fatalf("%s: %v", tc.code, err)
		}
	}
}

func TestTemplateFieldMapping(t *testing.T) {
	f := setup(t)
	f.ok("A71", 1, `{"code":"coupon_expiry","template_id":"wx_coupon_expiry","event_type":"coupon_expiry","enabled":true,"field_map":{"name":"thing1","expires_at":"time2"}}`)
	f.grant(CouponExpiry, 1, "grant", "accept")
	f.must(f.db.Exec("INSERT INTO t_user_coupon VALUES (1,1,'available',?),(2,1,'available',?)", f.now.Add(time.Hour), f.now.Add(time.Hour)).Error)
	f.enqueue(f.event(CouponExpiry, 1, 1))
	e := f.event(CouponExpiry, 1, 2)
	e.Data = map[string]string{"name": "满减券", "expires_at": "2026-12-14 13:00", "other": "不外发"}
	f.enqueue(e)
	s := &offline{}
	f.must(Tick(context.Background(), f.db, s))
	if f.record(CouponExpiry, 1, 1).Reason != "missing_field" || len(s.calls) != 1 ||
		len(s.calls[0].Data) != 2 || s.calls[0].Data["thing1"] != "满减券" || s.calls[0].Data["time2"] != e.Data["expires_at"] {
		t.Fatalf("unexpected mapping: %+v", s.calls)
	}
}
