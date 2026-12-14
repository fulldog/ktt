package report

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/xuri/excelize/v2"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/fulldog/ktt/daigou-backend/internal/admin"
	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/trade"
)

type testEnv struct {
	db             *gorm.DB
	engine         *gin.Engine
	now            time.Time
	adminID        uint64
	financeID      uint64
	opsPoint1ID    uint64
	opsNoPointID   uint64
	opsDisabledPt  uint64
	noPermAdminID  uint64
	disabledAcctID uint64
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	env := &testEnv{
		now: time.Date(2030, 1, 2, 10, 0, 0, 0, beijing).UTC(),
	}
	dbPath := filepath.Join(t.TempDir(), "report.db") + "?_pragma=busy_timeout(15000)&_pragma=journal_mode(WAL)"
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{
		NowFunc: func() time.Time { return env.now },
		Logger:  logger.Default.LogMode(logger.Silent),
	})
	must(t, err)
	pool, err := db.DB()
	must(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	env.db = db

	for _, models := range [][]any{
		foundation.Models(),
		admin.Models(),
		group.Models(),
		trade.Models(),
		{&member.User{}, &pickup.Point{}},
	} {
		must(t, db.AutoMigrate(models...))
	}

	// Pickup points: 1 enabled, 2 enabled, 3 disabled.
	must(t, db.Create(&pickup.Point{ID: 1, Name: "西城自提点", Address: "西街1号", Phone: "13900000001", BusinessHours: "09:00-18:00", Enabled: true}).Error)
	must(t, db.Create(&pickup.Point{ID: 2, Name: "东城自提点", Address: "东街2号", Phone: "13900000002", BusinessHours: "09:00-18:00", Enabled: true}).Error)
	must(t, db.Create(&pickup.Point{ID: 3, Name: "停用自提点", Address: "北街3号", Phone: "13900000003", BusinessHours: "09:00-18:00", Enabled: false}).Error)
	// GORM skips zero-value bool on Create when default isn't false; enforce Enabled=false explicitly.
	must(t, db.Model(&pickup.Point{}).Where("id = ?", 3).Update("enabled", false).Error)

	// Roles & permissions.
	must(t, db.Exec("INSERT INTO t_role (id, code, name, created_at, updated_at) VALUES (1, 'admin', '管理员', ?, ?)", env.now, env.now).Error)
	must(t, db.Exec("INSERT INTO t_role (id, code, name, created_at, updated_at) VALUES (2, 'test_finance', '财务', ?, ?)", env.now, env.now).Error)
	must(t, db.Exec("INSERT INTO t_role (id, code, name, created_at, updated_at) VALUES (3, 'point_ops', '点位运营', ?, ?)", env.now, env.now).Error)
	must(t, db.Exec("INSERT INTO t_role (id, code, name, created_at, updated_at) VALUES (4, 'viewer', '无报表权限', ?, ?)", env.now, env.now).Error)

	must(t, db.Exec("INSERT INTO t_permission (id, code, name, admin_only, created_at, updated_at) VALUES (1, 'A54', '导出订单明细', 0, ?, ?)", env.now, env.now).Error)
	must(t, db.Exec("INSERT INTO t_permission (id, code, name, admin_only, created_at, updated_at) VALUES (2, 'A75', '经营指标汇总', 0, ?, ?)", env.now, env.now).Error)

	// Grant A54 & A75 to roles 1, 2, 3; role 4 has neither.
	for _, roleID := range []uint64{1, 2, 3} {
		for _, permID := range []uint64{1, 2} {
			must(t, db.Exec("INSERT INTO t_role_permission (role_id, permission_id, created_at, updated_at) VALUES (?, ?, ?, ?)", roleID, permID, env.now, env.now).Error)
		}
	}

	insertAdmin := func(id, roleID, pointID uint64, pointAssigned, enabled bool, username string) uint64 {
		must(t, db.Exec(
			"INSERT INTO t_admin (id, username, password_hash, role_id, pickup_point_id, point_assigned, enabled, session_version, created_at, updated_at) VALUES (?, ?, 'x', ?, ?, ?, ?, 0, ?, ?)",
			id, username, roleID, pointID, pointAssigned, enabled, env.now, env.now,
		).Error)
		return id
	}
	env.adminID = insertAdmin(1, 1, 0, false, true, "root")
	env.financeID = insertAdmin(2, 2, 0, false, true, "fin")
	env.opsPoint1ID = insertAdmin(3, 3, 1, true, true, "ops1")
	env.opsNoPointID = insertAdmin(4, 3, 0, false, true, "ops_nopoint")
	env.opsDisabledPt = insertAdmin(5, 3, 3, true, true, "ops_disabled_pt")
	env.noPermAdminID = insertAdmin(6, 4, 1, true, true, "viewer1")
	env.disabledAcctID = insertAdmin(7, 1, 0, false, false, "disabled_root")

	// Users with sensitive data (full phone & OpenID).
	must(t, db.Create(&member.User{ID: 101, OpenID: "openid_secret_user_101", Nickname: "张三", Phone: "13812345678"}).Error)
	must(t, db.Create(&member.User{ID: 102, OpenID: "openid_secret_user_102", Nickname: "李四", Phone: "13987654321"}).Error)
	must(t, db.Create(&member.User{ID: 103, OpenID: "openid_secret_user_103", Nickname: "王五", Phone: "12345"}).Error)

	// Setup Gin engine with endpoint.Serve.
	gin.SetMode(gin.TestMode)
	r := gin.New()
	routes := Routes()
	if len(routes) != 2 {
		t.Fatalf("expected 2 routes, got %d", len(routes))
	}
	for _, rt := range routes {
		if rt.Public || rt.Name == "" || rt.Handler == nil || rt.Code[0] != 'A' {
			t.Fatalf("invalid route: %+v", rt)
		}
		h := rt.Handler
		r.Handle(rt.Method, "/admin/v1"+rt.Path, func(c *gin.Context) {
			if raw := c.GetHeader("X-Admin-ID"); raw != "" {
				id, _ := strconv.ParseUint(raw, 10, 64)
				c.Set("admin_id", id)
			}
			endpoint.Serve(c, db, h)
		})
	}
	env.engine = r
	return env
}

