package fulfillment

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strconv"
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
)

type testEnv struct {
	db     *gorm.DB
	engine *gin.Engine
	now    time.Time
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setupEnv(t *testing.T) *testEnv {
	t.Helper()
	env := &testEnv{now: time.Date(2030, 3, 1, 10, 0, 0, 0, time.UTC)}
	db, err := gorm.Open(
		sqlite.Open(filepath.Join(t.TempDir(), "fulfillment.db")+"?_pragma=busy_timeout(15000)&_pragma=journal_mode(WAL)"),
		&gorm.Config{
			NowFunc: func() time.Time { return env.now },
			Logger:  logger.Default.LogMode(logger.Silent),
		},
	)
	must(t, err)
	env.db = db
	pool, err := db.DB()
	must(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { must(t, pool.Close()) })

	for _, models := range [][]any{
		foundation.Models(),
		admin.Models(),
		group.Models(),
		variant.Models(),
		marketing.Models(),
		notify.Models(),
		settings.Models(),
		trade.Models(),
		Models(),
		{&member.User{}, &catalog.Zone{}, &catalog.Product{}, &pickup.Point{}},
	} {
		must(t, db.AutoMigrate(models...))
	}

	// Seed roles and admins:
	// admin 1: role "admin" (all points)
	// admin 2: role "shop_finance" (all points, ends with finance)
	// admin 3: role "point_staff", point_assigned=true, pickup_point_id=1
	// admin 4: role "point_staff", point_assigned=false, pickup_point_id=1 (must be forbidden)
	must(t, db.Exec(`INSERT INTO t_role(id,code,name,created_at,updated_at) VALUES
		(1,'admin','管理员',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
		(2,'shop_finance','财务',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
		(3,'point_staff','点位员',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`).Error)
	must(t, db.Exec(`INSERT INTO t_admin(id,username,password_hash,role_id,pickup_point_id,point_assigned,enabled,session_version,created_at,updated_at) VALUES
		(1,'root','x',1,0,0,1,0,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
		(2,'fin','x',2,0,0,1,0,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
		(3,'p1','x',3,1,1,1,0,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP),
		(4,'unassigned','x',3,1,0,1,0,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`).Error)

	// Seed users, zone, products, SKUs, pickup points, leader scopes.
	for _, v := range []any{
		&member.User{ID: 1, OpenID: "buyer1"},
		&member.User{ID: 2, OpenID: "buyer2"},
		&member.User{ID: 3, OpenID: "buyer3"},
		&member.User{ID: 101, OpenID: "leader101", IsLeader: true},
		&catalog.Zone{ID: 1, Name: "水果专区", Enabled: true},
		&catalog.Product{ID: 1, ZoneID: 1, Name: "苹果A", Published: true},
		&catalog.Product{ID: 2, ZoneID: 1, Name: "樱桃B", Published: true},
		&pickup.Point{ID: 1, Name: "西店", Enabled: true, Phone: "111", Address: "西街1号"},
		&pickup.Point{ID: 2, Name: "东店", Enabled: true, Phone: "222", Address: "东街2号"},
		&variant.SKU{SKUView: variant.SKUView{ID: 1, ProductID: 1, SpecKey: "|A|", PriceCents: 2000, Available: 100}, Active: true},
		&variant.SKU{SKUView: variant.SKUView{ID: 2, ProductID: 2, SpecKey: "|B|", PriceCents: 3000, Available: 100}, Active: true},
		&group.LeaderScope{UserID: 101, ProductID: 1, PickupPointID: 1, Enabled: true},
		&group.LeaderScope{UserID: 101, ProductID: 2, PickupPointID: 1, Enabled: true},
	} {
		must(t, db.Create(v).Error)
	}

	gin.SetMode(gin.TestMode)
	env.engine = gin.New()
	for _, r := range Routes() {
		prefix := "/api/v1"
		if r.Code[0] == 'A' {
			prefix = "/admin/v1"
		}
		route := r
		env.engine.Handle(route.Method, prefix+route.Path, func(c *gin.Context) {
			id, _ := strconv.ParseUint(c.GetHeader("X-ID"), 10, 64)
			if route.Code[0] == 'A' {
				c.Set("admin_id", id)
			} else {
				c.Set("user_id", id)
			}
			endpoint.Serve(c, db, route.Handler)
		})
	}
	return env
}

type apiResp struct {
	Code    int             `json:"code"`
	Msg     string          `json:"msg"`
	Data    json.RawMessage `json:"data"`
	TraceID string          `json:"trace_id"`
}

func (e *testEnv) do(t *testing.T, method, path string, actorID uint64, body any, headers ...string) (int, apiResp) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		must(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-ID", strconv.FormatUint(actorID, 10))
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	e.engine.ServeHTTP(w, req)
	var out apiResp
	must(t, json.Unmarshal(w.Body.Bytes(), &out))
	return w.Code, out
}

func (e *testEnv) seedClosedGroup(t *testing.T, id uint64, points []uint64) group.Group {
	t.Helper()
	closedAt := e.now.Add(-time.Hour)
	g := group.Group{
		ID:             id,
		LeaderID:       101,
		ZoneID:         1,
		Title:          fmt.Sprintf("团-%d", id),
		Status:         "closed",
		Decision:       "success",
		Version:        1,
		CutoffAt:       closedAt,
		ClosedAt:       &closedAt,
		MinQuantity:    1,
		PickupStart:    e.now,
		PickupEnd:      e.now.Add(24 * time.Hour),
		PickupPointIDs: points,
		PickupNote:     "到店提货",
	}
	must(t, e.db.Create(&g).Error)
	must(t, e.db.Create(&group.Item{GroupID: id, ProductID: 1, SKUID: 1, PriceCents: 2000, LimitQty: 50, SoldQty: 10}).Error)
	must(t, e.db.Create(&group.Item{GroupID: id, ProductID: 2, SKUID: 2, PriceCents: 3000, LimitQty: 50, SoldQty: 10}).Error)
	return g
}

func (e *testEnv) seedPaidOrder(t *testing.T, id uint64, orderNo string, userID, groupID, pointID uint64, paidAt time.Time, qtyA, qtyB int64) (trade.Order, []trade.Item) {
	t.Helper()
	total := qtyA*2000 + qtyB*3000
	o := trade.Order{
		ID:            id,
		OrderNo:       orderNo,
		UserID:        userID,
		GroupID:       groupID,
		PickupPointID: pointID,
		Status:        trade.Paid,
		RefundStatus:  trade.RefundNone,
		OriginalCents: total,
		PayableCents:  total,
		PaidCents:     total,
		QuoteVersion:  "v1",
		ExpiresAt:     paidAt.Add(30 * time.Minute),
		PaidAt:        &paidAt,
	}
	must(t, e.db.Create(&o).Error)
	txID := "wx-" + orderNo
	must(t, e.db.Create(&trade.Payment{
		OrderID:       id,
		OutTradeNo:    orderNo,
		OpenID:        fmt.Sprintf("buyer%d", userID),
		AmountCents:   total,
		Status:        trade.PaymentSuccess,
		TransactionID: &txID,
		AppID:         "app",
		MchID:         "mch",
		Currency:      "CNY",
		SuccessTime:   &paidAt,
		NextQueryAt:   paidAt,
	}).Error)
	var items []trade.Item
	if qtyA > 0 {
		it := trade.Item{
			OrderID: id, SKUID: 1, ProductID: 1, ProductName: "苹果A", SpecKey: "|A|", Spec: "A",
			ListPriceCents: 2000, PriceCents: 2000, NetCents: qtyA * 2000, Quantity: qtyA,
		}
		must(t, e.db.Create(&it).Error)
		items = append(items, it)
	}
	if qtyB > 0 {
		it := trade.Item{
			OrderID: id, SKUID: 2, ProductID: 2, ProductName: "樱桃B", SpecKey: "|B|", Spec: "B",
			ListPriceCents: 3000, PriceCents: 3000, NetCents: qtyB * 3000, Quantity: qtyB,
		}
		must(t, e.db.Create(&it).Error)
		items = append(items, it)
	}
	return o, items
}

func TestRegistration(t *testing.T) {
	if got := len(Models()); got != 9 {
		t.Fatalf("expected 9 models, got %d", got)
	}
	routes := Routes()
	if len(routes) != 20 {
		t.Fatalf("expected 20 routes, got %d", len(routes))
	}
	want := map[string]bool{
		"C35": true, "C40": true, "C41": true, "C60": true, "C61": true, "C62": true,
		"A59": true, "A60": true, "A61": true, "A62": true, "A63": true, "A64": true,
		"A65": true, "A66": true, "A115": true, "A116": true, "A117": true, "A118": true,
		"A119": true, "A126": true,
	}
	for _, r := range routes {
		if r.Code == "A54" {
			t.Fatal("A54 must not be registered in fulfillment")
		}
		if !want[r.Code] {
			t.Fatalf("unexpected route %s", r.Code)
		}
		delete(want, r.Code)
		if r.Public || r.Handler == nil || r.Name == "" || len(r.Path) == 0 || r.Path[0] != '/' {
			t.Fatalf("invalid route definition: %+v", r)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing routes: %v", want)
	}
}

// TestNoCouponSampleOrder verifies the V3 baseline sample order end-to-end:
// Paid 12000 cents (A x 3 @ 2000, B x 2 @ 3000), batch 1 (A x 2, B x 1),
// batch 2 (A x 1, short B x 1), shortage report & confirmation, refund
// in-flight blocking handover, refund failure keeping exception, refund
// success (3000 cents -> net 9000 cents), pickup code & preview, single
// handover of 4 items and 1 verification.
func TestNoCouponSampleOrder(t *testing.T) {
	env := setupEnv(t)
	g := env.seedClosedGroup(t, 1, []uint64{1})
	o, items := env.seedPaidOrder(t, 10, "ORD-SAMPLE-01", 1, g.ID, 1, env.now.Add(-2*time.Hour), 3, 2)
	itemB := items[1]

	// 1. Snapshot via Tick (calls trade.CheckProcurement internally).
	must(t, Tick(context.Background(), env.db))
	// Repeating Tick/GeneratePurchasePlans keeps only 1 version.
	must(t, env.db.Transaction(func(tx *gorm.DB) error {
		plans, err := GeneratePurchasePlans(tx, g.ID)
		if err != nil {
			return err
		}
		if len(plans) != 1 || plans[0].Version != 1 {
			t.Fatalf("expected single v1 plan, got %+v", plans)
		}
		return nil
	}))

	// 2. Leader C60 views plans and C62 confirms version (wrong version 409, right version 200).
	code, resp := env.do(t, "GET", "/api/v1/leader/groups/1/purchase-plans", 101, nil)
	if code != 200 {
		t.Fatalf("C60 failed: %d %+v", code, resp)
	}
	var plans []PlanDetail
	must(t, json.Unmarshal(resp.Data, &plans))
	if len(plans) != 1 || len(plans[0].Summary) != 2 || plans[0].Summary[0].OriginalQty != 3 || plans[0].Summary[1].OriginalQty != 2 {
		t.Fatalf("unexpected plan summary: %+v", plans)
	}
	planID := plans[0].ID

	code, _ = env.do(t, "POST", fmt.Sprintf("/api/v1/leader/purchase-plans/%d/confirm", planID), 101, map[string]any{"version": 2})
	if code != 409 {
		t.Fatalf("expected 409 for stale version, got %d", code)
	}
	code, _ = env.do(t, "POST", fmt.Sprintf("/api/v1/leader/purchase-plans/%d/confirm", planID), 101, map[string]any{"version": 1})
	if code != 200 {
		t.Fatalf("C62 confirm failed: %d", code)
	}

	// 3. Batch 1: A x 2, B x 1 (total 3 allocated, order not ready yet).
	code, _ = env.do(t, "POST", "/admin/v1/arrivals", 3, map[string]any{
		"group_id": 1, "pickup_point_id": 1, "batch_no": "B001",
		"items": []map[string]any{
			{"sku_id": 1, "received_qty": 2},
			{"sku_id": 2, "received_qty": 1},
		},
	}, "Idempotency-Key", "arr-b001")
	if code != 200 {
		t.Fatalf("batch 1 failed: %d", code)
	}
	// Not ready: C35 must reject, A126 preview must report ineligible without mutating state.
	code, _ = env.do(t, "GET", "/api/v1/orders/10/pickup-code", 1, nil)
	if code != 409 {
		t.Fatalf("expected 409 for unready pickup code, got %d", code)
	}
	code, resp = env.do(t, "POST", "/admin/v1/verifications/preview", 3, map[string]any{"order_no": o.OrderNo})
	if code != 200 {
		t.Fatalf("A126 failed: %d", code)
	}
	var prev PreviewResponse
	must(t, json.Unmarshal(resp.Data, &prev))
	if prev.Eligible || len(prev.BlockReasons) == 0 {
		t.Fatalf("expected ineligible preview after batch 1, got %+v", prev)
	}

	// 4. Batch 2: A x 1 (total 4 allocated, short B x 1).
	code, _ = env.do(t, "POST", "/admin/v1/arrivals", 3, map[string]any{
		"group_id": 1, "pickup_point_id": 1, "batch_no": "B002",
		"items": []map[string]any{
			{"sku_id": 1, "received_qty": 1},
		},
	})
	if code != 200 {
		t.Fatalf("batch 2 failed: %d", code)
	}

	// 5. Leader reports shortage B x 1 (C61) — must NOT change order refund/paid amounts.
	code, resp = env.do(t, "POST", fmt.Sprintf("/api/v1/leader/purchase-plans/%d/shortages", planID), 101, map[string]any{
		"sku_id": 2, "shortage_qty": 1, "reason": "市场缺货1件",
	})
	if code != 200 {
		t.Fatalf("C61 failed: %d %+v", code, resp)
	}
	var report PurchaseAdjustment
	must(t, json.Unmarshal(resp.Data, &report))
	var ordCheck trade.Order
	must(t, env.db.Take(&ordCheck, o.ID).Error)
	if ordCheck.RefundedCents != 0 || ordCheck.RefundingCents != 0 || ordCheck.RefundStatus != trade.RefundNone {
		t.Fatalf("leader shortage report must not directly refund: %+v", ordCheck)
	}

	// 6. Admin confirms shortage B x 1 via A117; duplicate adjustment for same unit_seq must fail 409.
	code, resp = env.do(t, "POST", fmt.Sprintf("/admin/v1/purchase-plans/%d/adjustments", planID), 3, map[string]any{
		"order_item_id": itemB.ID, "report_id": report.ID, "unit_seq": 2,
		"kind": AdjShortage, "delta_qty": -1, "event_no": "short-b-2", "reason": "确认缺货",
	})
	if code != 200 {
		t.Fatalf("A117 failed: %d %+v", code, resp)
	}
	code, _ = env.do(t, "POST", fmt.Sprintf("/admin/v1/purchase-plans/%d/adjustments", planID), 3, map[string]any{
		"order_item_id": itemB.ID, "unit_seq": 2,
		"kind": AdjShortage, "delta_qty": -1, "event_no": "short-b-2-dup", "reason": "重复调整",
	})
	if code != 409 {
		t.Fatalf("expected 409 for duplicate unit shortage adjustment, got %d", code)
	}

	// 7. Refund in-flight blocks pickup & handover.
	must(t, env.db.Model(&trade.Order{}).Where("id = ?", o.ID).Updates(map[string]any{
		"refund_status": "processing", "refunding_cents": 3000,
	}).Error)
	must(t, env.db.Model(&trade.Item{}).Where("id = ?", itemB.ID).Update("refunding_qty", 1).Error)

	code, _ = env.do(t, "GET", "/api/v1/orders/10/pickup-code", 1, nil)
	if code != 409 {
		t.Fatalf("expected 409 while refund in-flight, got %d", code)
	}
	code, _ = env.do(t, "POST", "/admin/v1/verifications/direct", 3, map[string]any{
		"order_id": o.ID, "evidence": "核对单号", "reason": "测试退款互斥",
	})
	if code != 409 {
		t.Fatalf("expected 409 for handover during in-flight refund, got %d", code)
	}

	// 8. Refund succeeds (3000 cents refunded, net 9000 cents) -> settle adjustment + refresh readiness.
	must(t, env.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&trade.Order{}).Where("id = ?", o.ID).Updates(map[string]any{
			"refund_status": trade.RefundPartial, "refunding_cents": 0, "refunded_cents": 3000,
		}).Error; err != nil {
			return err
		}
		if err := tx.Model(&trade.Item{}).Where("id = ?", itemB.ID).Updates(map[string]any{
			"refunding_qty": 0, "refunded_qty": 1,
		}).Error; err != nil {
			return err
		}
		if err := SettleShortageAdjustment(tx, "short-b-2", "RF-001", 9001); err != nil {
			return err
		}
		return RefreshOrderReadiness(tx, o.ID)
	}))

	// Verify A116 still preserves original snapshot of 5 and required qty of 4 (not deducted twice).
	code, resp = env.do(t, "GET", fmt.Sprintf("/admin/v1/purchase-plans/%d", planID), 3, nil)
	if code != 200 {
		t.Fatalf("A116 failed: %d", code)
	}
	var pd PlanDetail
	must(t, json.Unmarshal(resp.Data, &pd))
	if pd.Summary[0].OriginalQty+pd.Summary[1].OriginalQty != 5 || pd.Summary[0].RequiredQty+pd.Summary[1].RequiredQty != 4 {
		t.Fatalf("snapshot/required mismatch: %+v", pd.Summary)
	}

	// Verify order is ready, group is ready, and notify.Arrival was enqueued.
	must(t, env.db.Take(&ordCheck, o.ID).Error)
	if ordCheck.Status != trade.Ready {
		t.Fatalf("expected order ready, got %s", ordCheck.Status)
	}
	var gCheck group.Group
	must(t, env.db.Take(&gCheck, g.ID).Error)
	if gCheck.Status != "ready" {
		t.Fatalf("expected group ready, got %s", gCheck.Status)
	}
	var arrivalMsgs int64
	must(t, env.db.Model(&foundation.LocalMessage{}).Where("business_ref = ?", fmt.Sprintf("arrival:%d", o.ID)).Count(&arrivalMsgs).Error)
	if arrivalMsgs != 1 {
		t.Fatalf("expected 1 arrival notification enqueued, got %d", arrivalMsgs)
	}

	// 9. C35 gets pickup code; refresh replaces same row (one code per order).
	code, resp = env.do(t, "GET", "/api/v1/orders/10/pickup-code", 1, nil)
	if code != 200 {
		t.Fatalf("C35 failed: %d %+v", code, resp)
	}
	var pc1, pc2 PickupCodeView
	must(t, json.Unmarshal(resp.Data, &pc1))
	code, resp = env.do(t, "GET", "/api/v1/orders/10/pickup-code?refresh=true", 1, nil)
	if code != 200 {
		t.Fatalf("C35 refresh failed: %d", code)
	}
	must(t, json.Unmarshal(resp.Data, &pc2))
	if pc1.Code == pc2.Code {
		t.Fatal("refresh must issue a new code")
	}
	var pcCount int64
	must(t, env.db.Model(&PickupCode{}).Where("order_id = ?", o.ID).Count(&pcCount).Error)
	if pcCount != 1 {
		t.Fatalf("expected single pickup code row per order, got %d", pcCount)
	}

	// 10. A126 preview by refreshed code is eligible and does NOT mutate order/code state.
	code, resp = env.do(t, "POST", "/admin/v1/verifications/preview", 3, map[string]any{"code": pc2.Code})
	if code != 200 {
		t.Fatalf("A126 failed: %d %+v", code, resp)
	}
	must(t, json.Unmarshal(resp.Data, &prev))
	if !prev.Eligible || prev.TotalDueQty != 4 {
		t.Fatalf("expected eligible 4 items, got %+v", prev)
	}
	must(t, env.db.Take(&ordCheck, o.ID).Error)
	if ordCheck.Status != trade.Ready {
		t.Fatalf("preview must not mutate order status, got %s", ordCheck.Status)
	}

	// 11. A60 scan handover succeeds once; idempotent replay returns same receipt; A61 direct fails 409.
	code, resp = env.do(t, "POST", "/admin/v1/verifications/scan", 3, map[string]any{"code": pc2.Code}, "Idempotency-Key", "scan-10")
	if code != 200 {
		t.Fatalf("A60 scan failed: %d %+v", code, resp)
	}
	var v1, vReplay Verification
	must(t, json.Unmarshal(resp.Data, &v1))
	if v1.Result != VerifySuccess || v1.DeliveredQty != 4 {
		t.Fatalf("unexpected verification: %+v", v1)
	}
	code, resp = env.do(t, "POST", "/admin/v1/verifications/scan", 3, map[string]any{"code": pc2.Code}, "Idempotency-Key", "scan-10")
	if code != 200 {
		t.Fatalf("A60 replay failed: %d", code)
	}
	must(t, json.Unmarshal(resp.Data, &vReplay))
	if vReplay.ID != v1.ID {
		t.Fatalf("replay returned different verification id: %d vs %d", vReplay.ID, v1.ID)
	}
	// Second distinct handover via A61 must fail 409 and record failed attempt.
	code, _ = env.do(t, "POST", "/admin/v1/verifications/direct", 3, map[string]any{
		"order_id": o.ID, "evidence": "核对手机尾号", "reason": "重复核销测试",
	})
	if code != 409 {
		t.Fatalf("expected 409 for duplicate handover via direct, got %d", code)
	}

	// 12. Verify final sample invariants: paid=12000, refunded=3000, net=9000, delivered=4, 1 success verification.
	must(t, env.db.Take(&ordCheck, o.ID).Error)
	if ordCheck.PaidCents != 12000 || ordCheck.RefundedCents != 3000 || ordCheck.PaidCents-ordCheck.RefundedCents != 9000 || ordCheck.Status != trade.Completed {
		t.Fatalf("sample order money/status mismatch: %+v", ordCheck)
	}
	var finalItems []trade.Item
	must(t, env.db.Where("order_id = ?", o.ID).Order("sku_id").Find(&finalItems).Error)
	var deliveredTotal, dueTotal int64
	for _, it := range finalItems {
		deliveredTotal += it.DeliveredQty
		dueTotal += it.Quantity - it.RefundedQty - it.DeliveredQty
	}
	if deliveredTotal != 4 || dueTotal != 0 {
		t.Fatalf("expected delivered=4 due=0, got delivered=%d due=%d", deliveredTotal, dueTotal)
	}
	var successCount, failedCount int64
	must(t, env.db.Model(&Verification{}).Where("order_id = ? AND result = ?", o.ID, VerifySuccess).Count(&successCount).Error)
	must(t, env.db.Model(&Verification{}).Where("order_id = ? AND result = ?", o.ID, VerifyFailed).Count(&failedCount).Error)
	if successCount != 1 || failedCount < 2 {
		t.Fatalf("expected 1 success and >=2 failed verifications, got success=%d failed=%d", successCount, failedCount)
	}
	must(t, env.db.Take(&gCheck, g.ID).Error)
	if gCheck.Status != "completed" {
		t.Fatalf("expected group completed, got %s", gCheck.Status)
	}

	// 13. C40 and C41 return completed receipt.
	code, resp = env.do(t, "GET", "/api/v1/verifications?status=completed", 1, nil)
	if code != 200 {
		t.Fatalf("C40 failed: %d", code)
	}
	code, resp = env.do(t, "GET", fmt.Sprintf("/api/v1/verifications/%d", v1.ID), 1, nil)
	if code != 200 {
		t.Fatalf("C41 failed: %d", code)
	}
	var vd VerificationDetail
	must(t, json.Unmarshal(resp.Data, &vd))
	if vd.DeliveredQty != 4 || len(vd.Items) != 2 {
		t.Fatalf("unexpected C41 detail: %+v", vd)
	}
}

