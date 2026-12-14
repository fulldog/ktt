package variant

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

type endpoint func(*gin.Context, *gorm.DB) (any, error)

func setup(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1) // same as store.Open in local mode
	t.Cleanup(func() { pool.Close() })
	if err := db.AutoMigrate(append(Models(), &catalog.Product{}, &foundation.AuditLog{})...); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&catalog.Product{ID: 1, Name: "苹果"}).Error; err != nil {
		t.Fatal(err)
	}
	return db
}

func call(db *gorm.DB, fn endpoint, id uint64, body string) (any, error) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatUint(id, 10)}}
	c.Request = httptest.NewRequest("POST", "/", strings.NewReader(body))
	c.Set("admin_id", uint64(7))
	return fn(c, db.WithContext(c.Request.Context()))
}

func must(t *testing.T, db *gorm.DB, fn endpoint, id uint64, body string) any {
	t.Helper()
	data, err := call(db, fn, id, body)
	if err != nil {
		t.Fatalf("id=%d body=%s: %v", id, body, err)
	}
	return data
}

func reject(t *testing.T, db *gorm.DB, fn endpoint, id uint64, body string, want error) {
	t.Helper()
	if _, err := call(db, fn, id, body); !errors.Is(err, want) {
		t.Fatalf("id=%d body=%s: got %v, want %v", id, body, err, want)
	}
}

func TestCombinationsAndIndependentAdjustments(t *testing.T) {
	db := setup(t)
	color := must(t, db, CreateGroup, 1, `{"name":" 颜色 "}`).(SpecGroup)
	size := must(t, db, CreateGroup, 1, `{"name":"大小"}`).(SpecGroup)
	red := must(t, db, CreateValue, color.ID, `{"value":"红"}`).(SpecValue)
	must(t, db, CreateValue, color.ID, `{"value":"青"}`)
	if rows := must(t, db, ListSKUs, 1, "").([]SKUView); len(rows) != 0 {
		t.Fatal("incomplete combinations visible")
	}
	small := must(t, db, CreateValue, size.ID, `{"value":"小"}`).(SpecValue)
	must(t, db, CreateValue, size.ID, `{"value":"大"}`)
	rows := must(t, db, ListSKUs, 1, "").([]SKUView)
	if len(rows) != 4 {
		t.Fatalf("want 2*2 combinations, got %v", rows)
	}
	if rows[0].SpecKey != fmt.Sprintf("|%d:%d|%d:%d|", color.ID, red.ID, size.ID, small.ID) {
		t.Fatal("unexpected key", rows[0].SpecKey)
	}
	for _, row := range rows {
		if row.PriceCents != 0 || row.Available != 0 || row.Version != 1 {
			t.Fatal("unexpected default", row)
		}
	}
	rows[0] = must(t, db, UpdateSKU, rows[0].ID, `{"version":1,"price_cents":120,"available":9}`).(SKUView)
	rows[1] = must(t, db, UpdateSKU, rows[1].ID, `{"version":1,"price_cents":220,"available":3}`).(SKUView)
	must(t, db, UpdateGroup, color.ID, `{"name":"果色"}`)
	must(t, db, UpdateValue, red.ID, `{"value":"红色"}`)
	groups := must(t, db, ListGroups, 1, "").([]GroupView)
	if len(groups) != 2 || groups[0].Name != "果色" || len(groups[0].Values) != 2 ||
		groups[0].Values[0].Value != "红色" {
		t.Fatal("renamed labels not visible", groups)
	}
	must(t, db, CreateValue, size.ID, `{"value":"中"}`)
	updated, err := SKUs(db, 1)
	if err != nil || len(updated) != 6 || !slices.Equal(rows, updated[:4]) {
		t.Fatalf("existing SKU identity or balances changed: %v %v", updated, err)
	}
	reject(t, db, DeleteGroup, color.ID, "", catalog.ErrConflict)
	reject(t, db, DeleteValue, red.ID, "", catalog.ErrConflict)
	if err := db.Model(&catalog.Product{}).Where("id = ?", 1).Update("published", true).Error; err != nil {
		t.Fatal(err)
	}
	reject(t, db, CreateGroup, 1, `{"name":"品种"}`, catalog.ErrConflict)
	reject(t, db, UpdateGroup, size.ID, `{"name":"尺寸"}`, catalog.ErrConflict)
	reject(t, db, CreateValue, size.ID, `{"value":"特大"}`, catalog.ErrConflict)
	reject(t, db, UpdateValue, red.ID, `{"value":"粉"}`, catalog.ErrConflict)
	a := must(t, db, UpdateSKU, rows[0].ID, `{"version":2,"available":0}`).(SKUView)
	b := must(t, db, UpdateSKU, rows[1].ID, `{"version":2,"price_cents":330}`).(SKUView)
	updated = must(t, db, ListSKUs, 1, "").([]SKUView)
	if a.PriceCents != 120 || a.Available != 0 || b.PriceCents != 330 || b.Available != 3 ||
		a.Version != 3 || b.Version != 3 || updated[0] != a || updated[1] != b {
		t.Fatal("SKU changes not independent", updated)
	}
	var events []StockLedger
	if err := db.Order("id").Find(&events).Error; err != nil || len(events) != 4 ||
		events[2].DeltaAvailable != -9 || events[3].DeltaAvailable != 0 ||
		events[3].PriceCentsAfter != 330 || events[3].SourceID != 7 {
		t.Fatalf("bad ledger: %+v, %v", events, err)
	}
}

