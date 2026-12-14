package marketing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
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
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
	"github.com/fulldog/ktt/daigou-backend/internal/settings"
)

type fixture struct {
	t      *testing.T
	db     *gorm.DB
	now    time.Time
	routes map[string]endpoint.Route
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.setMarketing(true)
	return f
}

func (f *fixture) setMarketing(enabled bool) {
	f.t.Helper()
	rules, err := settings.Current(f.db)
	f.must(err)
	rules.Version++
	rules.MarketingEnabled = enabled
	raw, err := json.Marshal(rules)
	f.must(err)
	f.must(f.db.Create(&foundation.SystemConfig{
		ConfigKey: "rules", Version: rules.Version, Parameters: string(raw), EffectiveAt: f.now, ApproverID: 1,
	}).Error)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	f := &fixture{t: t, now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), routes: map[string]endpoint.Route{}}
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "test.db")+"?_pragma=busy_timeout(10000)"), &gorm.Config{
		NowFunc: func() time.Time { return f.now }, Logger: logger.Default.LogMode(logger.Silent),
	})
	f.must(err)
	f.db = db
	conn, err := db.DB()
	f.must(err)
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { conn.Close() })
	f.must(db.AutoMigrate(foundation.Models()...))
	f.must(db.AutoMigrate(notify.Models()...))
	f.must(db.AutoMigrate(Models()...))
	f.must(db.AutoMigrate(&member.User{}, &catalog.Product{}))
	for i := 1; i <= 5; i++ {
		f.must(db.Create(&member.User{OpenID: fmt.Sprint(i)}).Error)
	}
	f.must(db.Create(&catalog.Product{Name: "A", Published: true}).Error)
	for _, r := range Routes() {
		f.routes[r.Code] = r
	}
	return f
}

func (f *fixture) call(code string, uid, id uint64, key, body string) (any, error) {
	r := f.routes[code]
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(r.Method, r.Path, strings.NewReader(body))
	c.Request.Header.Set("Idempotency-Key", key)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(id)}}
	if strings.HasPrefix(code, "A") {
		c.Set("admin_id", uid)
	} else {
		c.Set("user_id", uid)
	}
	return r.Handler(c, f.db)
}

func (f *fixture) ok(code string, id uint64, body string) any {
	f.t.Helper()
	v, err := f.call(code, 1, id, "", body)
	f.must(err)
	return v
}

func (f *fixture) template(source string, amount, total, limit int64) uint64 {
	f.t.Helper()
	c := Coupon{Config: Config{Name: "券", Version: 1, Enabled: true}, Window: Window{f.now, f.now.Add(24 * time.Hour)},
		Terms: Terms{Type: Cash, OffCents: amount}, Total: total, PerUser: limit, Source: source}
	f.must(f.db.Create(&c).Error)
	return c.ID
}

func (f *fixture) coupon(amount int64) UserCoupon {
	f.t.Helper()
	id := f.template(Claim, amount, 3, 1)
	v, err := f.call("C44", 1, id, fmt.Sprint(id), "{}")
	f.must(err)
	return v.(UserCoupon)
}

func (f *fixture) reserve(id uint64, in Input) Pricing {
	f.t.Helper()
	p, err := Quote(f.db, in)
	f.must(err)
	f.must(f.db.Transaction(func(tx *gorm.DB) error {
		got, err := Reserve(tx, id, in, p.Version)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(got, p) {
			return errors.New("quote drift")
		}
		return nil
	}))
	return p
}

func (f *fixture) apply(id uint64, fn func(*gorm.DB, uint64) error) error {
	return f.db.Transaction(func(tx *gorm.DB) error { return fn(tx, id) })
}

func (f *fixture) refund(id uint64, no string, keys ...UnitKey) (RefundResult, error) {
	var r RefundResult
	err := f.db.Transaction(func(tx *gorm.DB) error {
		var err error
		r, err = Refund(tx, id, no, keys, false)
		return err
	})
	return r, err
}

func (f *fixture) status(id uint64, want string) {
	f.t.Helper()
	var c UserCoupon
	f.must(f.db.Take(&c, id).Error)
	if c.Status != want {
		f.t.Fatalf("coupon %d: %s, want %s", id, c.Status, want)
	}
}

func (f *fixture) balance(want Balance) {
	f.t.Helper()
	if got := f.ok("C46", 0, "").(Balance); got != want {
		f.t.Fatalf("balance %+v, want %+v", got, want)
	}
}

