package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
)

type fixture struct {
	db     *gorm.DB
	router *gin.Engine
}

func setup(t *testing.T) fixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { pool.Close() })
	if err := db.AutoMigrate(append(Models(), &foundation.SystemConfig{}, &foundation.AuditLog{})...); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	for _, op := range Routes() {
		prefix := "/api/v1"
		if strings.HasPrefix(op.Code, "A") {
			prefix = "/admin/v1"
		}
		r.Handle(op.Method, prefix+op.Path, func(c *gin.Context) {
			c.Header(response.TraceHeader, "test-trace")
			if prefix == "/admin/v1" {
				c.Set("admin_id", uint64(7))
			} else if !op.Public {
				c.Set("user_id", uint64(13))
			}
			endpoint.Serve(c, db, op.Handler)
		})
	}
	return fixture{db: db, router: r}
}

func (f fixture) request(method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}

func (f fixture) call(t *testing.T, method, path, body string, want int, dst any) {
	t.Helper()
	w := f.request(method, path, body)
	var envelope struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || w.Code != want ||
		(want == 200) != (envelope.Code == 0) {
		t.Fatalf("%s %s: want %d, got %d: %s", method, path, want, w.Code, w.Body)
	}
	if dst != nil {
		if err := json.Unmarshal(envelope.Data, dst); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRoutesAndIdentity(t *testing.T) {
	f := setup(t)
	seen := map[string]bool{}
	for _, op := range Routes() {
		wantPublic := op.Code == "C56" || op.Code == "C57" || op.Code == "C58"
		if seen[op.Code] || op.Name == "" || op.Public != wantPublic || op.Public && op.Method != "GET" {
			t.Fatalf("bad route: %+v", op)
		}
		seen[op.Code] = true
		if !op.Public {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			if _, err := op.Handler(c, f.db); !errors.Is(err, endpoint.ErrForbidden) {
				t.Fatalf("%s missing identity: %v", op.Code, err)
			}
		}
	}
	for _, code := range strings.Fields("A88 A89 A107 A108 A109 A110 A111 A112 A113 A114 C56 C57 C58 C59") {
		if !seen[code] {
			t.Errorf("missing %s", code)
		}
	}
	if len(seen) != 14 {
		t.Fatalf("got %d routes", len(seen))
	}
}

const rulesPath = "/admin/v1/system-configs"

func TestRulesHistoryAndStop(t *testing.T) {
	f := setup(t)
	var initial RuleView
	f.call(t, "GET", rulesPath, "", 200, &initial)
	if initial.Version != 0 || !initial.OrdersEnabled || !initial.PaymentsEnabled || initial.MarketingEnabled ||
		initial.PaymentMinutes != 15 || initial.PaymentChannelRef != "server_default" || len(initial.Impact) != 7 {
		t.Fatalf("initial: %+v", initial)
	}
	for i, change := range []struct{ key, value string }{
		{"orders_enabled", "false"}, {"payments_enabled", "false"}, {"marketing_enabled", "true"},
		{"payment_minutes", "12"}, {"payment_channel_ref", `"server_backup"`},
		{"cutoff_reminder_minutes", "0"}, {"pickup_window_minutes", "90"}, {"orders_enabled", "true"},
	} {
		var v RuleView
		f.call(t, "PUT", rulesPath+"/"+change.key, fmt.Sprintf(`{"version":%d,"value":%s}`, i, change.value), 200, &v)
		if v.Version != uint64(i+1) || v.ApproverID != 7 || v.EffectiveAt == nil || v.Impact[change.key] == "" {
			t.Fatalf("publication %s: %+v", change.key, v)
		}
	}
	var old RuleView
	f.call(t, "GET", rulesPath+"?version=1", "", 200, &old)
	if old.OrdersEnabled || !old.PaymentsEnabled || old.MarketingEnabled || old.PaymentMinutes != 15 {
		t.Fatalf("old snapshot drifted: %+v", old)
	}
	var base RuleView
	f.call(t, "GET", rulesPath+"?version=0", "", 200, &base)
	if base.Rules != initial.Rules {
		t.Fatalf("version zero drifted: %+v", base)
	}
	f.call(t, "GET", rulesPath+"?version=9", "", 404, nil)
	f.call(t, "GET", rulesPath+"?version=-1", "", 400, nil)
	f.call(t, "PUT", rulesPath+"/orders_enabled", `{"version":1,"value":false}`, 409, nil)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		r, err := Current(tx)
		if err != nil {
			return err
		}
		if r.Version != 8 || !r.OrdersEnabled || r.PaymentsEnabled || !r.MarketingEnabled ||
			r.PaymentMinutes != 12 || r.PaymentChannelRef != "server_backup" ||
			r.CutoffReminderMinutes != 0 || r.PickupWindowMinutes != 90 {
			return fmt.Errorf("wrong current rules: %+v", r)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRulesRejectInvalidOrSensitiveData(t *testing.T) {
	f := setup(t)
	for _, tc := range []struct{ name, key, body string }{
		{"no version", "orders_enabled", `{"value":false}`},
		{"no value", "orders_enabled", `{"version":0}`},
		{"null", "orders_enabled", `{"version":0,"value":null}`},
		{"string boolean", "orders_enabled", `{"version":0,"value":"false"}`},
		{"extra field", "orders_enabled", `{"version":0,"value":false,"api_key":"blocked"}`},
		{"trailing JSON", "orders_enabled", `{"version":0,"value":false} {}`},
		{"unknown key", "api_v3_key", `{"version":0,"value":"blocked"}`},
		{"forbidden ref", "payment_channel_ref", `{"version":0,"value":"merchant-secret"}`},
		{"object value", "payment_channel_ref", `{"version":0,"value":{"secret":"blocked"}}`},
		{"zero", "payment_minutes", `{"version":0,"value":0}`},
		{"fraction", "payment_minutes", `{"version":0,"value":1.5}`},
		{"above limit", "pickup_window_minutes", `{"version":0,"value":10081}`},
		{"separate stream", "customer_service", `{"version":0,"value":"4001234567"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.call(t, "PUT", rulesPath+"/"+tc.key, tc.body, 400, nil)
		})
	}
	var count int64
	if err := f.db.Model(&foundation.SystemConfig{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("unexpected configs: %d %v", count, err)
	}
	if err := f.db.Create(&foundation.SystemConfig{ConfigKey: "rules", Version: 1, Parameters: `{}`}).Error; err != nil {
		t.Fatal(err)
	}
	if r, err := Current(f.db); err == nil || r.OrdersEnabled || r.PaymentsEnabled {
		t.Fatalf("corrupt rules fell back to enabled: %+v %v", r, err)
	}
}

func TestConcurrentPublication(t *testing.T) {
	f := setup(t)
	const requests = 12
	status := make(chan int, requests)
	for range requests {
		go func() {
			status <- f.request("PUT", rulesPath+"/orders_enabled", `{"version":0,"value":false}`).Code
		}()
	}
	got := map[int]int{}
	for range requests {
		got[<-status]++
	}
	if got[200] != 1 || got[409] != requests-1 {
		t.Fatalf("statuses: %v", got)
	}
	var logs []foundation.AuditLog
	if err := f.db.Find(&logs).Error; err != nil || len(logs) != 1 || logs[0].Action != "rules.orders_enabled" ||
		logs[0].ActorID != 7 || logs[0].TraceID != "test-trace" || !strings.Contains(logs[0].AfterSummary, "version=1") {
		t.Fatalf("audit: %+v %v", logs, err)
	}
}

func TestSeparateServiceVersionsAndPublicProjection(t *testing.T) {
	f := setup(t)
	const adminPath = "/admin/v1/customer-service"
	const publicPath = "/api/v1/customer-service"
	const enable = `{"version":0,"enabled":true,"service_entry":"4001234567"}`
	f.call(t, "PUT", rulesPath+"/orders_enabled", `{"version":0,"value":false}`, 200, nil)
	f.call(t, "PUT", adminPath, `{"version":0,"enabled":true,"service_entry":"javascript:alert(1)"}`, 400, nil)
	f.call(t, "PUT", adminPath, `{"version":0,"enabled":true,"service_entry":"4001234567","token":"x"}`, 400, nil)
	f.call(t, "PUT", adminPath, enable, 200, nil)
	f.call(t, "PUT", adminPath, enable, 409, nil)
	var pub map[string]any
	f.call(t, "GET", publicPath, "", 200, &pub)
	if len(pub) != 2 || pub["enabled"] != true || pub["service_entry"] != "4001234567" {
		t.Fatalf("public: %v", pub)
	}
	f.call(t, "PUT", adminPath, `{"version":1,"enabled":false,"service_entry":"wechat:helpdesk"}`, 200, nil)
	f.call(t, "GET", publicPath+"?version=1", "", 200, &pub)
	if pub["enabled"] != false || pub["service_entry"] != "" {
		t.Fatalf("disabled contact disclosed: %v", pub)
	}
	var prev ServiceView
	f.call(t, "GET", adminPath+"?version=1", "", 200, &prev)
	if prev.Version != 1 || !prev.Enabled || prev.ApproverID != 7 {
		t.Fatalf("prior service: %+v", prev)
	}
	if r, err := Current(f.db); err != nil || r.Version != 1 || r.OrdersEnabled {
		t.Fatalf("service affected orders: %+v %v", r, err)
	}
}