func TestNewDimensionPreservesHistoryAndRejectsStock(t *testing.T) {
	db := setup(t)
	g := must(t, db, CreateGroup, 1, `{"name":"颜色"}`).(SpecGroup)
	v := must(t, db, CreateValue, g.ID, `{"value":"红"}`).(SpecValue)
	row := must(t, db, ListSKUs, 1, "").([]SKUView)[0]
	must(t, db, UpdateSKU, row.ID, `{"version":1,"price_cents":500,"available":4}`)
	const body = `{"name":"大小"}`
	reject(t, db, CreateGroup, 1, body, catalog.ErrConflict)
	if err := db.Model(&SKU{}).Where("id = ?", row.ID).Update("frozen", 2).Error; err != nil {
		t.Fatal(err)
	}
	row = must(t, db, UpdateSKU, row.ID, `{"version":2,"available":0}`).(SKUView)
	reject(t, db, CreateGroup, 1, body, catalog.ErrConflict)
	if err := db.Model(&SKU{}).Where("id = ?", row.ID).Update("frozen", 0).Error; err != nil {
		t.Fatal(err)
	}
	empty := must(t, db, CreateGroup, 1, body).(SpecGroup)
	if rows := must(t, db, ListSKUs, 1, "").([]SKUView); len(rows) != 0 {
		t.Fatal("old SKU still visible", rows)
	}
	reject(t, db, DeleteValue, v.ID, "", catalog.ErrConflict)
	reject(t, db, UpdateSKU, row.ID, `{"version":3,"available":8}`, catalog.ErrConflict)
	must(t, db, DeleteGroup, empty.ID, "")
	if restored := must(t, db, ListSKUs, 1, "").([]SKUView); len(restored) != 1 || restored[0] != row {
		t.Fatal("removing an empty group failed to restore SKU", restored)
	}
	size := must(t, db, CreateGroup, 1, body).(SpecGroup)
	must(t, db, CreateValue, size.ID, `{"value":"大"}`)
	rows := must(t, db, ListSKUs, 1, "").([]SKUView)
	if len(rows) != 1 || rows[0].ID == row.ID || rows[0].PriceCents != 0 {
		t.Fatal("new combination reused a historical SKU", rows)
	}
	var old SKU
	if err := db.Take(&old, row.ID).Error; err != nil || old.Active || old.SKUView != row {
		t.Fatalf("lost historical SKU: %+v %v", old, err)
	}
	var count int64
	if err := db.Model(&StockLedger{}).Where("sku_id = ?", row.ID).Count(&count).Error; err != nil || count != 2 {
		t.Fatal("lost historical adjustments", count, err)
	}
}

