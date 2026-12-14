package trade

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/marketing"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/settings"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

func (f *fixture) rules(t *testing.T, version uint64, order, pay, promo bool) {
	t.Helper()
	raw, err := json.Marshal(settings.Rules{Version: version, OrdersEnabled: order, PaymentsEnabled: pay, MarketingEnabled: promo,
		PaymentMinutes: 15, PickupWindowMinutes: 1440, PaymentChannelRef: "server_default"})
	must(t, err)
	must(t, f.db.Create(&foundation.SystemConfig{Version: version, ConfigKey: "rules", Parameters: string(raw), EffectiveAt: f.now}).Error)
}

func (f *fixture) decision(t *testing.T, want string) {
	t.Helper()
	var g group.Group
	must(t, f.db.Take(&g, 1).Error)
	if g.Decision != want || g.Status != "closed" {
		t.Fatalf("decision=%s status=%s", g.Decision, g.Status)
	}
	err := f.db.Transaction(func(tx *gorm.DB) error { return CheckProcurement(tx, 1) })
	if want == "success" {
		must(t, err)
	} else if !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
}

func TestQuoteChangesAndStops(t *testing.T) {
	f := setup(t)
	f.expect(t, 1, "POST", "/api/v1/orders/preview", `{"user_id":2}`, 400)
	q := f.quote(t, 1, cart)
	submit := func() { f.expect(t, 1, "POST", "/api/v1/orders", q, 409) }
	f.expect(t, 2, "POST", "/api/v1/orders", q, 409)
	f.expect(t, 1, "POST", "/api/v1/orders", strings.Replace(q, `"confirmed_cents":2000`, `"confirmed_cents":1`, 1), 409)
	must(t, f.db.Model(&variant.SKU{}).Where("id = 1").Update("price_cents", 2200).Error)
	submit()
	q = f.quote(t, 1, cart)
	must(t, f.db.Model(&pickup.Point{}).Where("id = 1").Update("address", "新街").Error)
	submit()
	q = f.quote(t, 1, cart)
	must(t, f.db.Model(&group.Group{}).Where("id = 1").Update("version", 2).Error)
	submit()
	q = f.quote(t, 1, cart)
	f.now = f.now.Add(5 * time.Minute)
	submit()
	q = f.quote(t, 1, cart)
	f.rules(t, 1, true, true, false)
	submit()
	f.rules(t, 2, false, true, false)
	f.expect(t, 1, "POST", "/api/v1/orders/preview", cart, 409)
	f.rules(t, 3, true, false, false)
	q = f.quote(t, 1, cart)
	must(t, f.db.Model(&catalog.Product{}).Where("id = 1").Update("published", false).Error)
	submit()
	must(t, f.db.Model(&catalog.Product{}).Where("id = 1").Update("published", true).Error)
	must(t, f.db.Model(&member.User{}).Where("id = 1").Update("blacklisted", true).Error)
	f.expect(t, 1, "POST", "/api/v1/orders", q, 403)
	f.stock(t, 10, 0, 0)
	f.count(t, &foundation.Idempotency{}, 0)
	must(t, f.db.Model(&member.User{}).Where("id = 1").Update("blacklisted", false).Error)
	f.expect(t, 1, "POST", "/api/v1/orders", q, 200)
	f.expect(t, 1, "POST", "/api/v1/orders/1/pay", "", 409)
	f.count(t, &Payment{}, 0)
	for range 2 {
		f.expect(t, 1, "POST", "/api/v1/orders/1/cancel", "", 200)
	}
	f.stock(t, 10, 0, 0)
	f.count(t, &variant.StockLedger{}, 2)
	var g group.Group
	must(t, f.db.Take(&g, 1).Error)
	if !g.TradeLocked {
		t.Fatal("released order unlocked terms")
	}
}

func TestUnknownPaymentAndCutoff(t *testing.T) {
	f := setup(t)
	f.prepay(t)
	f.expect(t, 1, "POST", "/api/v1/orders/1/pay", "", 409)
	f.now = f.now.Add(time.Hour)
	f.ch.queryErr = wxpay.ErrChannel
	if err := Tick(context.Background(), f.db, &f.ch); !errors.Is(err, endpoint.ErrUnavailable) {
		t.Fatal(err)
	}
	f.stock(t, 9, 1, 0)
	f.decision(t, "pending")
	f.ch.queryErr = nil
	f.ch.result.State = "USERPAYING"
	f.expect(t, 1, "POST", "/api/v1/orders/1/cancel", "", 503)
	f.ch.result.State = "NOTPAY"
	f.ch.closeErr = wxpay.ErrChannel
	f.expect(t, 1, "POST", "/api/v1/orders/1/cancel", "", 503)
	f.stock(t, 9, 1, 0)
	f.ch.result.State = "SUCCESS"
	f.rules(t, 1, false, false, false)
	f.now = f.now.Add(2 * time.Minute)
	for range 2 {
		must(t, Tick(context.Background(), f.db, &f.ch))
	}
	f.stock(t, 9, 0, 1)
	f.decision(t, "success")
	f.count(t, &foundation.LocalMessage{}, 2)
	f.expect(t, 1, "POST", "/api/v1/orders/1/cancel", "", 409)
}

