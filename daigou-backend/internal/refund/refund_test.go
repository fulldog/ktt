package refund

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/fulldog/ktt/daigou-backend/internal/admin"
	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/marketing"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/settings"
	"github.com/fulldog/ktt/daigou-backend/internal/trade"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

type fakeChannel struct {
	mu           sync.Mutex
	enabled      bool
	payReq       wxpay.PrepayRequest
	payResult    wxpay.Payment
	refundStatus string
	refundTime   time.Time
	refundErr    error
	queryErr     error
	notifyErr    error
	notifyOutNo  string
	refundCalls  int
	queryCalls   int
	refundIDSeq  int
	refundIDs    map[string]string
	bills        map[string]wxpay.TradeBill
	billCalls    map[string]int
}

func newFakeChannel(now time.Time) *fakeChannel {
	return &fakeChannel{
		enabled:      true,
		payResult:    wxpay.Payment{AppID: "wx1234567890abcdef", MchID: "1900000109", Currency: "CNY", State: "SUCCESS", TransactionID: "4200000001", SuccessTime: now},
		refundStatus: "PROCESSING",
		refundTime:   now,
		refundIDs:    map[string]string{},
		bills:        map[string]wxpay.TradeBill{},
		billCalls:    map[string]int{},
	}
}

func (c *fakeChannel) Enabled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.enabled
}

func (c *fakeChannel) Prepay(_ context.Context, r wxpay.PrepayRequest) (wxpay.JSAPIParams, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.payReq = r
	c.payResult.Order = r.Order
	return wxpay.JSAPIParams{Package: "prepay_id=test"}, nil
}

func (c *fakeChannel) QueryOrder(_ context.Context, o wxpay.Order) (wxpay.Payment, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	res := c.payResult
	res.Order = o
	return res, nil
}

func (c *fakeChannel) CloseOrder(context.Context, string) error { return nil }

func (c *fakeChannel) PaymentNotify(ctx context.Context, _ *http.Request, lookup wxpay.OrderLookup) (wxpay.Payment, error) {
	c.mu.Lock()
	no := c.payReq.OutTradeNo
	res := c.payResult
	c.mu.Unlock()
	o, err := lookup(ctx, no)
	if err != nil {
		return wxpay.Payment{}, err
	}
	res.Order = o
	return res, nil
}

func (c *fakeChannel) idFor(outRefundNo string) string {
	if id, ok := c.refundIDs[outRefundNo]; ok {
		return id
	}
	c.refundIDSeq++
	id := fmt.Sprintf("503000000%d", c.refundIDSeq)
	c.refundIDs[outRefundNo] = id
	return id
}

func (c *fakeChannel) Refund(_ context.Context, r wxpay.RefundRequest) (wxpay.Refund, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refundCalls++
	if c.refundErr != nil {
		return wxpay.Refund{}, c.refundErr
	}
	r.RefundID = c.idFor(r.OutRefundNo)
	c.notifyOutNo = r.OutRefundNo
	return wxpay.Refund{
		RefundRequest: r,
		Status:        c.refundStatus,
		Channel:       "ORIGINAL",
		SuccessTime:   c.refundTime,
	}, nil
}

func (c *fakeChannel) QueryRefund(_ context.Context, r wxpay.RefundRequest) (wxpay.Refund, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queryCalls++
	if c.queryErr != nil {
		return wxpay.Refund{}, c.queryErr
	}
	if r.RefundID == "" {
		r.RefundID = c.idFor(r.OutRefundNo)
	}
	return wxpay.Refund{
		RefundRequest: r,
		Status:        c.refundStatus,
		Channel:       "ORIGINAL",
		SuccessTime:   c.refundTime,
	}, nil
}

func (c *fakeChannel) RefundNotify(ctx context.Context, req *http.Request, lookup wxpay.RefundLookup) (wxpay.Refund, error) {
	c.mu.Lock()
	errOverride := c.notifyErr
	no := req.Header.Get("X-Out-Refund-No")
	if no == "" {
		no = c.notifyOutNo
	}
	status := c.refundStatus
	when := c.refundTime
	c.mu.Unlock()
	if errOverride != nil {
		return wxpay.Refund{}, errOverride
	}
	r, err := lookup(ctx, no)
	if err != nil {
		return wxpay.Refund{}, err
	}
	c.mu.Lock()
	if r.RefundID == "" {
		r.RefundID = c.idFor(r.OutRefundNo)
	}
	c.mu.Unlock()
	return wxpay.Refund{
		RefundRequest: r,
		Status:        status,
		Channel:       "ORIGINAL",
		SuccessTime:   when,
		NotifyID:      "notify-1",
	}, nil
}

func (c *fakeChannel) DownloadTradeBill(_ context.Context, date string) (wxpay.TradeBill, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.billCalls[date]++
	b, ok := c.bills[date]
	if !ok {
		return wxpay.TradeBill{}, wxpay.ErrBill
	}
	return b, nil
}

func (c *fakeChannel) setBill(date, csvBody string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	sum := sha256.Sum256([]byte(csvBody))
	c.bills[date] = wxpay.TradeBill{
		Date:      date,
		HashType:  "SHA256",
		HashValue: fmt.Sprintf("%x", sum),
		Data:      []byte(csvBody),
	}
}

