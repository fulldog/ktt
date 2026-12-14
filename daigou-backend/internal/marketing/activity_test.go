package marketing

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

func (f *fixture) activity(kind string, threshold, stock, limit int) (Input, string) {
	f.t.Helper()
	f.must(f.db.AutoMigrate(group.Models()...))
	f.must(f.db.AutoMigrate(variant.Models()...))
	f.must(f.db.Create(&group.Group{
		Status: "open", Decision: "pending", Version: 1, CutoffAt: f.now.Add(24 * time.Hour),
		PickupPointIDs: []uint64{1}, MinQuantity: 1, PickupStart: f.now.Add(25 * time.Hour), PickupEnd: f.now.Add(26 * time.Hour),
	}).Error)
	for i, price := range []int64{1500, 1200} {
		id := uint64(i + 1)
		f.must(f.db.Create(&group.Item{GroupID: 1, ProductID: 1, SKUID: id, PriceCents: price, LimitQty: 100}).Error)
		f.must(f.db.Create(&variant.SKU{
			SKUView: variant.SKUView{ID: id, ProductID: 1, SpecKey: fmt.Sprint(id), PriceCents: price + 100, Available: 100},
			Active:  true,
		}).Error)
	}
	body := fmt.Sprintf(`{"name":"测试","type":"%s","enabled":true,"group_id":1,"starts_at":"2026-12-01T08:00:00+08:00","ends_at":"2026-12-01T10:00:00+08:00","min_qty":%d,"per_user":%d,"products":[{"sku_id":1,"price_cents":990,"stock":%d},{"sku_id":2,"price_cents":900,"stock":2}]}`, kind, threshold, limit, stock)
	id := f.ok("A99", 0, body).(Result).ID
	return Input{Enabled: true, ActivityID: id, GroupID: 1, UserID: 1, PointsPerYuan: 1, Lines: []Line{{1, 1, 1500, 1}}}, body
}

func (f *fixture) inventory(available, frozen, sold int64) {
	f.t.Helper()
	var row ActivityProduct
	f.must(f.db.Where("sku_id = 1").Take(&row).Error)
	if row.Available != available || row.Frozen != frozen || row.Sold != sold {
		f.t.Fatalf("inventory %+v, want %d %d %d", row, available, frozen, sold)
	}
}

func TestActivityBoundariesAndLastUnit(t *testing.T) {
	f := setup(t)
	in, body := f.activity(Flash, 0, 1, 1)
	f.now = f.now.Add(-time.Second)
	if _, err := Quote(f.db, in); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	if _, err := f.call("C51", 1, in.ActivityID, "", ""); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Second)
	if len(f.ok("C51", in.ActivityID, "").(Activity).Products) != 2 || f.ok("C50", 0, "").(catalog.Page).Total != 1 {
		t.Fatal("active")
	}
	f.ok("A100", in.ActivityID, strings.Replace(body, `"enabled":true`, `"enabled":true,"version":1`, 1))
	wrong := in
	wrong.UserCouponID = 1
	if _, err := Quote(f.db, wrong); !errors.Is(err, catalog.ErrInvalid) {
		t.Fatal(err)
	}
	wrong = in
	wrong.Lines = []Line{{1, 1, 1200, 1}}
	if _, err := Quote(f.db, wrong); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	var versions [5]string
	for i := range versions {
		in.UserID = uint64(i + 1)
		p, err := Quote(f.db, in)
		f.must(err)
		versions[i] = p.Version
		if p.PayableCents != 990 || p.DiscountCents != 510 {
			t.Fatal(p)
		}
	}
	if wins := race(t, 5, func(i int) error {
		input := in
		input.UserID = uint64(i + 1)
		return f.db.Transaction(func(tx *gorm.DB) error {
			_, err := Reserve(tx, input.UserID, input, versions[i])
			return err
		})
	}); wins != 1 {
		t.Fatal(wins)
	}
	f.inventory(0, 1, 0)
	var winner PointsRecord
	f.must(f.db.Where("state = ?", reserved).Take(&winner).Error)
	f.must(f.apply(winner.OrderID, Release))
	f.must(f.apply(winner.OrderID, Release))
	f.inventory(1, 0, 0)
	f.reserve(6, in)
	f.must(f.apply(6, Pay))
	f.must(f.apply(6, Pay))
	f.inventory(0, 0, 1)
	f.must(f.db.Transaction(func(tx *gorm.DB) error {
		_, err := Refund(tx, 6, "R", []UnitKey{{1, 1}}, true)
		return err
	}))
	f.inventory(1, 0, 0)
	f.now = f.now.Add(2 * time.Hour)
	if _, err := Quote(f.db, in); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	if f.ok("C50", 0, "").(catalog.Page).Total != 0 {
		t.Fatal("end is exclusive")
	}
	f.ok("A101", in.ActivityID, "")
}