func TestArrivalAllocationOrderExceptionsAndRelease(t *testing.T) {
	env := setupEnv(t)
	g := env.seedClosedGroup(t, 2, []uint64{1, 2})
	t1 := env.now.Add(-3 * time.Hour)
	t2 := env.now.Add(-2 * time.Hour)

	// Point 1: order 22 has earlier PaidAt than order 21; order 23 ties PaidAt with 22 but has lexicographically smaller OrderNo!
	// Expected allocation order at Point 1: 23 (t1, ORD-A) -> 22 (t1, ORD-B) -> 21 (t2, ORD-C).
	o21, _ := env.seedPaidOrder(t, 21, "ORD-C", 1, g.ID, 1, t2, 2, 0)
	o22, _ := env.seedPaidOrder(t, 22, "ORD-B", 2, g.ID, 1, t1, 2, 0)
	o23, _ := env.seedPaidOrder(t, 23, "ORD-A", 3, g.ID, 1, t1, 2, 0)
	// Point 2: must NOT receive stock from Point 1's arrival.
	o24, _ := env.seedPaidOrder(t, 24, "ORD-0", 1, g.ID, 2, t1.Add(-time.Hour), 2, 0)

	// Batch at Point 1: received 6 (1 damaged, 1 wrong, 4 qualified).
	// Should allocate 2 to o23 (ready!), 2 to o22 (ready!), 0 to o21, 0 to o24 (cross-point).
	code, resp := env.do(t, "POST", "/admin/v1/arrivals", 3, map[string]any{
		"group_id": g.ID, "pickup_point_id": 1, "batch_no": "P1-01",
		"items": []map[string]any{
			{"sku_id": 1, "received_qty": 6, "damaged_qty": 1, "wrong_qty": 1},
		},
	})
	if code != 200 {
		t.Fatalf("A64 failed: %d %+v", code, resp)
	}
	var arr ArrivalDetail
	must(t, json.Unmarshal(resp.Data, &arr))
	if len(arr.Exceptions) != 2 {
		t.Fatalf("expected 2 exceptions (damaged+wrong), got %d", len(arr.Exceptions))
	}

	// Same (pickup_point_id, batch_no) replay must NOT add stock; modified payload returns 409.
	code, _ = env.do(t, "POST", "/admin/v1/arrivals", 3, map[string]any{
		"group_id": g.ID, "pickup_point_id": 1, "batch_no": "P1-01",
		"items": []map[string]any{
			{"sku_id": 1, "received_qty": 6, "damaged_qty": 1, "wrong_qty": 1},
		},
	})
	if code != 200 {
		t.Fatalf("expected idempotent batch replay 200, got %d", code)
	}
	code, _ = env.do(t, "POST", "/admin/v1/arrivals", 3, map[string]any{
		"group_id": g.ID, "pickup_point_id": 1, "batch_no": "P1-01",
		"items": []map[string]any{
			{"sku_id": 1, "received_qty": 7, "damaged_qty": 1, "wrong_qty": 1},
		},
	})
	if code != 409 {
		t.Fatalf("expected 409 for conflicting batch_no, got %d", code)
	}

	checkOrderStatus := func(id uint64, want string) {
		t.Helper()
		var o trade.Order
		must(t, env.db.Take(&o, id).Error)
		if o.Status != want {
			t.Fatalf("order %d: expected %s, got %s", id, want, o.Status)
		}
	}
	checkOrderStatus(o23.ID, trade.Ready)
	checkOrderStatus(o22.ID, trade.Ready)
	checkOrderStatus(o21.ID, trade.Paid)
	checkOrderStatus(o24.ID, trade.Paid)

	// Only o23 and o22 should have arrival notifications (not o21 or o24).
	var notifCount int64
	must(t, env.db.Model(&foundation.LocalMessage{}).Where("event_type = ?", notify.EventNotify).Count(&notifCount).Error)
	if notifCount != 2 {
		t.Fatalf("expected 2 arrival notifications, got %d", notifCount)
	}

	// Refund o23 completely -> ReleaseAllocationForRefund should free 2 units and re-allocate them to o21!
	var o23Item trade.Item
	must(t, env.db.Where("order_id = ?", o23.ID).Take(&o23Item).Error)
	must(t, env.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&trade.Order{}).Where("id = ?", o23.ID).Updates(map[string]any{
			"status": trade.Cancelled, "refund_status": trade.RefundFull, "refunded_cents": o23.PaidCents,
		}).Error; err != nil {
			return err
		}
		if err := tx.Model(&trade.Item{}).Where("id = ?", o23Item.ID).Update("refunded_qty", 2).Error; err != nil {
			return err
		}
		return ReleaseAllocationForRefund(tx, o23.ID, "RF-23", map[uint64]int64{o23Item.ID: 2})
	}))
	checkOrderStatus(o21.ID, trade.Ready)

	// Over-receipt at Point 1: 3 more qualified units -> 0 needed, creates overage exception of 3 (does NOT reject batch).
	code, resp = env.do(t, "POST", "/admin/v1/arrivals", 3, map[string]any{
		"group_id": g.ID, "pickup_point_id": 1, "batch_no": "P1-02",
		"items": []map[string]any{
			{"sku_id": 1, "received_qty": 3},
		},
	})
	if code != 200 {
		t.Fatalf("over-receipt batch should succeed, got %d %+v", code, resp)
	}
	var arr2 ArrivalDetail
	must(t, json.Unmarshal(resp.Data, &arr2))
	if len(arr2.Exceptions) != 1 || arr2.Exceptions[0].Type != ExcOverage || arr2.Exceptions[0].Quantity != 3 {
		t.Fatalf("expected overage exception of 3, got %+v", arr2.Exceptions)
	}

	// Resolve overage as transfer_out via A119.
	code, _ = env.do(t, "POST", fmt.Sprintf("/admin/v1/inventory-exceptions/%d/resolve", arr2.Exceptions[0].ID), 3, map[string]any{
		"action": "transfer_out", "evidence": "调拨单#88", "remark": "余货调出",
	})
	if code != 200 {
		t.Fatalf("A119 failed: %d", code)
	}

	// Check A66 reconciliation invariant: qualified == delivered + allocated_undelivered + unallocated + disposed.
	code, resp = env.do(t, "GET", fmt.Sprintf("/admin/v1/groups/%d/fulfillment?pickup_point_id=1", g.ID), 3, nil)
	if code != 200 {
		t.Fatalf("A66 failed: %d", code)
	}
	var gf GroupFulfillment
	must(t, json.Unmarshal(resp.Data, &gf))
	if len(gf.Lines) != 1 {
		t.Fatalf("expected 1 line for point 1, got %+v", gf.Lines)
	}
	l := gf.Lines[0]
	if l.QualifiedQty != l.DeliveredQty+l.AllocatedUndeliveredQty+l.UnallocatedQty+l.DisposedQty {
		t.Fatalf("reconciliation mismatch: %+v", l)
	}
	if l.QualifiedQty != 7 || l.AllocatedUndeliveredQty != 4 || l.DisposedQty != 3 || l.UnallocatedQty != 0 || l.QuarantinedQty != 2 {
		t.Fatalf("unexpected A66 numbers: %+v", l)
	}
}