func TestLateReceiptDoesNotRestore(t *testing.T) {
	for _, name := range []string{"after_close", "at_deadline"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.prepay(t)
			if name == "after_close" {
				f.ch.result.State = "NOTPAY"
				f.expect(t, 1, "POST", "/api/v1/orders/1/cancel", "", 200)
				f.stock(t, 10, 0, 0)
				f.ch.result.State = "SUCCESS"
			} else {
				f.now = f.ch.request.ExpiresAt
				f.ch.result.SuccessTime = f.now
			}
			for range 2 {
				f.expect(t, 0, "POST", "/pay/wechat/notify", "", 204)
			}
			var p Payment
			must(t, f.db.Take(&p, 1).Error)
			receipt, err := p.ChannelPayment()
			must(t, err)
			if !p.Late || receipt != f.ch.result {
				t.Fatal("missing late receipt")
			}
			var msg foundation.LocalMessage
			must(t, f.db.Take(&msg).Error)
			if msg.EventType != EventLatePayment || msg.BusinessRef != p.OutTradeNo {
				t.Fatal(msg)
			}
			f.count(t, &foundation.LocalMessage{}, 1)
			f.count(t, &variant.StockLedger{}, 2)
			f.stock(t, 10, 0, 0)
			var o Order
			must(t, f.db.Take(&o, 1).Error)
			if o.Status != Cancelled || o.RefundStatus != RefundLate || o.PaidCents != 2000 {
				t.Fatal(o)
			}
			f.now = f.now.Add(time.Hour)
			must(t, Tick(context.Background(), f.db, &f.ch))
			f.decision(t, "pending")
		})
	}
}

func TestRefundHoldAndThreshold(t *testing.T) {
	f := setup(t)
	must(t, f.db.Model(&group.Group{}).Where("id = 1").Update("min_quantity", 2).Error)
	f.prepay(t)
	f.expect(t, 0, "POST", "/pay/wechat/notify", "", 204)
	must(t, f.db.Model(&Order{}).Where("id = 1").Update("refund_status", "processing").Error)
	f.now = f.now.Add(time.Hour)
	must(t, Tick(context.Background(), f.db, &f.ch))
	f.decision(t, "pending")
	must(t, f.db.Model(&Order{}).Where("id = 1").Update("refund_status", "none").Error)
	must(t, f.db.Model(&Item{}).Where("id = 1").Update("refunding_qty", 1).Error)
	must(t, Tick(context.Background(), f.db, &f.ch))
	f.decision(t, "pending")
	must(t, f.db.Transaction(func(tx *gorm.DB) error {
		before, err := RestoreRefund(tx, 1, "R1", map[uint64]int64{1: 1})
		if err != nil {
			return err
		}
		if before {
			return errors.New("cannot replenish after cutoff")
		}
		return nil
	}))
	must(t, f.db.Model(&Item{}).Where("id = 1").Update("refunding_qty", 0).Error)
	must(t, Tick(context.Background(), f.db, &f.ch))
	f.decision(t, "review")
	f.count(t, &foundation.LocalMessage{}, 1)
	f.stock(t, 9, 0, 1)
}