func TestVoucherShortageHandoverAndExpiry(t *testing.T) {
	f := setup(t)
	in := Input{UserID: 1, Lines: []Line{{2, 2, 3000, 2}, {1, 1, 2000, 3}}}
	trial := f.reserve(1, in)
	if trial.PayableCents != 12000 || trial.DiscountCents != 0 {
		t.Fatal(trial)
	}
	var count int64
	f.must(f.db.Model(&PointsRecord{}).Count(&count).Error)
	if count != 0 {
		t.Fatal("disabled policy wrote rewards")
	}
	c := f.coupon(1200)
	in.UserCouponID = c.ID
	if _, err := Quote(f.db, in); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	in.Enabled, in.PointsPerYuan, in.GrowthPerYuan, in.ValidDays = true, 1, 2, 2
	p := f.reserve(2, in)
	if p.OriginalCents != 12000 || p.PayableCents != 10800 || p.DiscountCents != 1200 || len(p.Units) != 5 {
		t.Fatal(p)
	}
	for i, want := range []int64{1800, 1800, 1800, 2700, 2700} {
		if p.Units[i].NetCents != want {
			t.Fatal(p.Units)
		}
	}
	f.status(c.ID, Held)
	f.balance(Balance{})
	f.must(f.apply(2, Pay))
	f.must(f.apply(2, Pay))
	f.status(c.ID, Used)
	f.balance(Balance{PendingPoints: 108, PendingGrowth: 216})
	if err := f.apply(2, Release); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	fail := errors.New("refund not confirmed")
	err := f.db.Transaction(func(tx *gorm.DB) error {
		if _, err := Refund(tx, 2, "R1", []UnitKey{{2, 2}}, false); err != nil {
			return err
		}
		return fail
	})
	if !errors.Is(err, fail) {
		t.Fatal(err)
	}
	f.balance(Balance{PendingPoints: 108, PendingGrowth: 216})
	for range 2 {
		r, err := f.refund(2, "R1", UnitKey{2, 2})
		f.must(err)
		if r != (RefundResult{2700, 8100, 4}) {
			t.Fatal(r)
		}
	}
	if _, err := f.refund(2, "R1", UnitKey{2, 1}); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	if _, err := f.refund(2, "R2", UnitKey{2, 2}); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	f.status(c.ID, Used)
	f.balance(Balance{PendingPoints: 81, PendingGrowth: 162})
	f.must(f.apply(2, Handover))
	f.must(f.apply(2, Handover))
	f.must(f.apply(2, Pay))
	f.balance(Balance{Points: 81, Growth: 162})
	if _, err := f.refund(2, "late", UnitKey{1, 1}); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	f.must(Tick(context.Background(), f.db))
	f.must(f.db.Model(&foundation.LocalMessage{}).Count(&count).Error)
	if count != 0 {
		t.Fatal("used coupon reminder")
	}
	template := f.template(Exchange, 100, 2, 1)
	f.must(f.db.Create(&PointsGoods{Config: Config{Enabled: true}, CouponID: template, Cost: 30}).Error)
	_, err = f.call("C49", 1, 1, "spend", "")
	f.must(err)
	f.balance(Balance{Points: 51, Growth: 162})
	f.now = f.now.Add(48 * time.Hour)
	f.balance(Balance{Growth: 162})
	for range 2 {
		f.must(Tick(context.Background(), f.db))
	}
	f.balance(Balance{Growth: 162})
	var expired []PointsRecord
	f.must(f.db.Where("kind = ?", Expired).Find(&expired).Error)
	if len(expired) != 1 || expired[0].Delta != -51 {
		t.Fatal(expired)
	}
	if n := f.ok("C47", 0, "").(catalog.Page).Total; n != 8 {
		t.Fatal(n)
	}
}

func TestRemainderReleaseAndReturn(t *testing.T) {
	f := setup(t)
	c := f.coupon(200)
	in := Input{UserID: 1, UserCouponID: c.ID, Enabled: true, Lines: []Line{{1, 1, 100, 3}}, PointsPerYuan: 1}
	f.reserve(1, in)
	if _, err := Quote(f.db, in); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	f.must(f.apply(1, Release))
	f.must(f.apply(1, Release))
	if err := f.apply(1, Pay); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	f.status(c.ID, Available)
	p := f.reserve(2, in)
	if p.PayableCents != 100 {
		t.Fatal(p)
	}
	f.must(f.apply(2, Pay))
	var total int64
	for i, want := range []int64{33, 33, 34} {
		r, err := f.refund(2, fmt.Sprint("R", i), p.Units[i].UnitKey)
		f.must(err)
		if r.RefundCents != want {
			t.Fatal(r)
		}
		total += r.RefundCents
		if i < 2 {
			f.status(c.ID, Used)
		}
	}
	if total != 100 {
		t.Fatal(total)
	}
	f.status(c.ID, Available)
	f.balance(Balance{})
	if err := f.apply(2, Handover); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	f.reserve(3, in)
	f.must(f.apply(3, Pay))
	f.now = f.now.Add(24 * time.Hour)
	_, err := f.refund(3, "expired", UnitKey{1, 1}, UnitKey{1, 2}, UnitKey{1, 3})
	f.must(err)
	f.status(c.ID, Expired)
}