type fixture struct {
	db     *gorm.DB
	engine *gin.Engine
	now    time.Time
	ch     *fakeChannel
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) *fixture {
	t.Helper()
	now := time.Date(2030, 1, 1, 2, 0, 0, 0, time.UTC) // 2030-01-01 10:00:00+08:00
	f := &fixture{now: now, ch: newFakeChannel(now)}
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "test.db")+"?_pragma=busy_timeout(15000)&_pragma=journal_mode(WAL)"),
		&gorm.Config{NowFunc: func() time.Time { return f.now }, Logger: logger.Default.LogMode(logger.Silent)})
	must(t, err)
	f.db = db
	pool, err := db.DB()
	must(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { must(t, pool.Close()) })

	for _, models := range [][]any{
		foundation.Models(), admin.Models(), group.Models(), variant.Models(),
		marketing.Models(), notify.Models(), settings.Models(), trade.Models(), Models(),
		{&member.User{}, &catalog.Zone{}, &catalog.Product{}, &pickup.Point{}},
	} {
		must(t, db.AutoMigrate(models...))
	}

	// Seed roles & admins:
	// 1: admin (cross-point)
	// 2: ops_finance (ends with finance, cross-point, no point assigned)
	// 3: operator (point 1 assigned)
	// 4: operator (no point assigned -> forbidden)
	must(t, db.Exec(`INSERT INTO t_role(id,code,name,created_at,updated_at) VALUES
		(1,'admin','超级管理员',?,?),
		(2,'ops_finance','财务对账员',?,?),
		(3,'operator','点位运营',?,?)`, now, now, now, now, now, now).Error)
	must(t, db.Exec(`INSERT INTO t_admin(id,username,password_hash,role_id,pickup_point_id,point_assigned,enabled,session_version,created_at,updated_at) VALUES
		(1,'root','x',1,0,0,1,0,?,?),
		(2,'fin','x',2,0,0,1,0,?,?),
		(3,'op1','x',3,1,1,1,0,?,?),
		(4,'op_none','x',3,0,0,1,0,?,?)`, now, now, now, now, now, now, now, now).Error)

	for _, v := range []any{
		&member.User{ID: 1, OpenID: "open1"},
		&member.User{ID: 2, OpenID: "open2"},
		&member.User{ID: 10, OpenID: "leader10", IsLeader: true},
		&catalog.Zone{ID: 1, Enabled: true},
		&catalog.Product{ID: 1, ZoneID: 1, Name: "商品A", Published: true},
		&catalog.Product{ID: 2, ZoneID: 1, Name: "商品B", Published: true},
		&catalog.Product{ID: 3, ZoneID: 1, Name: "商品C", Published: true},
		&pickup.Point{ID: 1, Enabled: true, Name: "西店", Phone: "123456", Address: "西街"},
		&pickup.Point{ID: 2, Enabled: true, Name: "东店", Phone: "654321", Address: "东街"},
		&group.LeaderScope{UserID: 10, ProductID: 1, PickupPointID: 1, Enabled: true},
		&group.LeaderScope{UserID: 10, ProductID: 2, PickupPointID: 1, Enabled: true},
		&group.LeaderScope{UserID: 10, ProductID: 3, PickupPointID: 1, Enabled: true},
		&group.LeaderScope{UserID: 10, ProductID: 1, PickupPointID: 2, Enabled: true},
		&group.LeaderScope{UserID: 10, ProductID: 2, PickupPointID: 2, Enabled: true},
		&group.LeaderScope{UserID: 10, ProductID: 3, PickupPointID: 2, Enabled: true},
		&group.Group{
			ID: 1, Title: "测试团1", ZoneID: 1, LeaderID: 10, Version: 1, Status: "open", Decision: "pending", MinQuantity: 1,
			PickupPointIDs: []uint64{1, 2}, CutoffAt: now.Add(2 * time.Hour), PickupStart: now.Add(3 * time.Hour), PickupEnd: now.Add(5 * time.Hour),
		},
		&variant.SKU{SKUView: variant.SKUView{ID: 1, ProductID: 1, SpecKey: "|1:1|", PriceCents: 2000, Available: 50}, Active: true},
		&variant.SKU{SKUView: variant.SKUView{ID: 2, ProductID: 2, SpecKey: "|2:1|", PriceCents: 3000, Available: 50}, Active: true},
		&variant.SKU{SKUView: variant.SKUView{ID: 3, ProductID: 3, SpecKey: "|3:1|", PriceCents: 100, Available: 50}, Active: true},
		&group.Item{GroupID: 1, SKUID: 1, ProductID: 1, PriceCents: 2000, LimitQty: 50},
		&group.Item{GroupID: 1, SKUID: 2, ProductID: 2, PriceCents: 3000, LimitQty: 50},
		&group.Item{GroupID: 1, SKUID: 3, ProductID: 3, PriceCents: 100, LimitQty: 50},
	} {
		must(t, db.Create(v).Error)
	}

	gin.SetMode(gin.TestMode)
	f.engine = gin.New()
	mountRoutes := func(routes []endpoint.Route) {
		for _, r := range routes {
			r := r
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
	}
	refundRoutes := Routes(f.ch)
	if len(refundRoutes) != 9 || len(Models()) != 4 {
		t.Fatalf("unexpected route/model count: %d / %d", len(refundRoutes), len(Models()))
	}
	mountRoutes(trade.Routes(f.ch))
	mountRoutes(marketing.Routes())
	mountRoutes(settings.Routes())
	mountRoutes(refundRoutes)
	f.engine.POST("/pay/wechat/notify", trade.Callback(db, f.ch))
	f.engine.POST("/pay/wechat/refund-notify", Callback(db, f.ch))
	return f
}