func (e *testEnv) do(adminID uint64, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if adminID != 0 {
		req.Header.Set("X-Admin-ID", strconv.FormatUint(adminID, 10))
	}
	rec := httptest.NewRecorder()
	e.engine.ServeHTTP(rec, req)
	return rec
}

func (e *testEnv) seedSampleOrders(t *testing.T) {
	t.Helper()
	day1 := time.Date(2030, 1, 1, 10, 0, 0, 0, beijing).UTC()
	day1Later := time.Date(2030, 1, 1, 15, 0, 0, 0, beijing).UTC()
	day2 := time.Date(2030, 1, 2, 11, 0, 0, 0, beijing).UTC()

	// Order 1: User 101, Group 1, Point 1, PAID on Day 1, 2 SKUs (3 qty total), completed/delivered.
	// Original=5000, Discount=500, Payable=4500, Paid=4500, Refunded=1500 (partial refund on Day 2).
	o1 := trade.Order{
		ID: 1, OrderNo: "ORD203001010001", UserID: 101, GroupID: 1, PickupPointID: 1,
		Status: trade.Completed, RefundStatus: trade.RefundPartial,
		OriginalCents: 5000, DiscountCents: 500, PayableCents: 4500, PaidCents: 4500, RefundedCents: 1500,
		Snapshot:  trade.Snapshot{Title: "水果团A", Point: pickup.Point{ID: 1, Name: "西城自提点"}},
		ExpiresAt: day1.Add(15 * time.Minute), PaidAt: &day1, CompletedAt: &day2, CreatedAt: day1,
	}
	must(t, e.db.Create(&o1).Error)
	must(t, e.db.Create(&trade.Item{
		ID: 11, OrderID: 1, SKUID: 1001, ProductID: 1, ProductName: "红富士苹果", SpecKey: "|1:1|", Spec: "5斤装",
		PriceCents: 1500, DiscountCents: 200, NetCents: 2800, Quantity: 2, RefundedQty: 1, DeliveredQty: 1,
	}).Error)
	must(t, e.db.Create(&trade.Item{
		ID: 12, OrderID: 1, SKUID: 1002, ProductID: 2, ProductName: "车厘子", SpecKey: "|2:1|", Spec: "2斤装",
		PriceCents: 2000, DiscountCents: 300, NetCents: 1700, Quantity: 1, RefundedQty: 0, DeliveredQty: 1,
	}).Error)
	tx1 := "WX_TX_0001"
	must(t, e.db.Create(&trade.Payment{
		ID: 1, OrderID: 1, OutTradeNo: o1.OrderNo, OpenID: "openid_secret_user_101",
		AmountCents: 4500, Status: trade.PaymentSuccess, TransactionID: &tx1,
		Currency: "CNY", SuccessTime: &day1, NextQueryAt: day1, CreatedAt: day1,
	}).Error)

	// Order 2: Same User 101, Group 1, Point 1, READY on Day 1 (pending pickup: 3 qty).
	o2 := trade.Order{
		ID: 2, OrderNo: "ORD203001010002", UserID: 101, GroupID: 1, PickupPointID: 1,
		Status: trade.Ready, RefundStatus: trade.RefundNone,
		OriginalCents: 3000, DiscountCents: 0, PayableCents: 3000, PaidCents: 3000, RefundedCents: 0,
		Snapshot:  trade.Snapshot{Title: "水果团A", Point: pickup.Point{ID: 1, Name: "西城自提点"}},
		ExpiresAt: day1Later.Add(15 * time.Minute), PaidAt: &day1Later, CreatedAt: day1Later,
	}
	must(t, e.db.Create(&o2).Error)
	must(t, e.db.Create(&trade.Item{
		ID: 21, OrderID: 2, SKUID: 1001, ProductID: 1, ProductName: "红富士苹果", SpecKey: "|1:1|", Spec: "5斤装",
		PriceCents: 1000, DiscountCents: 0, NetCents: 3000, Quantity: 3, RefundedQty: 0, DeliveredQty: 0,
	}).Error)
	tx2 := "WX_TX_0002"
	must(t, e.db.Create(&trade.Payment{
		ID: 2, OrderID: 2, OutTradeNo: o2.OrderNo, OpenID: "openid_secret_user_101",
		AmountCents: 3000, Status: trade.PaymentSuccess, TransactionID: &tx2,
		Currency: "CNY", SuccessTime: &day1Later, NextQueryAt: day1Later, CreatedAt: day1Later,
	}).Error)

	// Order 3: User 102, Group 2, Point 2, COMPLETED on Day 2 (2 items, 3 delivered qty).
	o3 := trade.Order{
		ID: 3, OrderNo: "ORD203001020003", UserID: 102, GroupID: 2, PickupPointID: 2,
		Status: trade.Completed, RefundStatus: trade.RefundNone,
		OriginalCents: 6000, DiscountCents: 0, PayableCents: 6000, PaidCents: 6000, RefundedCents: 0,
		Snapshot:  trade.Snapshot{Title: "海鲜团B", Point: pickup.Point{ID: 2, Name: "东城自提点"}},
		ExpiresAt: day2.Add(15 * time.Minute), PaidAt: &day2, CompletedAt: &day2, CreatedAt: day2,
	}
	must(t, e.db.Create(&o3).Error)
	must(t, e.db.Create(&trade.Item{
		ID: 31, OrderID: 3, SKUID: 2001, ProductID: 3, ProductName: "大虾", SpecKey: "|3:1|", Spec: "盒装",
		PriceCents: 2000, DiscountCents: 0, NetCents: 6000, Quantity: 3, RefundedQty: 0, DeliveredQty: 3,
	}).Error)
	tx3 := "WX_TX_0003"
	must(t, e.db.Create(&trade.Payment{
		ID: 3, OrderID: 3, OutTradeNo: o3.OrderNo, OpenID: "openid_secret_user_102",
		AmountCents: 6000, Status: trade.PaymentSuccess, TransactionID: &tx3,
		Currency: "CNY", SuccessTime: &day2, NextQueryAt: day2, CreatedAt: day2,
	}).Error)

	// Order 4: Same User 101 in Group 2, Point 2, PAID on Day 2 (pending pickup: 1 qty).
	// Used to verify store-wide participant deduplication across groups.
	o4 := trade.Order{
		ID: 4, OrderNo: "ORD203001020004", UserID: 101, GroupID: 2, PickupPointID: 2,
		Status: trade.Paid, RefundStatus: trade.RefundNone,
		OriginalCents: 2000, DiscountCents: 0, PayableCents: 2000, PaidCents: 2000, RefundedCents: 0,
		Snapshot:  trade.Snapshot{Title: "海鲜团B", Point: pickup.Point{ID: 2, Name: "东城自提点"}},
		ExpiresAt: day2.Add(15 * time.Minute), PaidAt: &day2, CreatedAt: day2,
	}
	must(t, e.db.Create(&o4).Error)
	must(t, e.db.Create(&trade.Item{
		ID: 41, OrderID: 4, SKUID: 2001, ProductID: 3, ProductName: "大虾", SpecKey: "|3:1|", Spec: "盒装",
		PriceCents: 2000, DiscountCents: 0, NetCents: 2000, Quantity: 1, RefundedQty: 0, DeliveredQty: 0,
	}).Error)
	tx4 := "WX_TX_0004"
	must(t, e.db.Create(&trade.Payment{
		ID: 4, OrderID: 4, OutTradeNo: o4.OrderNo, OpenID: "openid_secret_user_101",
		AmountCents: 2000, Status: trade.PaymentSuccess, TransactionID: &tx4,
		Currency: "CNY", SuccessTime: &day2, NextQueryAt: day2, CreatedAt: day2,
	}).Error)

	// Order 5: User 103, Group 1, Point 1, paid on Day 1, FULL REFUND & CANCELLED on Day 2.
	o5 := trade.Order{
		ID: 5, OrderNo: "ORD203001010005", UserID: 103, GroupID: 1, PickupPointID: 1,
		Status: trade.Cancelled, RefundStatus: trade.RefundFull,
		OriginalCents: 1000, DiscountCents: 0, PayableCents: 1000, PaidCents: 1000, RefundedCents: 1000,
		Snapshot:  trade.Snapshot{Title: "水果团A", Point: pickup.Point{ID: 1, Name: "西城自提点"}},
		ExpiresAt: day1.Add(15 * time.Minute), PaidAt: &day1, CancelledAt: &day2, CreatedAt: day1,
	}
	must(t, e.db.Create(&o5).Error)
	must(t, e.db.Create(&trade.Item{
		ID: 51, OrderID: 5, SKUID: 1001, ProductID: 1, ProductName: "红富士苹果", SpecKey: "|1:1|", Spec: "5斤装",
		PriceCents: 1000, DiscountCents: 0, NetCents: 1000, Quantity: 1, RefundedQty: 1, DeliveredQty: 0,
	}).Error)
	tx5 := "WX_TX_0005"
	must(t, e.db.Create(&trade.Payment{
		ID: 5, OrderID: 5, OutTradeNo: o5.OrderNo, OpenID: "openid_secret_user_103",
		AmountCents: 1000, Status: trade.PaymentSuccess, TransactionID: &tx5,
		Currency: "CNY", SuccessTime: &day1, NextQueryAt: day1, CreatedAt: day1,
	}).Error)
}