func TestDiscountThresholdVersionAndExclusivity(t *testing.T) {
	f := setup(t)
	body := `{"name":"A 三件九折","enabled":true,"starts_at":"2026-12-01T08:00:00+08:00","ends_at":"2026-12-02T08:00:00+08:00","min_qty":3,"pay_bps":9000,"product_ids":[1]}`
	r := f.ok("A91", 0, body).(Result)
	in := Input{UserID: 1, RuleID: r.ID, Enabled: true, Lines: []Line{{1, 1, 2000, 2}, {2, 2, 3000, 2}}}
	if _, err := Quote(f.db, in); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	in.Lines[0].Qty = 3
	p, err := Quote(f.db, in)
	f.must(err)
	if p.DiscountCents != 600 || p.Units[4].NetCents != 3000 {
		t.Fatal(p)
	}
	in.Lines[0], in.Lines[1] = in.Lines[1], in.Lines[0]
	reversed, err := Quote(f.db, in)
	f.must(err)
	if reversed.Version != p.Version {
		t.Fatal("unstable quote")
	}
	in.UserCouponID = 1
	if _, err := Quote(f.db, in); !errors.Is(err, catalog.ErrInvalid) {
		t.Fatal(err)
	}
	in.UserCouponID, in.ActivityID = 0, 1
	if _, err := Quote(f.db, in); !errors.Is(err, catalog.ErrInvalid) {
		t.Fatal(err)
	}
	in.ActivityID = 0
	update := strings.Replace(body, `"name":`, `"version":1,"name":`, 1)
	f.ok("A92", r.ID, update)
	if _, err := f.call("A92", 1, r.ID, "", update); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	err = f.db.Transaction(func(tx *gorm.DB) error { _, e := Reserve(tx, 1, in, p.Version); return e })
	if !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	f.reserve(1, in)
	f.must(f.apply(1, Pay))
	rf, err := f.refund(1, "R", UnitKey{1, 1})
	f.must(err)
	if rf.RefundCents != 1800 || rf.NetCents != 9600 {
		t.Fatal(rf)
	}
	f.ok("A93", r.ID, "")
	if f.ok("C42", 0, "").(catalog.Page).Total != 0 {
		t.Fatal("disabled rule")
	}
}

func race(t *testing.T, n int, run func(i int) error) int {
	t.Helper()
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() { defer wg.Done(); <-start; results <- run(i) }()
	}
	close(start)
	wg.Wait()
	close(results)
	var success int
	for err := range results {
		if err == nil {
			success++
		} else if !errors.Is(err, catalog.ErrConflict) {
			t.Fatal(err)
		}
	}
	return success
}

func TestConcurrentClaimsAndRedemptions(t *testing.T) {
	f := setup(t)
	pool, err := f.db.DB()
	f.must(err)
	pool.SetMaxOpenConns(4)
	id := f.template(Claim, 100, 3, 1)
	if wins := race(t, 12, func(i int) error { _, err := f.call("C44", 1, id, fmt.Sprint(i), ""); return err }); wins != 1 {
		t.Fatal(wins)
	}
	if wins := race(t, 4, func(i int) error { _, err := f.call("C44", uint64(2+i), id, "other", ""); return err }); wins != 2 {
		t.Fatal(wins)
	}
	id2 := f.template(Claim, 100, 10, 10)
	if wins := race(t, 8, func(i int) error { _, err := f.call("C44", 1, id2, "same", ""); return err }); wins != 8 {
		t.Fatal(wins)
	}
	if _, err := f.call("C44", 1, id, "same", ""); !errors.Is(err, foundation.ErrConflict) {
		t.Fatal(err)
	}
	if f.ok("C45", 0, "").(catalog.Page).Total != 2 {
		t.Fatal("double issue or wrong user")
	}
	f.must(f.db.Model(&member.User{}).Where("id = 1").Update("points", 100).Error)
	cid := f.template(Exchange, 100, 1, 1)
	if _, err := f.call("C44", 1, cid, "bypass", ""); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	f.must(f.db.Create(&PointsGoods{Config: Config{Enabled: true}, CouponID: cid, Cost: 40}).Error)
	if wins := race(t, 8, func(i int) error { _, err := f.call("C49", 1, 1, "redeem", "{}"); return err }); wins != 8 {
		t.Fatal(wins)
	}
	f.balance(Balance{Points: 60})
	if _, err := f.call("C49", 1, 1, "soldout", ""); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	f.balance(Balance{Points: 60})
	other := f.template(Exchange, 100, 10, 10)
	f.must(f.db.Create(&PointsGoods{Config: Config{Enabled: true}, CouponID: other, Cost: 40}).Error)
	if wins := race(t, 8, func(i int) error { _, err := f.call("C49", 1, 2, fmt.Sprint(i), ""); return err }); wins != 1 {
		t.Fatal(wins)
	}
	f.balance(Balance{Points: 20})
	if f.ok("A106", 0, "").(catalog.Page).Total != 2 {
		t.Fatal("duplicate exchange")
	}
	var count int64
	f.must(f.db.Model(&foundation.AuditLog{}).Count(&count).Error)
	if count != 6 {
		t.Fatal(count)
	}
	f.must(f.db.Model(&member.User{}).Where("id = 1").Update("blacklisted", true).Error)
	if _, err := f.call("C44", 1, id2, "deny", ""); !errors.Is(err, endpoint.ErrForbidden) {
		t.Fatal(err)
	}
}