func (f *fixture) enableMarketing(t *testing.T) {
	t.Helper()
	f.expect(t, 1, "PUT", "/admin/v1/system-configs/marketing_enabled", `{"version":0,"value":true}`, "", 200)
}

func (f *fixture) req(uid int, method, path, body, idem string, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-ID", strconv.Itoa(uid))
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, req)
	return w
}

func (f *fixture) expect(t *testing.T, uid int, method, path, body, idem string, status int, headers ...string) string {
	t.Helper()
	w := f.req(uid, method, path, body, idem, headers...)
	if w.Code != status {
		t.Fatalf("%s %s: got %d want %d body=%s", method, path, w.Code, status, w.Body.String())
	}
	return w.Body.String()
}

func (f *fixture) createPaidOrder(t *testing.T, uid int, cartJSON, idem, txID string) (uint64, []trade.Item) {
	t.Helper()
	raw := f.expect(t, uid, "POST", "/api/v1/orders/preview", cartJSON, "", 200)
	var prev struct {
		Data struct {
			Version string `json:"quote_version"`
			Cents   int64  `json:"payable_cents"`
		} `json:"data"`
	}
	must(t, json.Unmarshal([]byte(raw), &prev))
	submit := fmt.Sprintf(`%s,"quote_version":%q,"confirmed_cents":%d}`, strings.TrimSuffix(cartJSON, "}"), prev.Data.Version, prev.Data.Cents)
	rawOrder := f.expect(t, uid, "POST", "/api/v1/orders", submit, idem, 200)
	var ord struct {
		Data struct {
			ID uint64 `json:"id"`
		} `json:"data"`
	}
	must(t, json.Unmarshal([]byte(rawOrder), &ord))
	f.ch.mu.Lock()
	f.ch.payResult.TransactionID = txID
	f.ch.payResult.SuccessTime = f.now
	f.ch.mu.Unlock()
	f.expect(t, uid, "POST", fmt.Sprintf("/api/v1/orders/%d/pay", ord.Data.ID), "", "", 200)
	f.expect(t, 0, "POST", "/pay/wechat/notify", "", "", 204)
	var items []trade.Item
	must(t, f.db.Where("order_id = ?", ord.Data.ID).Order("sku_id").Find(&items).Error)
	return ord.Data.ID, items
}

func (f *fixture) issueAndClaimCoupon(t *testing.T, uid int, minCents, offCents int64, idem string) uint64 {
	t.Helper()
	body := fmt.Sprintf(`{"name":"满减券","enabled":true,"starts_at":%q,"ends_at":%q,"type":"cash","min_cents":%d,"off_cents":%d,"source":"claim","total":10,"per_user":1}`,
		f.now.Add(-time.Hour).In(beijing).Format(time.RFC3339),
		f.now.Add(24*time.Hour).In(beijing).Format(time.RFC3339),
		minCents, offCents)
	raw := f.expect(t, 1, "POST", "/admin/v1/coupons", body, idem+"-issue", 200)
	var c struct {
		Data struct {
			ID uint64 `json:"id"`
		} `json:"data"`
	}
	must(t, json.Unmarshal([]byte(raw), &c))
	rawClaim := f.expect(t, uid, "POST", fmt.Sprintf("/api/v1/coupons/%d/claims", c.Data.ID), `{}`, idem+"-claim", 200)
	var uc struct {
		Data struct {
			ID uint64 `json:"id"`
		} `json:"data"`
	}
	must(t, json.Unmarshal([]byte(rawClaim), &uc))
	return uc.Data.ID
}