func TestConcurrentVersionAndRollback(t *testing.T) {
	db := setup(t)
	g := must(t, db, CreateGroup, 1, `{"name":"大小"}`).(SpecGroup)
	must(t, db, CreateValue, g.ID, `{"value":"大"}`)
	row := must(t, db, ListSKUs, 1, "").([]SKUView)[0]
	const workers = 12
	start := make(chan struct{})
	results := make(chan error, workers)
	for i := 1; i <= workers; i++ {
		go func(n int) {
			<-start
			_, err := call(db, UpdateSKU, row.ID, fmt.Sprintf(`{"version":1,"available":%d}`, n))
			results <- err
		}(i)
	}
	close(start)
	var wins int
	for i := 0; i < workers; i++ {
		if err := <-results; err == nil {
			wins++
		} else if !errors.Is(err, catalog.ErrConflict) {
			t.Fatal(err)
		}
	}
	winner := must(t, db, ListSKUs, 1, "").([]SKUView)[0]
	if wins != 1 || winner.Version != 2 || winner.Available <= 0 {
		t.Fatalf("%d successful updates, SKU=%+v", wins, winner)
	}
	var audits []foundation.AuditLog
	if err := db.Where("action = ?", "sku.update").Find(&audits).Error; err != nil ||
		len(audits) != 1 || audits[0].ActorID != 7 || audits[0].ObjectID != row.ID {
		t.Fatalf("bad audit: %+v, %v", audits, err)
	}
	// Inject a failure after both UPDATE and ledger INSERT, in the test DB only.
	if err := db.Migrator().DropTable(&foundation.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	if _, err := call(db, UpdateSKU, row.ID, `{"version":2,"available":100}`); err == nil {
		t.Fatal("adjustment without audit succeeded")
	}
	if after := must(t, db, ListSKUs, 1, "").([]SKUView)[0]; after != winner {
		t.Fatal("adjustment not rolled back", after)
	}
	var events []StockLedger
	if err := db.Find(&events).Error; err != nil || len(events) != 1 || events[0].AvailableAfter != winner.Available {
		t.Fatalf("ledger not transactional: %+v %v", events, err)
	}
}

func TestValidationLimitsAndUnreferencedDeletes(t *testing.T) {
	db := setup(t)
	reject(t, db, ListGroups, 0, "", catalog.ErrInvalid)
	reject(t, db, ListSKUs, 99, "", gorm.ErrRecordNotFound)
	reject(t, db, CreateGroup, 1, `{"name":"   "}`, catalog.ErrInvalid)
	reject(t, db, CreateGroup, 1, `{"name":"`+strings.Repeat("红", 65)+`"}`, catalog.ErrInvalid)
	for _, body := range []string{
		`{}`, `{"version":1}`, `{"available":0}`, `{"version":0,"available":1}`,
		`{"version":1,"price_cents":0}`, `{"version":1,"price_cents":1.5}`,
		`{"version":1,"available":-1}`, `{"version":1,"available":0,"frozen":2}`,
	} {
		reject(t, db, UpdateSKU, 1, body, catalog.ErrInvalid)
	}
	a := must(t, db, CreateGroup, 1, `{"name":"A"}`).(SpecGroup)
	b := must(t, db, CreateGroup, 1, `{"name":"B"}`).(SpecGroup)
	v := must(t, db, CreateValue, a.ID, `{"value":"unreferenced"}`).(SpecValue)
	must(t, db, DeleteValue, v.ID, "")
	reject(t, db, DeleteValue, v.ID, "", gorm.ErrRecordNotFound)
	for i := 1; i <= 16; i++ {
		body := fmt.Sprintf(`{"value":"%d"}`, i)
		must(t, db, CreateValue, a.ID, body)
		must(t, db, CreateValue, b.ID, body)
	}
	reject(t, db, CreateValue, a.ID, `{"value":"17"}`, catalog.ErrConflict)
	groups, err := Groups(db, 1)
	if err != nil || len(groups) != 2 || len(groups[0].Values) != 16 {
		t.Fatalf("overflowing value not rolled back: %v %v", groups, err)
	}
	if rows := must(t, db, ListSKUs, 1, "").([]SKUView); len(rows) != 256 {
		t.Fatal("combination count", len(rows))
	}
}

func TestUniqueConstraintsAndReadOnlyLists(t *testing.T) {
	db := setup(t)
	g := must(t, db, CreateGroup, 1, `{"name":"尺寸"}`).(SpecGroup)
	must(t, db, CreateValue, g.ID, `{"value":"大"}`)
	if _, err := call(db, CreateGroup, 1, `{"name":" 尺寸 "}`); err == nil {
		t.Fatal("duplicate group accepted")
	}
	if _, err := call(db, CreateValue, g.ID, `{"value":"大"}`); err == nil {
		t.Fatal("duplicate value accepted")
	}
	row := must(t, db, ListSKUs, 1, "").([]SKUView)[0]
	dup := SKU{SKUView: SKUView{ProductID: 1, SpecKey: row.SpecKey, Version: 1}}
	if err := db.Create(&dup).Error; err == nil {
		t.Fatal("duplicate SKU accepted")
	}
	event := StockLedger{SKUID: row.ID, EventNo: fmt.Sprintf("sku-adjust:%d:2", row.ID)}
	if err := db.Create(&event).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := call(db, UpdateSKU, row.ID, `{"version":1,"available":5}`); err == nil {
		t.Fatal("duplicate ledger event accepted")
	}
	if err := db.Exec("PRAGMA query_only = ON").Error; err != nil {
		t.Fatal(err)
	}
	groups := must(t, db, ListGroups, 1, "").([]GroupView)
	rows := must(t, db, ListSKUs, 1, "").([]SKUView)
	if len(groups) != 1 || len(groups[0].Values) != 1 || len(rows) != 1 || rows[0] != row {
		t.Fatalf("duplicate writes not rolled back: %v %v", groups, rows)
	}
}