func TestMarketingHandoverAndVerificationExceptions(t *testing.T) {
	env := setupEnv(t)
	g := env.seedClosedGroup(t, 3, []uint64{1})
	// Enable marketing so Reserve/Pay/Handover can run.
	must(t, env.db.Create(&foundation.SystemConfig{
		ConfigKey: "rules", Version: 1, EffectiveAt: env.now.Add(-time.Hour),
		Parameters: `{"version":1,"orders_enabled":true,"payments_enabled":true,"marketing_enabled":true,"payment_minutes":30,"payment_channel_ref":"server_default","cutoff_reminder_minutes":30,"pickup_window_minutes":1440}`,
		ApproverID: 1,
	}).Error)

	o, _ := env.seedPaidOrder(t, 30, "ORD-MKT-01", 1, g.ID, 1, env.now.Add(-time.Hour), 3, 2)
	must(t, env.db.Model(&trade.Order{}).Where("id = ?", o.ID).Update("marketing_enabled", true).Error)

	in := marketing.Input{
		Enabled: true, UserID: 1, GroupID: g.ID, PointsPerYuan: 1, GrowthPerYuan: 2, ValidDays: 365,
		Lines: []marketing.Line{
			{SKUID: 1, ProductID: 1, PriceCents: 2000, Qty: 3},
			{SKUID: 2, ProductID: 2, PriceCents: 3000, Qty: 2},
		},
	}
	q, err := marketing.Quote(env.db, in)
	must(t, err)
	must(t, env.db.Transaction(func(tx *gorm.DB) error {
		if _, err := marketing.Reserve(tx, o.ID, in, q.Version); err != nil {
			return err
		}
		return marketing.Pay(tx, o.ID)
	}))

	// Arrive all 5 units so order is ready.
	code, _ := env.do(t, "POST", "/admin/v1/arrivals", 3, map[string]any{
		"group_id": g.ID, "pickup_point_id": 1, "batch_no": "MKT-01",
		"items": []map[string]any{
			{"sku_id": 1, "received_qty": 3},
			{"sku_id": 2, "received_qty": 2},
		},
	})
	if code != 200 {
		t.Fatalf("arrival failed: %d", code)
	}

	// Direct verification without evidence must return 400.
	code, _ = env.do(t, "POST", "/admin/v1/verifications/direct", 3, map[string]any{
		"order_id": o.ID, "reason": "手机没电",
	})
	if code != 400 {
		t.Fatalf("expected 400 without evidence, got %d", code)
	}

	// Direct verification with evidence & reason succeeds and settles marketing points/growth in same tx.
	code, resp := env.do(t, "POST", "/admin/v1/verifications/direct", 3, map[string]any{
		"order_id": o.ID, "evidence": "核对身份证及手机尾号1234", "reason": "用户手机没电",
	})
	if code != 200 {
		t.Fatalf("A61 failed: %d %+v", code, resp)
	}
	var v Verification
	must(t, json.Unmarshal(resp.Data, &v))

	var u member.User
	must(t, env.db.Take(&u, 1).Error)
	if u.Points != 120 || u.Growth != 240 {
		t.Fatalf("expected marketing.Handover points=120 growth=240, got points=%d growth=%d", u.Points, u.Growth)
	}

	// A62 appends exception note without altering result or delivered_qty.
	code, resp = env.do(t, "POST", fmt.Sprintf("/admin/v1/verifications/%d/exceptions", v.ID), 3, map[string]any{
		"note": "顾客反馈外包装轻微压痕",
	})
	if code != 200 {
		t.Fatalf("A62 failed: %d %+v", code, resp)
	}
	var vAfter Verification
	must(t, json.Unmarshal(resp.Data, &vAfter))
	if vAfter.Result != VerifySuccess || vAfter.DeliveredQty != 5 || vAfter.ExceptionNote == "" {
		t.Fatalf("unexpected A62 result: %+v", vAfter)
	}
}