func TestAdminAndCustomerViews(t *testing.T) {
	f := setup(t)
	for _, sql := range []string{
		"CREATE TABLE t_admin (id INTEGER PRIMARY KEY,role_id INTEGER,enabled BOOLEAN,point_assigned BOOLEAN,pickup_point_id INTEGER)",
		"CREATE TABLE t_role (id INTEGER PRIMARY KEY,code TEXT)",
		"INSERT INTO t_role VALUES (1,'admin'),(2,'clerk')",
		"INSERT INTO t_admin VALUES (1,1,1,0,0),(2,2,1,1,2),(3,2,1,0,1)",
	} {
		must(t, f.db.Exec(sql).Error)
	}
	f.prepay(t)
	check := func(uid int, path, part string) {
		t.Helper()
		raw := f.expect(t, uid, "GET", path, "", 200)
		if !strings.Contains(raw, part) {
			t.Fatalf("%s missing %q: %s", path, part, raw)
		}
	}
	check(0, "/api/v1/groups/1/participants", `"participants":0`)
	check(1, "/api/v1/my/groups", `"total":0`)
	f.expect(t, 0, "POST", "/pay/wechat/notify", "", 204)
	check(0, "/api/v1/groups/1/participants", `"participants":1`)
	check(101, "/api/v1/my/groups?role=created", `"total":1`)
	check(1, "/api/v1/my/groups?role=joined", `"total":1`)
	check(2, "/api/v1/orders", `"total":0`)
	f.expect(t, 2, "GET", "/api/v1/orders/1", "", 404)
	f.expect(t, 2, "POST", "/api/v1/orders/1/cancel", "", 404)
	f.expect(t, 2, "GET", "/admin/v1/orders/1", "", 404)
	f.expect(t, 3, "GET", "/admin/v1/orders", "", 403)
	check(2, "/admin/v1/payments", `"total":0`)
	check(1, "/admin/v1/orders?group_id=1&pickup_point_id=1&status=paid&from=2030-01-01T00:00:00Z&to=2030-01-01T00:00:01Z", `"total":1`)
	check(1, "/admin/v1/payments?status=success&order_id=1&transaction_id=987&late=false", `"total":1`)
	f.expect(t, 1, "PATCH", "/admin/v1/orders/1/remark", `{"remark":"内部专用"}`, 200)
	check(1, "/admin/v1/orders/1", "内部专用")
	must(t, f.db.Model(&catalog.Product{}).Where("id = 1").Updates(map[string]any{"name": "梨", "published": false}).Error)
	must(t, f.db.Model(&pickup.Point{}).Where("id = 1").Update("address", "新街").Error)
	must(t, f.db.Model(&member.User{}).Where("id = 1").Update("blacklisted", true).Error)
	for _, path := range []string{"/api/v1/orders/1", "/api/v1/orders?status=paid"} {
		raw := f.expect(t, 1, "GET", path, "", 200)
		if strings.Contains(raw, "内部专用") || strings.Contains(raw, "open1") || !strings.Contains(raw, "西街") {
			t.Fatal(raw)
		}
	}
	check(1, "/api/v1/orders/1", "苹果")
	must(t, f.db.Model(&group.Group{}).Where("id = 1").Update("status", "cancelled").Error)
	check(1, "/admin/v1/orders?cancelled_group_pending_refund=true", `"total":1`)
}

func TestCouponAndRefundStock(t *testing.T) {
	f := setup(t)
	f.rules(t, 1, true, true, true)
	must(t, f.db.Create(&marketing.UserCoupon{Row: marketing.Row{ID: 1}, UserID: 1, Terms: marketing.Terms{Type: marketing.Cash, OffCents: 5900},
		IssueNo: "coupon", Version: 1, Status: marketing.Available, ExpiresAt: f.now.Add(time.Hour)}).Error)
	body := `{"group_id":1,"pickup_point_id":1,"user_coupon_id":1,"items":[{"sku_id":1,"quantity":3}]}`
	f.expect(t, 1, "POST", "/api/v1/orders", f.quote(t, 1, body), 200)
	var units []Alloc
	must(t, f.db.Order("unit_seq").Find(&units).Error)
	if len(units) != 3 || units[0].NetCents != 33 || units[1].NetCents != 33 || units[2].NetCents != 34 {
		t.Fatal(units)
	}
	f.rules(t, 2, true, true, false)
	f.expect(t, 1, "POST", "/api/v1/orders/1/pay", "", 200)
	f.expect(t, 0, "POST", "/pay/wechat/notify", "", 204)
	var coupon marketing.UserCoupon
	must(t, f.db.Take(&coupon).Error)
	if coupon.Status != marketing.Used {
		t.Fatal(coupon.Status)
	}
	must(t, f.db.Model(&Item{}).Where("id = 1").Update("refunding_qty", 1).Error)
	must(t, f.db.Transaction(func(tx *gorm.DB) error {
		before, err := RestoreRefund(tx, 1, "R1", map[uint64]int64{1: 1})
		if err != nil {
			return err
		}
		if !before {
			return catalog.ErrConflict
		}
		res, err := marketing.Refund(tx, 1, "R1", []marketing.UnitKey{{SKUID: 1, Seq: 1}}, before)
		if err != nil {
			return err
		}
		if res.RefundCents != 33 {
			return catalog.ErrConflict
		}
		if err := tx.Model(&Item{}).Where("id = 1").Updates(map[string]any{"refunded_qty": 1, "refunding_qty": 0}).Error; err != nil {
			return err
		}
		return tx.Model(&Order{}).Where("id = 1").Updates(map[string]any{"refunded_cents": 33, "refund_status": RefundPartial}).Error
	}))
	f.stock(t, 8, 0, 2)
}