// TestCouponSample10800_2700_8100 verifies the canonical V3 sample order:
// A*3 (2000) + B*2 (3000) = 12000 - 1200 coupon = 10800 paid.
// Refund B*1 = 2700 -> net 8100. Also verifies client amount rejection,
// failure rollback (CLOSED), ABNORMAL hold retention, and procurement gate.
func TestCouponSample10800_2700_8100(t *testing.T) {
	f := setup(t)
	f.enableMarketing(t)
	ucID := f.issueAndClaimCoupon(t, 1, 10000, 1200, "sample")

	cart := fmt.Sprintf(`{"group_id":1,"pickup_point_id":1,"user_coupon_id":%d,"items":[{"sku_id":1,"quantity":3},{"sku_id":2,"quantity":2}]}`, ucID)
	orderID, items := f.createPaidOrder(t, 1, cart, "ord-10800", "4200010800")

	var o trade.Order
	must(t, f.db.Take(&o, orderID).Error)
	if o.PaidCents != 10800 || o.DiscountCents != 1200 || !o.MarketingEnabled {
		t.Fatalf("unexpected order: %+v", o)
	}
	itemB := items[1] // sku_id 2

	// Client-supplied amount must be rejected (400).
	f.expect(t, 1, "POST", fmt.Sprintf("/api/v1/orders/%d/refunds", orderID),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"amount_cents":2700}`, itemB.ID), "bad-amt", 400)

	// C36 apply refund for B*1 -> backend computes 2700.
	raw := f.expect(t, 1, "POST", fmt.Sprintf("/api/v1/orders/%d/refunds", orderID),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"reason":"缺货一件"}`, itemB.ID), "rf-fail-1", 200)
	var r1 struct {
		Data RefundView `json:"data"`
	}
	must(t, json.Unmarshal([]byte(raw), &r1))
	if r1.Data.AmountCents != 2700 || r1.Data.Status != StatusPending {
		t.Fatalf("unexpected refund: %+v", r1.Data)
	}
	// Idempotent replay returns same refund; different payload returns 409.
	f.expect(t, 1, "POST", fmt.Sprintf("/api/v1/orders/%d/refunds", orderID),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"reason":"缺货一件"}`, itemB.ID), "rf-fail-1", 200)
	f.expect(t, 1, "POST", fmt.Sprintf("/api/v1/orders/%d/refunds", orderID),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":2}],"reason":"缺货一件"}`, itemB.ID), "rf-fail-1", 409)

	// Order is now blocked for handover/procurement.
	must(t, f.db.Take(&o, orderID).Error)
	if trade.RefundClear(o) || o.RefundingCents != 2700 {
		t.Fatalf("expected refund hold: %+v", o)
	}

	// Simulate channel CLOSED failure -> releases holds without touching stock/marketing.
	f.ch.refundStatus = "CLOSED"
	f.expect(t, 1, "POST", fmt.Sprintf("/admin/v1/refunds/%d/review", r1.Data.ID), `{"action":"approve"}`, "", 200)
	must(t, f.db.Take(&o, orderID).Error)
	if !trade.RefundClear(o) || o.RefundingCents != 0 || o.RefundedCents != 0 || o.RefundStatus != trade.RefundNone {
		t.Fatalf("expected hold release after CLOSED: %+v", o)
	}

	// Re-apply via A57 with adjustment_no, approve -> PROCESSING -> CB02 SUCCESS.
	raw2 := f.expect(t, 1, "POST", fmt.Sprintf("/admin/v1/orders/%d/refunds", orderID),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"reason":"缺货调整","adjustment_no":"ADJ-001"}`, itemB.ID), "rf-ok-1", 200)
	var r2 struct {
		Data RefundView `json:"data"`
	}
	must(t, json.Unmarshal([]byte(raw2), &r2))
	if r2.Data.AmountCents != 2700 || len(r2.Data.Items) != 1 || r2.Data.Items[0].UnitSeqs[0] != 1 {
		t.Fatalf("unexpected refund2: %+v", r2.Data)
	}
	// Duplicate adjustment_no on same order item rejected with 409.
	f.expect(t, 1, "POST", fmt.Sprintf("/admin/v1/orders/%d/refunds", orderID),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"reason":"重复缺货","adjustment_no":"ADJ-001"}`, itemB.ID), "rf-dup-adj", 409)

	f.ch.refundStatus = "PROCESSING"
	f.expect(t, 1, "POST", fmt.Sprintf("/admin/v1/refunds/%d/review", r2.Data.ID), `{"action":"approve"}`, "", 200)

	f.ch.refundStatus = "SUCCESS"
	f.expect(t, 0, "POST", "/pay/wechat/refund-notify", "", "", 204, "X-Out-Refund-No", r2.Data.RefundNo)

	must(t, f.db.Take(&o, orderID).Error)
	if o.PaidCents != 10800 || o.RefundedCents != 2700 || o.PaidCents-o.RefundedCents != 8100 ||
		o.RefundingCents != 0 || o.RefundStatus != trade.RefundPartial || !trade.RefundClear(o) {
		t.Fatalf("unexpected order after 2700 refund: %+v", o)
	}
	// Stock restored before cutoff: SKU 2 started at 50, sold 2 -> 48, refunded 1 -> 49.
	var skuB variant.SKU
	must(t, f.db.Take(&skuB, 2).Error)
	if skuB.Available != 49 {
		t.Fatalf("expected SKU B available=49, got %d", skuB.Available)
	}

	// Verify C37 summary shows refundable_cents = 8100.
	rawSum := f.expect(t, 1, "GET", fmt.Sprintf("/api/v1/orders/%d/refunds", orderID), "", "", 200)
	var sum struct {
		Data OrderRefundSummary `json:"data"`
	}
	must(t, json.Unmarshal([]byte(rawSum), &sum))
	if sum.Data.RefundableCents != 8100 || !sum.Data.RefundClear || len(sum.Data.Refunds) != 2 {
		t.Fatalf("unexpected C37 summary: %+v", sum.Data)
	}

	// Close group and verify CheckProcurement passes when clear, and fails if ABNORMAL refund occurs.
	must(t, f.db.Model(&group.Group{}).Where("id = 1").Updates(map[string]any{"status": "closed", "decision": "pending"}).Error)
	must(t, f.db.Transaction(func(tx *gorm.DB) error {
		d, err := trade.Reevaluate(tx, 1)
		if err != nil || d != "success" {
			t.Fatalf("reevaluate: d=%s err=%v", d, err)
		}
		return trade.CheckProcurement(tx, 1)
	}))

	// Apply another refund for B's 2nd unit, simulate ABNORMAL -> holds MUST remain & block procurement.
	raw3 := f.expect(t, 1, "POST", fmt.Sprintf("/api/v1/orders/%d/refunds", orderID),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"reason":"异常测试"}`, itemB.ID), "rf-abn-1", 200)
	var r3 struct {
		Data RefundView `json:"data"`
	}
	must(t, json.Unmarshal([]byte(raw3), &r3))
	f.ch.refundStatus = "ABNORMAL"
	f.expect(t, 1, "POST", fmt.Sprintf("/admin/v1/refunds/%d/review", r3.Data.ID), `{"action":"approve"}`, "", 200)
	must(t, f.db.Take(&o, orderID).Error)
	if trade.RefundClear(o) || o.RefundStatus != StatusAbnormal || o.RefundingCents != 2700 {
		t.Fatalf("ABNORMAL must retain holds: %+v", o)
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error { return trade.CheckProcurement(tx, 1) }); !errors.Is(err, catalog.ErrConflict) {
		t.Fatalf("expected CheckProcurement conflict during ABNORMAL, got %v", err)
	}
}

// TestThreeUnits100CentsRemainder verifies 3*100 - 200 = 100 paid, refunded unit
// by unit as 33, 33, 34 = 100 with over-refund blocked and coupon returned on full refund.
func TestThreeUnits100CentsRemainder(t *testing.T) {
	f := setup(t)
	f.enableMarketing(t)
	ucID := f.issueAndClaimCoupon(t, 1, 300, 200, "rem")

	cart := fmt.Sprintf(`{"group_id":1,"pickup_point_id":1,"user_coupon_id":%d,"items":[{"sku_id":3,"quantity":3}]}`, ucID)
	orderID, items := f.createPaidOrder(t, 1, cart, "ord-100", "4200000100")
	itemC := items[0]

	var o trade.Order
	must(t, f.db.Take(&o, orderID).Error)
	if o.PaidCents != 100 {
		t.Fatalf("expected paid=100, got %d", o.PaidCents)
	}

	wantCents := []int64{33, 33, 34}
	refundIDs := make([]uint64, 0, 3)
	for i, want := range wantCents {
		raw := f.expect(t, 1, "POST", fmt.Sprintf("/api/v1/orders/%d/refunds", orderID),
			fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"reason":"退第%d件"}`, itemC.ID, i+1),
			fmt.Sprintf("rem-rf-%d", i+1), 200)
		var r struct {
			Data RefundView `json:"data"`
		}
		must(t, json.Unmarshal([]byte(raw), &r))
		if r.Data.AmountCents != want {
			t.Fatalf("unit %d: got %d cents, want %d", i+1, r.Data.AmountCents, want)
		}
		refundIDs = append(refundIDs, r.Data.ID)
	}
	// 4th unit must fail with 409 (no refundable units left while 3 are held).
	f.expect(t, 1, "POST", fmt.Sprintf("/api/v1/orders/%d/refunds", orderID),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"reason":"超退"}`, itemC.ID), "rem-rf-4", 409)

	// Approve and settle all three refunds.
	f.ch.refundStatus = "SUCCESS"
	for _, id := range refundIDs {
		f.expect(t, 1, "POST", fmt.Sprintf("/admin/v1/refunds/%d/review", id), `{"action":"approve"}`, "", 200)
	}
	must(t, f.db.Take(&o, orderID).Error)
	if o.Status != trade.Cancelled || o.RefundStatus != trade.RefundFull || o.RefundedCents != 100 || o.RefundingCents != 0 {
		t.Fatalf("expected full refund cancellation: %+v", o)
	}
	// Full refund returns unexpired coupon to available.
	var uc marketing.UserCoupon
	must(t, f.db.Take(&uc, ucID).Error)
	if uc.Status != marketing.Available {
		t.Fatalf("expected coupon returned available, got %s", uc.Status)
	}
}

// TestLatePaymentConsumedByTick verifies that a late payment written by trade
// produces a full original-route refund without calling RestoreRefund or marketing.Refund.
func TestLatePaymentConsumedByTick(t *testing.T) {
	f := setup(t)
	f.enableMarketing(t)
	ucID := f.issueAndClaimCoupon(t, 1, 1000, 100, "late")

	cart := fmt.Sprintf(`{"group_id":1,"pickup_point_id":1,"user_coupon_id":%d,"items":[{"sku_id":1,"quantity":1}]}`, ucID)
	raw := f.expect(t, 1, "POST", "/api/v1/orders/preview", cart, "", 200)
	var prev struct {
		Data struct {
			Version string `json:"quote_version"`
			Cents   int64  `json:"payable_cents"`
		} `json:"data"`
	}
	must(t, json.Unmarshal([]byte(raw), &prev))
	submit := fmt.Sprintf(`%s,"quote_version":%q,"confirmed_cents":%d}`, strings.TrimSuffix(cart, "}"), prev.Data.Version, prev.Data.Cents)
	rawOrd := f.expect(t, 1, "POST", "/api/v1/orders", submit, "late-ord", 200)
	var ord struct {
		Data struct {
			ID uint64 `json:"id"`
		} `json:"data"`
	}
	must(t, json.Unmarshal([]byte(rawOrd), &ord))
	f.expect(t, 1, "POST", fmt.Sprintf("/api/v1/orders/%d/pay", ord.Data.ID), "", "", 200)

	// Advance past cutoff so payment arrives late.
	f.now = f.now.Add(3 * time.Hour)
	f.ch.payResult.TransactionID = "4200009999"
	f.ch.payResult.SuccessTime = f.now
	f.expect(t, 0, "POST", "/pay/wechat/notify", "", "", 204)

	// Verify trade recorded late payment and LocalMessage.
	var o trade.Order
	must(t, f.db.Take(&o, ord.Data.ID).Error)
	if o.Status != trade.Cancelled || o.RefundStatus != trade.RefundLate || o.PaidCents != 1900 {
		t.Fatalf("expected late payment order: %+v", o)
	}
	var skuBefore variant.SKU
	must(t, f.db.Take(&skuBefore, 1).Error)
	var ledgerCountBefore int64
	must(t, f.db.Model(&variant.StockLedger{}).Count(&ledgerCountBefore).Error)

	// Run refund.Tick: consumes trade.EventLatePayment and refunds full 1900.
	f.ch.refundStatus = "SUCCESS"
	f.ch.refundTime = f.now
	f.ch.setBill(f.now.In(beijing).AddDate(0, 0, -1).Format(time.DateOnly), "交易时间,商户订单号\r\n")
	must(t, Tick(context.Background(), f.db, f.ch))

	must(t, f.db.Take(&o, ord.Data.ID).Error)
	if o.Status != trade.Cancelled || o.RefundStatus != trade.RefundFull || o.RefundedCents != 1900 {
		t.Fatalf("expected late refund completed: %+v", o)
	}
	var msg foundation.LocalMessage
	must(t, f.db.Where("event_type = ?", trade.EventLatePayment).Take(&msg).Error)
	if msg.Status != foundation.MessageDone {
		t.Fatalf("expected local message done, got %s", msg.Status)
	}
	// Stock & ledger MUST NOT change (RestoreRefund was NOT called).
	var skuAfter variant.SKU
	must(t, f.db.Take(&skuAfter, 1).Error)
	var ledgerCountAfter int64
	must(t, f.db.Model(&variant.StockLedger{}).Count(&ledgerCountAfter).Error)
	if skuAfter.Available != skuBefore.Available || ledgerCountAfter != ledgerCountBefore {
		t.Fatalf("late refund must not restore stock: before=%d/%d after=%d/%d",
			skuBefore.Available, ledgerCountBefore, skuAfter.Available, ledgerCountAfter)
	}
}

// TestDuplicateCallbackAndQueryIdempotent verifies concurrent CB02 callbacks
// and Tick polling settle a refund exactly once.
func TestDuplicateCallbackAndQueryIdempotent(t *testing.T) {
	f := setup(t)
	orderID, items := f.createPaidOrder(t, 1, `{"group_id":1,"pickup_point_id":1,"items":[{"sku_id":1,"quantity":2}]}`, "dup-ord", "4200008888")

	raw := f.expect(t, 1, "POST", fmt.Sprintf("/api/v1/orders/%d/refunds", orderID),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"reason":"部分退"}`, items[0].ID), "dup-rf", 200)
	var rv struct {
		Data RefundView `json:"data"`
	}
	must(t, json.Unmarshal([]byte(raw), &rv))

	f.ch.refundStatus = "PROCESSING"
	f.expect(t, 1, "POST", fmt.Sprintf("/admin/v1/refunds/%d/review", rv.Data.ID), `{"action":"approve"}`, "", 200)

	// Invalid signature returns 401.
	f.ch.notifyErr = wxpay.ErrNotify
	f.expect(t, 0, "POST", "/pay/wechat/refund-notify", "", "", 401, "X-Out-Refund-No", rv.Data.RefundNo)
	f.ch.notifyErr = nil

	// Channel reports SUCCESS; fire duplicate callbacks and Tick.
	f.ch.refundStatus = "SUCCESS"
	f.ch.refundTime = f.now
	f.ch.setBill(f.now.In(beijing).AddDate(0, 0, -1).Format(time.DateOnly), "交易时间,商户订单号\r\n")

	for range 5 {
		f.expect(t, 0, "POST", "/pay/wechat/refund-notify", "", "", 204, "X-Out-Refund-No", rv.Data.RefundNo)
	}
	f.now = f.now.Add(2 * time.Minute)
	must(t, Tick(context.Background(), f.db, f.ch))

	var o trade.Order
	must(t, f.db.Take(&o, orderID).Error)
	if o.RefundedCents != 2000 || o.RefundingCents != 0 || o.RefundStatus != trade.RefundPartial {
		t.Fatalf("duplicate callbacks settled more than once: %+v", o)
	}
	// Stock: 50 - 2 + 1 = 49.
	var sku variant.SKU
	must(t, f.db.Take(&sku, 1).Error)
	if sku.Available != 49 {
		t.Fatalf("expected SKU available=49, got %d", sku.Available)
	}
	var ledgerCount int64
	must(t, f.db.Model(&variant.StockLedger{}).Where("kind = 'refund'").Count(&ledgerCount).Error)
	if ledgerCount != 1 {
		t.Fatalf("expected exactly 1 refund stock ledger, got %d", ledgerCount)
	}
}