func TestAdminPointScopeAndProcurementGate(t *testing.T) {
	env := setupEnv(t)
	g := env.seedClosedGroup(t, 4, []uint64{1, 2})
	env.seedPaidOrder(t, 40, "ORD-P2", 1, g.ID, 2, env.now.Add(-time.Hour), 1, 0)

	// Unassigned point staff (admin 4) must get 403.
	code, _ := env.do(t, "GET", "/admin/v1/arrivals", 4, nil)
	if code != 403 {
		t.Fatalf("expected 403 for unassigned point_staff, got %d", code)
	}
	// Point 1 staff (admin 3) trying to receive for Point 2 must get 403.
	code, _ = env.do(t, "POST", "/admin/v1/arrivals", 3, map[string]any{
		"group_id": g.ID, "pickup_point_id": 2, "batch_no": "P2-01",
		"items": []map[string]any{{"sku_id": 1, "received_qty": 1}},
	})
	if code != 403 {
		t.Fatalf("expected 403 for cross-point arrival, got %d", code)
	}
	// Finance role (admin 2, code "shop_finance") and root admin (admin 1) are allowed across points.
	code, _ = env.do(t, "POST", "/admin/v1/arrivals", 2, map[string]any{
		"group_id": g.ID, "pickup_point_id": 2, "batch_no": "P2-01",
		"items": []map[string]any{{"sku_id": 1, "received_qty": 1}},
	})
	if code != 200 {
		t.Fatalf("expected 200 for finance role, got %d", code)
	}
	// Point 1 staff trying to preview Point 2's order must get 403.
	code, _ = env.do(t, "POST", "/admin/v1/verifications/preview", 3, map[string]any{"order_id": 40})
	if code != 403 {
		t.Fatalf("expected 403 for cross-point preview, got %d", code)
	}
	// Root admin can preview Point 2's order.
	code, _ = env.do(t, "POST", "/admin/v1/verifications/preview", 1, map[string]any{"order_id": 40})
	if code != 200 {
		t.Fatalf("expected 200 for root admin preview, got %d", code)
	}

	// Procurement gate: open group must be rejected by GeneratePurchasePlans.
	openG := group.Group{
		ID: 5, LeaderID: 101, ZoneID: 1, Title: "开放团", Status: "open", Decision: "pending", Version: 1,
		CutoffAt: env.now.Add(time.Hour), MinQuantity: 1, PickupStart: env.now.Add(2 * time.Hour),
		PickupEnd: env.now.Add(4 * time.Hour), PickupPointIDs: []uint64{1},
	}
	must(t, env.db.Create(&openG).Error)
	err := env.db.Transaction(func(tx *gorm.DB) error {
		_, err := GeneratePurchasePlans(tx, openG.ID)
		return err
	})
	if err != catalog.ErrConflict {
		t.Fatalf("expected ErrConflict for open group snapshot, got %v", err)
	}
}