func TestA54AuthorizationAndPointScope(t *testing.T) {
	env := newTestEnv(t)
	env.seedSampleOrders(t)

	for _, tc := range []struct {
		name    string
		adminID uint64
		want    int
	}{
		{"missing admin", 0, http.StatusForbidden},
		{"disabled admin", env.disabledAcctID, http.StatusForbidden},
		{"missing A54 permission", env.noPermAdminID, http.StatusForbidden},
		{"non-finance without point", env.opsNoPointID, http.StatusForbidden},
		{"non-finance with disabled point", env.opsDisabledPt, http.StatusForbidden},
		{"non-finance with enabled point", env.opsPoint1ID, http.StatusOK},
		{"finance cross-point", env.financeID, http.StatusOK},
		{"admin cross-point", env.adminID, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := env.do(tc.adminID, "/admin/v1/order-exports")
			if rec.Code != tc.want {
				t.Fatalf("got status %d, want %d; body=%s", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusForbidden {
				var resp catalog.Response
				must(t, json.Unmarshal(rec.Body.Bytes(), &resp))
				if resp.Code != 40301 {
					t.Fatalf("got code %d, want 40301", resp.Code)
				}
			}
		})
	}

	// Invalid query param must return JSON 40001, not Excel.
	rec := env.do(env.adminID, "/admin/v1/order-exports?status=bogus")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("got status %d, want 400", rec.Code)
	}
	var errResp catalog.Response
	must(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	if errResp.Code != 40001 {
		t.Fatalf("got code %d, want 40001", errResp.Code)
	}
}

func TestA54ExcelDesensitizationAndNoDoubleCount(t *testing.T) {
	env := newTestEnv(t)
	env.seedSampleOrders(t)

	// 1. Finance exports all orders across points.
	rec := env.do(env.financeID, "/admin/v1/order-exports")
	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != xlsxContentType {
		t.Fatalf("unexpected content-type: %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "order-exports-") || !strings.HasSuffix(cd, `.xlsx"`) {
		t.Fatalf("unexpected content-disposition: %q", cd)
	}

	f, err := excelize.OpenReader(bytes.NewReader(rec.Body.Bytes()))
	must(t, err)
	defer func() { _ = f.Close() }()

	detailRows, err := f.GetRows(sheetDetail)
	must(t, err)
	summaryRows, err := f.GetRows(sheetSummary)
	must(t, err)

	// 5 orders total, Order 1 has 2 items -> 6 detail rows (+1 header = 7).
	if len(detailRows) != 7 {
		t.Fatalf("expected 7 detail rows (header + 6 items), got %d", len(detailRows))
	}
	// 5 orders (+1 header = 6).
	if len(summaryRows) != 6 {
		t.Fatalf("expected 6 summary rows (header + 5 orders), got %d", len(summaryRows))
	}

	// Verify desensitization: NO full phone numbers, NO OpenIDs, NO pickup code anywhere.
	forbidden := []string{
		"13812345678",
		"13987654321",
		"13900000001",
		"13900000002",
		"openid_secret_user_101",
		"openid_secret_user_102",
		"openid_secret_user_103",
		"提货码",
		"核销码",
		"pickup_code",
	}
	for _, sheet := range []string{sheetDetail, sheetSummary} {
		rows, err := f.GetRows(sheet)
		must(t, err)
		for rIdx, row := range rows {
			for cIdx, cell := range row {
				for _, secret := range forbidden {
					if strings.Contains(cell, secret) {
						t.Fatalf("sensitive string %q leaked in sheet %s row %d col %d: %q", secret, sheet, rIdx+1, cIdx+1, cell)
					}
				}
			}
		}
	}

	// Verify masked phone and channel transaction_id are present for finance.
	var foundMasked101, foundMasked103, foundTx bool
	for _, row := range detailRows[1:] {
		if row[7] == "138****5678" {
			foundMasked101 = true
		}
		if row[7] == "****" {
			foundMasked103 = true
		}
		if row[14] == "WX_TX_0001" {
			foundTx = true
		}
	}
	if !foundMasked101 || !foundMasked103 {
		t.Fatalf("expected masked phones in export, found101=%v found103=%v", foundMasked101, foundMasked103)
	}
	if !foundTx {
		t.Fatal("expected channel transaction_id for finance role")
	}

	// Verify NO double-counting of order-level amounts in detail sheet vs summary sheet.
	// Detail columns (0-indexed): 25=原价, 26=优惠, 27=应付, 28=实付, 29=已退, 30=净额.
	sumCol := func(rows [][]string, col int) int64 {
		var total int64
		for _, r := range rows[1:] {
			if col >= len(r) || r[col] == "" {
				continue
			}
			v, err := strconv.ParseInt(r[col], 10, 64)
			if err != nil {
				t.Fatalf("parse col %d val %q: %v", col, r[col], err)
			}
			total += v
		}
		return total
	}

	// Expected totals across Orders 1..5:
	// Paid: 4500 + 3000 + 6000 + 2000 + 1000 = 16500
	// Refunded: 1500 + 0 + 0 + 0 + 1000 = 2500
	// Net: 14000
	if got := sumCol(detailRows, 28); got != 16500 {
		t.Fatalf("detail paid_cents sum = %d, want 16500 (double-counted?)", got)
	}
	if got := sumCol(detailRows, 29); got != 2500 {
		t.Fatalf("detail refunded_cents sum = %d, want 2500", got)
	}
	if got := sumCol(detailRows, 30); got != 14000 {
		t.Fatalf("detail net_cents sum = %d, want 14000", got)
	}
	// Summary sheet columns (0-indexed): 17=实付, 18=已退, 19=净额.
	if got := sumCol(summaryRows, 17); got != 16500 {
		t.Fatalf("summary paid_cents sum = %d, want 16500", got)
	}
	if got := sumCol(summaryRows, 19); got != 14000 {
		t.Fatalf("summary net_cents sum = %d, want 14000", got)
	}

	// 2. Point-scoped ops1 should only see Point 1 orders (Orders 1, 2, 5) and blank channel txID.
	recPt := env.do(env.opsPoint1ID, "/admin/v1/order-exports")
	if recPt.Code != http.StatusOK {
		t.Fatalf("ops1 got %d", recPt.Code)
	}
	fPt, err := excelize.OpenReader(bytes.NewReader(recPt.Body.Bytes()))
	must(t, err)
	defer func() { _ = fPt.Close() }()
	ptSummary, err := fPt.GetRows(sheetSummary)
	must(t, err)
	if len(ptSummary) != 4 { // header + 3 orders at Point 1
		t.Fatalf("point1 expected 4 summary rows, got %d", len(ptSummary))
	}
	ptDetail, err := fPt.GetRows(sheetDetail)
	must(t, err)
	for _, row := range ptDetail[1:] {
		if row[3] != "1" {
			t.Fatalf("point1 export leaked order from point %s", row[3])
		}
		if len(row) > 14 && row[14] != "" {
			t.Fatalf("point-scoped role should not see channel txID, got %q", row[14])
		}
	}
}

func decodeSummary(t *testing.T, rec *httptest.ResponseRecorder) Summary {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var env struct {
		Code int     `json:"code"`
		Data Summary `json:"data"`
	}
	must(t, json.Unmarshal(rec.Body.Bytes(), &env))
	if env.Code != 0 {
		t.Fatalf("code=%d body=%s", env.Code, rec.Body.String())
	}
	return env.Data
}

func TestA75MissingOptionalTablesReturnZero(t *testing.T) {
	env := newTestEnv(t)
	env.seedSampleOrders(t)

	// t_refund, t_verification, t_reconciliation_detail do NOT exist yet.
	// Even though t_order has refunded_cents=2500 and completed orders, A75 MUST
	// return 0 for refund/verification/reconciliation metrics rather than faking them.
	s := decodeSummary(t, env.do(env.adminID, "/admin/v1/dashboard/summary"))
	if s.PaidOrders != 5 {
		t.Fatalf("PaidOrders=%d, want 5", s.PaidOrders)
	}
	if s.PaidCents != 16500 {
		t.Fatalf("PaidCents=%d, want 16500", s.PaidCents)
	}
	if s.RefundedCents != 0 || s.RefundCount != 0 {
		t.Fatalf("expected 0 refunds when t_refund missing, got cents=%d count=%d", s.RefundedCents, s.RefundCount)
	}
	if s.NetCents != 16500 {
		t.Fatalf("NetCents=%d, want 16500", s.NetCents)
	}
	if s.VerifiedOrders != 0 || s.VerifiedQuantity != 0 {
		t.Fatalf("expected 0 verifications when t_verification missing, got orders=%d qty=%d", s.VerifiedOrders, s.VerifiedQuantity)
	}
	if s.ReconciliationOpenCount != 0 {
		t.Fatalf("expected 0 reconciliation_open_count when table missing, got %d", s.ReconciliationOpenCount)
	}
	// Effective participants store-wide: User 101 (Orders 1, 2, 4 across 2 groups) + User 102 (Order 3) = 2.
	// User 103 (Order 5) is cancelled/full-refund so excluded.
	if s.Participants != 2 {
		t.Fatalf("Participants=%d, want 2 (deduplicated across orders & groups)", s.Participants)
	}
	// Pending pickup (point-in-time): Order 2 (ready, 3 qty) + Order 4 (paid, 1 qty) = 2 orders, 4 qty.
	if s.PendingPickupOrders != 2 || s.PendingPickupQuantity != 4 {
		t.Fatalf("PendingPickup orders=%d qty=%d, want 2 and 4", s.PendingPickupOrders, s.PendingPickupQuantity)
	}
}

func TestA75CrossDayRefundVerificationAndDedup(t *testing.T) {
	env := newTestEnv(t)
	env.seedSampleOrders(t)

	// Create optional downstream tables matching V3 schema.
	must(t, env.db.Exec(`CREATE TABLE t_refund (
		id INTEGER PRIMARY KEY,
		order_id INTEGER NOT NULL,
		amount_cents INTEGER NOT NULL,
		status TEXT NOT NULL,
		success_time DATETIME
	)`).Error)
	must(t, env.db.Exec(`CREATE TABLE t_verification (
		id INTEGER PRIMARY KEY,
		order_id INTEGER NOT NULL,
		success_order_id INTEGER UNIQUE,
		pickup_point_id INTEGER NOT NULL,
		verified_at DATETIME NOT NULL
	)`).Error)
	must(t, env.db.Exec(`CREATE TABLE t_reconciliation_detail (
		id INTEGER PRIMARY KEY,
		status TEXT NOT NULL,
		created_at DATETIME NOT NULL
	)`).Error)

	day2Refund1 := time.Date(2030, 1, 2, 9, 0, 0, 0, beijing).UTC()
	day2Refund2 := time.Date(2030, 1, 2, 12, 0, 0, 0, beijing).UTC()
	day2Verify1 := time.Date(2030, 1, 2, 14, 0, 0, 0, beijing).UTC()
	day2Verify2 := time.Date(2030, 1, 2, 16, 0, 0, 0, beijing).UTC()

	// Cross-day refunds: Orders 1 & 5 were paid on Day 1, refunded on Day 2!
	must(t, env.db.Exec("INSERT INTO t_refund (id, order_id, amount_cents, status, success_time) VALUES (1, 1, 1500, 'success', ?)", day2Refund1).Error)
	must(t, env.db.Exec("INSERT INTO t_refund (id, order_id, amount_cents, status, success_time) VALUES (2, 5, 1000, 'success', ?)", day2Refund2).Error)
	// Processing refund (not succeeded yet) must NOT be counted.
	must(t, env.db.Exec("INSERT INTO t_refund (id, order_id, amount_cents, status, success_time) VALUES (3, 2, 500, 'processing', NULL)").Error)

	// Verifications:
	// Order 1 (2 delivered qty across 2 SKUs) verified on Day 2;
	// Order 3 (3 delivered qty) verified on Day 2;
	// Failed verification attempt (success_order_id IS NULL) must NOT be counted.
	must(t, env.db.Exec("INSERT INTO t_verification (id, order_id, success_order_id, pickup_point_id, verified_at) VALUES (1, 1, 1, 1, ?)", day2Verify1).Error)
	must(t, env.db.Exec("INSERT INTO t_verification (id, order_id, success_order_id, pickup_point_id, verified_at) VALUES (2, 3, 3, 2, ?)", day2Verify2).Error)
	must(t, env.db.Exec("INSERT INTO t_verification (id, order_id, success_order_id, pickup_point_id, verified_at) VALUES (3, 2, NULL, 1, ?)", day2Verify2).Error)

	// Reconciliation details: 1 open, 1 resolved.
	must(t, env.db.Exec("INSERT INTO t_reconciliation_detail (id, status, created_at) VALUES (1, 'open', ?)", day2Verify1).Error)
	must(t, env.db.Exec("INSERT INTO t_reconciliation_detail (id, status, created_at) VALUES (2, 'resolved', ?)", day2Verify1).Error)

	qDay1 := url.Values{
		"from": {"2030-01-01T00:00:00+08:00"},
		"to":   {"2030-01-02T00:00:00+08:00"},
	}.Encode()
	qDay2 := url.Values{
		"from": {"2030-01-02T00:00:00+08:00"},
		"to":   {"2030-01-03T00:00:00+08:00"},
	}.Encode()

	// Day 1: Orders 1 (4500), 2 (3000), 5 (1000) paid -> 8500 paid, 0 refunded (refunds happened Day 2!).
	s1 := decodeSummary(t, env.do(env.financeID, "/admin/v1/dashboard/summary?"+qDay1))
	if s1.PaidOrders != 3 || s1.PaidCents != 8500 || s1.RefundedCents != 0 || s1.NetCents != 8500 {
		t.Fatalf("Day 1 mismatch: %+v", s1)
	}
	if s1.Participants != 1 { // Only User 101 is active on Day 1 (User 103 is cancelled/full-refund).
		t.Fatalf("Day 1 Participants=%d, want 1", s1.Participants)
	}
	if s1.VerifiedOrders != 0 || s1.VerifiedQuantity != 0 {
		t.Fatalf("Day 1 verifications should be 0, got %+v", s1)
	}
	// Pending pickup is point-in-time balance even when querying Day 1!
	if s1.PendingPickupOrders != 2 || s1.PendingPickupQuantity != 4 {
		t.Fatalf("Day 1 PendingPickup should be current balance (2, 4), got (%d, %d)", s1.PendingPickupOrders, s1.PendingPickupQuantity)
	}

	// Day 2: Orders 3 (6000), 4 (2000) paid -> 8000 paid; cross-day refunds 1500+1000=2500 -> net 5500!
	// Verifications on Day 2: 2 orders (Order 1 & Order 3), 2+3=5 items delivered!
	s2 := decodeSummary(t, env.do(env.financeID, "/admin/v1/dashboard/summary?"+qDay2))
	if s2.PaidOrders != 2 || s2.PaidCents != 8000 || s2.RefundedCents != 2500 || s2.RefundCount != 2 || s2.NetCents != 5500 {
		t.Fatalf("Day 2 money mismatch: %+v", s2)
	}
	if s2.CancelledOrders != 1 || s2.FullRefundOrders != 1 {
		t.Fatalf("Day 2 cancel/full-refund mismatch: %+v", s2)
	}
	if s2.VerifiedOrders != 2 || s2.VerifiedQuantity != 5 {
		t.Fatalf("Day 2 verification mismatch: orders=%d qty=%d, want 2 and 5", s2.VerifiedOrders, s2.VerifiedQuantity)
	}
	if s2.ReconciliationOpenCount != 1 {
		t.Fatalf("Day 2 ReconciliationOpenCount=%d, want 1", s2.ReconciliationOpenCount)
	}

	// Full range totals must equal Day 1 + Day 2 (except deduplicated participants & point-in-time pending).
	sAll := decodeSummary(t, env.do(env.adminID, "/admin/v1/dashboard/summary"))
	if sAll.PaidCents != s1.PaidCents+s2.PaidCents || sAll.RefundedCents != s1.RefundedCents+s2.RefundedCents || sAll.NetCents != 14000 {
		t.Fatalf("Full range mismatch: %+v", sAll)
	}

	// Point-scoped ops1: only sees Point 1 (Orders 1, 2, 5).
	sPt1 := decodeSummary(t, env.do(env.opsPoint1ID, "/admin/v1/dashboard/summary"))
	if sPt1.PickupPointID != 1 || sPt1.PaidCents != 8500 || sPt1.RefundedCents != 2500 || sPt1.NetCents != 6000 {
		t.Fatalf("Point 1 summary mismatch: %+v", sPt1)
	}
	if sPt1.VerifiedOrders != 1 || sPt1.VerifiedQuantity != 2 {
		t.Fatalf("Point 1 verification mismatch: orders=%d qty=%d, want 1 and 2", sPt1.VerifiedOrders, sPt1.VerifiedQuantity)
	}
	if sPt1.ReconciliationOpenCount != 0 {
		t.Fatalf("Point-scoped account should not see store-wide reconciliation count, got %d", sPt1.ReconciliationOpenCount)
	}

	// Point-scoped ops1 requesting Point 2 returns empty zeroed summary.
	sPt1Other := decodeSummary(t, env.do(env.opsPoint1ID, "/admin/v1/dashboard/summary?pickup_point_id=2"))
	if sPt1Other.PaidOrders != 0 || sPt1Other.PaidCents != 0 || sPt1Other.PendingPickupOrders != 0 {
		t.Fatalf("Point 1 querying Point 2 should be zeroed: %+v", sPt1Other)
	}

	// Authorization checks for A75.
	if rec := env.do(env.noPermAdminID, "/admin/v1/dashboard/summary"); rec.Code != http.StatusForbidden {
		t.Fatalf("noPermAdminID got %d, want 403", rec.Code)
	}
	if rec := env.do(env.opsDisabledPt, "/admin/v1/dashboard/summary"); rec.Code != http.StatusForbidden {
		t.Fatalf("opsDisabledPt got %d, want 403", rec.Code)
	}
	if rec := env.do(env.adminID, "/admin/v1/dashboard/summary?from=2030-01-02T00:00:00Z&to=2030-01-01T00:00:00Z"); rec.Code != http.StatusBadRequest {
		t.Fatalf("inverted window got %d, want 400", rec.Code)
	}
}
