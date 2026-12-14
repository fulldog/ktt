package trade

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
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
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/marketing"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

type channel struct {
	request                       wxpay.PrepayRequest
	result                        wxpay.Payment
	queryErr, closeErr, prepayErr error
}

func (ch *channel) Prepay(_ context.Context, r wxpay.PrepayRequest) (wxpay.JSAPIParams, error) {
	ch.request = r
	ch.result.Order = r.Order
	return wxpay.JSAPIParams{Package: "prepay_id=sample"}, ch.prepayErr
}

func (ch *channel) QueryOrder(context.Context, wxpay.Order) (wxpay.Payment, error) {
	return ch.result, ch.queryErr
}

func (ch *channel) CloseOrder(context.Context, string) error { return ch.closeErr }

func (ch *channel) PaymentNotify(ctx context.Context, _ *http.Request, lookup wxpay.OrderLookup) (wxpay.Payment, error) {
	if _, err := lookup(ctx, ch.request.OutTradeNo); err != nil {
		return wxpay.Payment{}, err
	}
	return ch.result, nil
}

type fixture struct {
	db     *gorm.DB
	engine *gin.Engine
	now    time.Time
	ch     channel
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{now: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	f.ch.result = wxpay.Payment{AppID: "app", MchID: "mch", Currency: "CNY", State: "SUCCESS", TransactionID: "987", SuccessTime: f.now}
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "test.db")+"?_pragma=busy_timeout(15000)&_pragma=journal_mode(WAL)"),
		&gorm.Config{NowFunc: func() time.Time { return f.now }, Logger: logger.Default.LogMode(logger.Silent)})
	must(t, err)
	f.db = db
	pool, err := db.DB()
	must(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { must(t, pool.Close()) })
	for _, models := range [][]any{foundation.Models(), group.Models(), variant.Models(), marketing.Models(), notify.Models(), Models(),
		{&member.User{}, &catalog.Zone{}, &catalog.Product{}, &pickup.Point{}}} {
		must(t, db.AutoMigrate(models...))
	}
	users := make([]member.User, 101)
	for i := range users {
		users[i] = member.User{ID: uint64(i + 1), OpenID: fmt.Sprintf("open%d", i+1), IsLeader: i == 100}
	}
	must(t, db.Create(&users).Error)
	for _, v := range []any{
		&catalog.Zone{ID: 1, Enabled: true},
		&catalog.Product{ID: 1, ZoneID: 1, Name: "苹果", Published: true},
		&pickup.Point{ID: 1, Enabled: true, Name: "西店", Phone: "123456", Address: "西街"},
		&group.LeaderScope{UserID: 101, ProductID: 1, PickupPointID: 1, Enabled: true},
		&group.Group{ID: 1, Title: "水果团", ZoneID: 1, LeaderID: 101, Version: 1, Status: "open", Decision: "pending", MinQuantity: 1,
			PickupPointIDs: []uint64{1}, CutoffAt: f.now.Add(time.Hour), PickupStart: f.now.Add(2 * time.Hour), PickupEnd: f.now.Add(4 * time.Hour)},
		&variant.SKU{SKUView: variant.SKUView{ID: 1, ProductID: 1, SpecKey: "|1:1|", PriceCents: 2100, Available: 10}, Active: true},
		&group.Item{GroupID: 1, SKUID: 1, ProductID: 1, PriceCents: 2000, LimitQty: 10},
	} {
		must(t, db.Create(v).Error)
	}
	gin.SetMode(gin.TestMode)
	f.engine = gin.New()
	routes := Routes(&f.ch)
	if len(routes) != 12 || len(Models()) != 4 {
		t.Fatal("wrong registration count")
	}
	for _, r := range routes {
		if r.Public != (r.Code == "C20") || r.Name == "" {
			t.Fatal(r)
		}
		prefix := "/api/v1"
		if r.Code[0] == 'A' {
			prefix = "/admin/v1"
		}
		f.engine.Handle(r.Method, prefix+r.Path, func(c *gin.Context) {
			uid, _ := strconv.ParseUint(c.GetHeader("X-ID"), 10, 64)
			if r.Code[0] == 'A' {
				c.Set("admin_id", uid)
			} else {
				c.Set("user_id", uid)
			}
			endpoint.Serve(c, db, r.Handler)
		})
	}
	f.engine.POST("/pay/wechat/notify", Callback(db, &f.ch))
	return f
}

func (f *fixture) request(uid int, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-ID", strconv.Itoa(uid))
	req.Header.Set("Idempotency-Key", "same-key")
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, req)
	return w
}