// TestCrossDayRefundAndIdempotentBillImport verifies Beijing business-day
// attribution (payment on Day 1, refund on Day 2), idempotent re-import,
// difference classification, and A58/A121/A122 review workflow.
func TestCrossDayRefundAndIdempotentBillImport(t *testing.T) {
	f := setup(t)
	// Payment at 2030-01-01 23:30:00+08:00 (2030-01-01 15:30:00 UTC) -> Beijing Day 2030-01-01.
	f.now = time.Date(2030, 1, 1, 15, 30, 0, 0, time.UTC)
	must(t, f.db.Model(&group.Group{}).Where("id = 1").Update("cutoff_at", f.now.Add(48*time.Hour)).Error)
	orderID, items := f.createPaidOrder(t, 1, `{"group_id":1,"pickup_point_id":1,"items":[{"sku_id":1,"quantity":2}]}`, "xday-ord", "4200007777")
	var o trade.Order
	must(t, f.db.Take(&o, orderID).Error)

	// Refund succeeds at 2030-01-02 00:30:00+08:00 (2030-01-01 16:30:00 UTC) -> Beijing Day 2030-01-02!
	f.now = time.Date(2030, 1, 1, 16, 30, 0, 0, time.UTC)
	raw := f.expect(t, 1, "POST", fmt.Sprintf("/api/v1/orders/%d/refunds", orderID),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"reason":"跨日退"}`, items[0].ID), "xday-rf", 200)
	var rv struct {
		Data RefundView `json:"data"`
	}
	must(t, json.Unmarshal([]byte(raw), &rv))
	f.ch.refundStatus = "SUCCESS"
	f.ch.refundTime = f.now
	f.expect(t, 1, "POST", fmt.Sprintf("/admin/v1/refunds/%d/review", rv.Data.ID), `{"action":"approve"}`, "", 200)
	var rf Refund
	must(t, f.db.Take(&rf, rv.Data.ID).Error)

	const header = "交易时间,微信订单号,商户订单号,交易状态,订单金额,微信退款单号,商户退款单号,退款金额,退款状态\r\n"
	day1CSV := header + fmt.Sprintf("`2030-01-01 23:30:00,`4200007777,`%s,`SUCCESS,`40.00,`0,`0,`0.00,`\r\n总交易单数,订单总金额\r\n`1,`40.00\r\n", o.OrderNo)
	day2CSV := header + fmt.Sprintf("`2030-01-02 00:30:00,`4200007777,`%s,`REFUND,`40.00,`%s,`%s,`20.00,`SUCCESS\r\n总交易单数,总退款金额\r\n`1,`20.00\r\n",
		o.OrderNo, *rf.ChannelRefundID, rf.RefundNo)

	f.ch.setBill("2030-01-01", day1CSV)
	f.ch.setBill("2030-01-02", day2CSV)

	rec1, err := Reconcile(context.Background(), f.db, f.ch, "2030-01-01")
	must(t, err)
	if rec1.Status != ReconBalanced || rec1.LocalPayCents != 4000 || rec1.LocalRefundCents != 0 || rec1.LocalNetCents != 4000 {
		t.Fatalf("day1 mismatch: %+v", rec1)
	}
	rec2, err := Reconcile(context.Background(), f.db, f.ch, "2030-01-02")
	must(t, err)
	if rec2.Status != ReconBalanced || rec2.LocalPayCents != 0 || rec2.LocalRefundCents != 2000 || rec2.LocalNetCents != -2000 {
		t.Fatalf("day2 mismatch: %+v", rec2)
	}

	// Duplicate bill import must be idempotent (same ID, same Version, no extra rows).
	rec1Again, err := Reconcile(context.Background(), f.db, f.ch, "2030-01-01")
	must(t, err)
	if rec1Again.ID != rec1.ID || rec1Again.Version != 1 {
		t.Fatalf("duplicate import mutated reconciliation: %+v vs %+v", rec1Again, rec1)
	}
	var recCount int64
	must(t, f.db.Model(&Reconciliation{}).Count(&recCount).Error)
	if recCount != 2 {
		t.Fatalf("expected 2 reconciliations, got %d", recCount)
	}

	// Day 3: channel_only + amount_mismatch -> A58, A121, A122 by finance role (ID 2).
	day3CSV := header + "`2030-01-03 10:00:00,`4200009991,`GHOST_ORDER_1,`SUCCESS,`15.00,`0,`0,`0.00,`\r\n"
	f.ch.setBill("2030-01-03", day3CSV)
	rec3, err := Reconcile(context.Background(), f.db, f.ch, "2030-01-03")
	must(t, err)
	if rec3.Status != ReconMismatch || rec3.DiffCount != 1 || rec3.OpenDiffCount != 1 {
		t.Fatalf("expected day3 mismatch: %+v", rec3)
	}

	// Finance role (ID 2, ends with "finance") can query A58 & A121 and resolve via A122.
	f.expect(t, 2, "GET", "/admin/v1/reconciliations?status=mismatch", "", "", 200)
	// Point operator (ID 3) cannot access cross-point reconciliation (403).
	f.expect(t, 3, "GET", "/admin/v1/reconciliations", "", "", 403)
	// Unassigned operator (ID 4) gets 403.
	f.expect(t, 4, "GET", "/admin/v1/reconciliations", "", "", 403)

	rawDiffs := f.expect(t, 2, "GET", fmt.Sprintf("/admin/v1/reconciliations/%d/differences", rec3.ID), "", "", 200)
	var diffPage struct {
		Data struct {
			List []ReconciliationDetail `json:"list"`
		} `json:"data"`
	}
	must(t, json.Unmarshal([]byte(rawDiffs), &diffPage))
	if len(diffPage.Data.List) != 1 || diffPage.Data.List[0].DiffType != DiffChannelOnly {
		t.Fatalf("unexpected diffs: %+v", diffPage.Data.List)
	}
	diffID := diffPage.Data.List[0].ID

	// Resolving without evidence/review_note fails (400).
	f.expect(t, 2, "PATCH", fmt.Sprintf("/admin/v1/reconciliation-differences/%d", diffID), `{"status":"resolved"}`, "", 400)
	// Assign + evidence + resolve succeeds and marks parent reconciliation resolved.
	f.expect(t, 2, "PATCH", fmt.Sprintf("/admin/v1/reconciliation-differences/%d", diffID),
		`{"assignee_id":2,"evidence":"线下核实为其他商户号误入","review_note":"财务复核结案","status":"resolved"}`, "", 200)
	must(t, f.db.Take(&rec3, rec3.ID).Error)
	if rec3.Status != ReconResolved || rec3.OpenDiffCount != 0 {
		t.Fatalf("expected reconciliation resolved: %+v", rec3)
	}
}