func TestActivityPersonLimitIncludesHoldsAndPaid(t *testing.T) {
	f := setup(t)
	in, _ := f.activity(Flash, 0, 10, 1)
	p, err := Quote(f.db, in)
	f.must(err)
	if wins := race(t, 8, func(i int) error {
		return f.db.Transaction(func(tx *gorm.DB) error {
			_, err := Reserve(tx, uint64(i+1), in, p.Version)
			return err
		})
	}); wins != 1 {
		t.Fatal(wins)
	}
	f.inventory(9, 1, 0)
	var winner PointsRecord
	f.must(f.db.Where("state = ?", reserved).Take(&winner).Error)
	f.must(f.apply(winner.OrderID, Pay))
	in.Lines = []Line{{2, 1, 1200, 1}}
	if _, err := Quote(f.db, in); !errors.Is(err, catalog.ErrConflict) {
		t.Fatal(err)
	}
	in.UserID = 2
	f.reserve(20, in)
}

func TestGroupDecisionAndRefundProgress(t *testing.T) {
	for _, threshold := range []int{1, 2} {
		t.Run(fmt.Sprint(threshold), func(t *testing.T) {
			f := setup(t)
			in, _ := f.activity(GroupBuy, threshold, 3, 3)
			in.Lines[0].Qty = 2
			f.reserve(1, in)
			decide := func() (Decision, error) {
				var d Decision
				err := f.db.Transaction(func(tx *gorm.DB) error {
					var err error
					d, err = Decide(tx, in.ActivityID)
					return err
				})
				return d, err
			}
			if _, err := decide(); !errors.Is(err, catalog.ErrConflict) {
				t.Fatal(err)
			}
			f.now = f.now.Add(24 * time.Hour)
			if _, err := decide(); !errors.Is(err, catalog.ErrConflict) {
				t.Fatal("in-flight payment must block decision", err)
			}
			f.must(f.apply(1, Pay))
			if err := f.apply(1, Handover); !errors.Is(err, catalog.ErrConflict) {
				t.Fatal(err)
			}
			_, err := f.refund(1, "R", UnitKey{1, 1})
			f.must(err)
			f.inventory(1, 0, 1)
			d, err := decide()
			f.must(err)
			if d.Quantity != 1 || len(d.Orders) != 1 || d.Orders[0].NetCents != 990 {
				t.Fatal(d)
			}
			if threshold == 1 {
				if d.Status != Formed {
					t.Fatal(d)
				}
				f.must(f.apply(1, Handover))
				f.balance(Balance{Points: 9})
			} else {
				if d.Status != Review {
					t.Fatal(d)
				}
				if err := f.apply(1, Handover); !errors.Is(err, catalog.ErrConflict) {
					t.Fatal(err)
				}
				f.balance(Balance{PendingPoints: 9})
				_, err = f.refund(1, "R2", UnitKey{1, 2})
				f.must(err)
				d, err = decide()
				f.must(err)
				if d.Status != Review || d.Quantity != 1 || d.Orders[0].State != refunded || d.Orders[0].NetCents != 0 {
					t.Fatal(d)
				}
				f.balance(Balance{})
			}
		})
	}
}