func (f *fixture) expect(t *testing.T, uid int, method, path, body string, status int) string {
	t.Helper()
	w := f.request(uid, method, path, body)
	if w.Code != status {
		t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	return w.Body.String()
}

const cart = `{"group_id":1,"pickup_point_id":1,"items":[{"sku_id":1,"quantity":1}]}`

func (f *fixture) quote(t *testing.T, uid int, body string) string {
	t.Helper()
	raw := f.expect(t, uid, "POST", "/api/v1/orders/preview", body, 200)
	var reply struct {
		Data struct {
			Version string `json:"quote_version"`
			Cents   int64  `json:"payable_cents"`
		} `json:"data"`
	}
	must(t, json.Unmarshal([]byte(raw), &reply))
	if reply.Data.Version == "" || reply.Data.Cents <= 0 {
		t.Fatal(raw)
	}
	return fmt.Sprintf(`%s,"quote_version":%q,"confirmed_cents":%d}`, strings.TrimSuffix(body, "}"), reply.Data.Version, reply.Data.Cents)
}

func (f *fixture) stock(t *testing.T, available, frozen, sold int64) {
	t.Helper()
	var sku variant.SKU
	var gi group.Item
	must(t, f.db.Take(&sku, 1).Error)
	must(t, f.db.Take(&gi, 1).Error)
	if sku.Available != available || sku.Frozen != frozen || gi.ReservedQty != frozen || gi.SoldQty != sold {
		t.Fatalf("sku=%+v group=%+v", sku, gi)
	}
}

func (f *fixture) count(t *testing.T, m any, want int64) {
	t.Helper()
	var n int64
	must(t, f.db.Model(m).Count(&n).Error)
	if n != want {
		t.Fatalf("%T got %d want %d", m, n, want)
	}
}

func TestConcurrentReservation(t *testing.T) {
	for _, same := range []bool{false, true} {
		t.Run(fmt.Sprintf("replay=%v", same), func(t *testing.T) {
			f := setup(t)
			orders := make([]string, 100)
			for i := range orders {
				orders[i] = f.quote(t, i+1, cart)
			}
			f.stock(t, 10, 0, 0)
			f.count(t, &Order{}, 0)
			pool, err := f.db.DB()
			must(t, err)
			pool.SetMaxOpenConns(6)
			done := make(chan int, 100)
			for i := range orders {
				if same {
					i = 0
				}
				go func() { done <- f.request(i+1, "POST", "/api/v1/orders", orders[i]).Code }()
			}
			ok := 0
			for range orders {
				switch status := <-done; status {
				case 200:
					ok++
				case 409:
				default:
					t.Errorf("unexpected status %d", status)
				}
			}
			want := int64(10)
			if same {
				want = 1
				if ok != 100 {
					t.Fatal(ok)
				}
				f.expect(t, 1, "POST", "/api/v1/orders", strings.Replace(orders[0], "2000", "2001", 1), 409)
			} else if ok != 10 {
				t.Fatal(ok)
			}
			f.count(t, &Order{}, want)
			f.count(t, &Alloc{}, want)
			f.count(t, &variant.StockLedger{}, want)
			f.stock(t, 10-want, want, 0)
		})
	}
}

func (f *fixture) prepay(t *testing.T) {
	t.Helper()
	f.expect(t, 1, "POST", "/api/v1/orders", f.quote(t, 1, cart), 200)
	f.expect(t, 1, "POST", "/api/v1/orders/1/pay", "", 200)
	if f.ch.request.Total != 2000 || f.ch.request.OpenID != "open1" || f.ch.request.OutTradeNo == "" {
		t.Fatal("unbound payment")
	}
}

func TestCallbackAndQuerySettleOnce(t *testing.T) {
	f := setup(t)
	f.prepay(t)
	f.ch.result.Total++
	f.expect(t, 0, "POST", "/pay/wechat/notify", "", 500)
	f.stock(t, 9, 1, 0)
	f.ch.result.Total--
	done := make(chan int, 20)
	for range 20 {
		go func() { done <- f.request(0, "POST", "/pay/wechat/notify", "").Code }()
	}
	must(t, Tick(context.Background(), f.db, &f.ch))
	for range 20 {
		if code := <-done; code != 204 {
			t.Fatal(code)
		}
	}
	f.stock(t, 9, 0, 1)
	f.count(t, &variant.StockLedger{}, 2)
	f.count(t, &foundation.LocalMessage{}, 1)
	var o Order
	must(t, f.db.Take(&o, 1).Error)
	if o.Status != "paid" || o.PaidCents != 2000 {
		t.Fatal(o)
	}
}