func TestNoAttemptExpiresAndReleasesPromotion(t *testing.T) {
	f := setup(t)
	f.rules(t, 1, true, true, true)
	must(t, f.db.Create(&marketing.Activity{Config: marketing.Config{Row: marketing.Row{ID: 1}, Enabled: true, Version: 1},
		Window: marketing.Window{StartsAt: f.now, EndsAt: f.now.Add(time.Hour)}, Type: marketing.Flash, GroupID: 1, PerUser: 1}).Error)
	must(t, f.db.Create(&marketing.ActivityProduct{ActivityID: 1, SKUID: 1, PriceCents: 1500, Available: 1}).Error)
	body := strings.Replace(cart, `"items"`, `"activity_id":1,"items"`, 1)
	q := f.quote(t, 2, body)
	f.expect(t, 1, "POST", "/api/v1/orders", f.quote(t, 1, body), 200)
	f.expect(t, 2, "POST", "/api/v1/orders", q, 409)
	f.now = f.now.Add(15 * time.Minute)
	must(t, Tick(context.Background(), f.db, nil))
	f.stock(t, 10, 0, 0)
	f.quote(t, 2, body)
}

func TestAtomicMultiSKUAndOutboxRollback(t *testing.T) {
	f := setup(t)
	must(t, f.db.Create(&variant.SKU{SKUView: variant.SKUView{ID: 2, ProductID: 1, SpecKey: "|1:2|", PriceCents: 3000, Available: 2}, Active: true}).Error)
	must(t, f.db.Create(&group.Item{GroupID: 1, SKUID: 2, ProductID: 1, PriceCents: 3000, LimitQty: 2}).Error)
	body := `{"group_id":1,"pickup_point_id":1,"items":[{"sku_id":2,"quantity":2},{"sku_id":1,"quantity":3}]}`
	q := f.quote(t, 1, body)
	// Inject a failure on the second SKU after the first stock write.
	must(t, f.db.Exec(`CREATE TRIGGER fail_ledger BEFORE INSERT ON t_stock_ledger WHEN NEW.sku_id=2 BEGIN SELECT RAISE(ABORT,'second SKU'); END`).Error)
	f.expect(t, 1, "POST", "/api/v1/orders", q, 500)
	for _, m := range []any{&Order{}, &Item{}, &Alloc{}, &variant.StockLedger{}, &foundation.Idempotency{}} {
		f.count(t, m, 0)
	}
	f.stock(t, 10, 0, 0)
	must(t, f.db.Exec("DROP TRIGGER fail_ledger").Error)
	f.expect(t, 1, "POST", "/api/v1/orders", q, 200)
	f.expect(t, 1, "POST", "/api/v1/orders/1/pay", "", 200)
	if f.ch.request.Total != 12000 {
		t.Fatal(f.ch.request.Total)
	}
	must(t, f.db.Exec(`CREATE TRIGGER fail_outbox BEFORE INSERT ON t_local_message BEGIN SELECT RAISE(ABORT,'outbox'); END`).Error)
	f.expect(t, 0, "POST", "/pay/wechat/notify", "", 500)
	f.stock(t, 7, 3, 0)
	must(t, f.db.Exec("DROP TRIGGER fail_outbox").Error)
	f.expect(t, 0, "POST", "/pay/wechat/notify", "", 204)
	f.stock(t, 7, 0, 3)
	f.count(t, &variant.StockLedger{}, 4)
	f.count(t, &Alloc{}, 5)
	f.ch.result.TransactionID = "888"
	f.expect(t, 0, "POST", "/pay/wechat/notify", "", 500)
}

func TestGroupBuyBelowThresholdAndPrepayTimeout(t *testing.T) {
	f := setup(t)
	f.rules(t, 1, true, true, true)
	must(t, f.db.Create(&marketing.Activity{Config: marketing.Config{Row: marketing.Row{ID: 1}, Enabled: true, Version: 1},
		Window: marketing.Window{StartsAt: f.now, EndsAt: f.now.Add(time.Hour)}, Type: marketing.GroupBuy, GroupID: 1, MinQty: 2, PerUser: 2}).Error)
	must(t, f.db.Create(&marketing.ActivityProduct{ActivityID: 1, SKUID: 1, PriceCents: 1500, Available: 5}).Error)
	body := strings.Replace(cart, `"items"`, `"activity_id":1,"items"`, 1)
	f.expect(t, 1, "POST", "/api/v1/orders", f.quote(t, 1, body), 200)
	f.ch.prepayErr = wxpay.ErrChannel
	f.expect(t, 1, "POST", "/api/v1/orders/1/pay", "", 503)
	f.expect(t, 1, "POST", "/api/v1/orders/1/pay", "", 409)
	f.stock(t, 9, 1, 0)
	f.now = f.now.Add(time.Hour)
	must(t, Tick(context.Background(), f.db, &f.ch))
	f.decision(t, "review")
	f.stock(t, 9, 0, 1)
	var a marketing.Activity
	must(t, f.db.Take(&a, 1).Error)
	if a.Decision != marketing.Review || a.DecidedQty != 1 {
		t.Fatal(a)
	}
}