// TestCancelGroupAndScopes verifies A125 (freezes fulfillment, lists pending
// refunds, never auto-refunds) and point/finance RBAC scoping.
func TestCancelGroupAndScopes(t *testing.T) {
	f := setup(t)
	// Create paid order at point 1 and another at point 2.
	ord1, items1 := f.createPaidOrder(t, 1, `{"group_id":1,"pickup_point_id":1,"items":[{"sku_id":1,"quantity":1}]}`, "sc-ord-1", "4200001111")
	ord2, _ := f.createPaidOrder(t, 2, `{"group_id":1,"pickup_point_id":2,"items":[{"sku_id":1,"quantity":1}]}`, "sc-ord-2", "4200002222")

	// Close group with min_quantity=10 so it enters review (unformed).
	must(t, f.db.Model(&group.Group{}).Where("id = 1").Updates(map[string]any{"min_quantity": 10, "status": "closed", "decision": "pending"}).Error)
	must(t, f.db.Transaction(func(tx *gorm.DB) error {
		d, err := trade.Reevaluate(tx, 1)
		if err != nil || d != "review" {
			t.Fatalf("expected review, got %s err=%v", d, err)
		}
		return nil
	}))

	// Point-1 operator cannot cancel a multi-point group (403); admin can.
	f.expect(t, 3, "POST", "/admin/v1/groups/1/cancel", `{"reason":"未成团"}`, "", 403)
	rawCancel := f.expect(t, 1, "POST", "/admin/v1/groups/1/cancel", `{"reason":"未成团取消"}`, "", 200)
	var cancelRes struct {
		Data CancelGroupResult `json:"data"`
	}
	must(t, json.Unmarshal([]byte(rawCancel), &cancelRes))
	if cancelRes.Data.Group.Status != "cancelled" || len(cancelRes.Data.PendingRefundOrders) != 2 {
		t.Fatalf("unexpected A125 result: %+v", cancelRes.Data)
	}
	// Must NOT auto-create any refunds.
	var rfCount int64
	must(t, f.db.Model(&Refund{}).Count(&rfCount).Error)
	if rfCount != 0 {
		t.Fatalf("A125 must not auto-refund, got %d refunds", rfCount)
	}
	// Procurement gate is frozen.
	if err := f.db.Transaction(func(tx *gorm.DB) error { return trade.CheckProcurement(tx, 1) }); !errors.Is(err, catalog.ErrConflict) {
		t.Fatalf("expected procurement blocked on cancelled group, got %v", err)
	}

	// Point-1 operator (ID 3) can initiate refund on point-1 order, NOT point-2 order.
	f.expect(t, 3, "POST", fmt.Sprintf("/admin/v1/orders/%d/refunds", ord1),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"reason":"取消团退单"}`, items1[0].ID), "op1-rf", 200)
	var items2 []trade.Item
	must(t, f.db.Where("order_id = ?", ord2).Find(&items2).Error)
	f.expect(t, 3, "POST", fmt.Sprintf("/admin/v1/orders/%d/refunds", ord2),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"reason":"越点退单"}`, items2[0].ID), "op1-rf-p2", 404)

	// Finance role (ID 2, ends with finance) CAN initiate & list across both points.
	f.expect(t, 2, "POST", fmt.Sprintf("/admin/v1/orders/%d/refunds", ord2),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"reason":"财务跨点退单"}`, items2[0].ID), "fin-rf-p2", 200)
	rawFinList := f.expect(t, 2, "GET", "/admin/v1/refunds", "", "", 200)
	var listPage struct {
		Data struct {
			Total int64 `json:"total"`
		} `json:"data"`
	}
	must(t, json.Unmarshal([]byte(rawFinList), &listPage))
	if listPage.Data.Total != 2 {
		t.Fatalf("finance should see 2 refunds across points, got %d", listPage.Data.Total)
	}
	// Point-1 operator only sees 1 refund.
	rawOpList := f.expect(t, 3, "GET", "/admin/v1/refunds", "", "", 200)
	must(t, json.Unmarshal([]byte(rawOpList), &listPage))
	if listPage.Data.Total != 1 {
		t.Fatalf("operator should see 1 refund for point 1, got %d", listPage.Data.Total)
	}
	// Unassigned operator (ID 4) gets 403.
	f.expect(t, 4, "GET", "/admin/v1/refunds", "", "", 403)

	// Completed order must reject refund (409).
	must(t, f.db.Model(&trade.Order{}).Where("id = ?", ord1).Update("status", trade.Completed).Error)
	f.expect(t, 1, "POST", fmt.Sprintf("/api/v1/orders/%d/refunds", ord1),
		fmt.Sprintf(`{"items":[{"order_item_id":%d,"quantity":1}],"reason":"已核销"}`, items1[0].ID), "done-rf", 409)
}