func TestCouponConfigAndReminder(t *testing.T) {
	f := setup(t)
	body := `{"name":"券","enabled":true,"starts_at":"2026-12-01T08:00:00+08:00","ends_at":"2026-12-02T08:00:00+08:00","type":"cash","off_cents":1200,"total":10,"per_user":1,"source":"claim"}`
	v, err := f.call("A95", 1, 0, "admin", body)
	f.must(err)
	id := v.(Result).ID
	_, err = f.call("A95", 1, 0, "admin", body)
	f.must(err)
	if f.ok("C43", 0, "").(catalog.Page).Total != 1 {
		t.Fatal("duplicate template")
	}
	if _, err := f.call("C44", 1, id, "", ""); !errors.Is(err, catalog.ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := f.call("C44", 1, id, "key", `{"user_id":2}`); !errors.Is(err, catalog.ErrInvalid) {
		t.Fatal(err)
	}
	value, err := f.call("C44", 1, id, "key", "")
	f.must(err)
	uc := value.(UserCoupon)
	update := strings.Replace(body, `"off_cents":1200`, `"version":1,"off_cents":500`, 1)
	f.ok("A96", id, update)
	f.ok("A97", id, "")
	if f.ok("C43", 0, "").(catalog.Page).Total != 0 {
		t.Fatal("stopped template")
	}
	p, err := Quote(f.db, Input{UserID: 1, Enabled: true, UserCouponID: uc.ID, Lines: []Line{{1, 1, 2000, 1}}})
	f.must(err)
	if p.DiscountCents != 1200 {
		t.Fatal("repriced old coupon")
	}
	for range 2 {
		f.must(Tick(context.Background(), f.db))
	}
	var messages []foundation.LocalMessage
	f.must(f.db.Find(&messages).Error)
	if len(messages) != 1 || messages[0].RecipientID != 1 {
		t.Fatal(messages)
	}
	f.now = f.now.Add(24 * time.Hour)
	f.must(Tick(context.Background(), f.db))
	f.status(uc.ID, Expired)
	cid := f.template(Exchange, 50, 5, 2)
	goodsBody := fmt.Sprintf(`{"name":"兑换","enabled":true,"cost":10,"coupon_id":%d}`, cid)
	g := f.ok("A103", 0, goodsBody).(Result)
	f.ok("A104", g.ID, strings.Replace(goodsBody, `"cost":10`, `"version":1,"cost":20`, 1))
	if f.ok("C48", 0, "").(catalog.Page).Total != 1 {
		t.Fatal("goods")
	}
	f.ok("A105", g.ID, "")
	if f.ok("C48", 0, "").(catalog.Page).Total != 0 {
		t.Fatal("disabled goods")
	}
}

func TestRoutesAndSchemas(t *testing.T) {
	f := setup(t)
	if len(f.routes) != 27 || len(Models()) != 9 {
		t.Fatal("inventory")
	}
	for i := 42; i <= 51; i++ {
		r := f.routes[fmt.Sprint("C", i)]
		if r.Handler == nil || r.Public != (i == 42 || i == 43 || i == 48 || i == 50 || i == 51) {
			t.Fatal(r)
		}
	}
	for i := 90; i <= 106; i++ {
		r := f.routes[fmt.Sprint("A", i)]
		if r.Public || r.Handler == nil {
			t.Fatal(r)
		}
	}
	for _, code := range []string{"A90", "A94", "A98", "A102", "A106", "C42", "C43", "C45", "C47", "C48"} {
		data, err := json.Marshal(f.ok(code, 0, ""))
		f.must(err)
		if !strings.Contains(string(data), `"list":[]`) {
			t.Fatalf("%s %s", code, data)
		}
	}
}
