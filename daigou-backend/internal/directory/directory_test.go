package directory

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	m.Run()
}

func setup(t *testing.T) (Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { conn.Close() })
	models := append(catalog.Models(), media.Models()...)
	if err := db.AutoMigrate(append(models, &variant.SKU{}, &foundation.AuditLog{})...); err != nil {
		t.Fatal(err)
	}
	return Service{Files: media.New(t.TempDir(), "https://cdn.example")}, db
}

func insert(t *testing.T, db *gorm.DB, rows ...any) {
	t.Helper()
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
}

type operation func(*gin.Context, *gorm.DB) (any, error)

func invoke(db *gorm.DB, op operation, id, query, body string) (any, error) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/?"+query, strings.NewReader(body))
	c.Set("admin_id", uint64(7))
	c.Params = gin.Params{{Key: "id", Value: id}}
	return op(c, db)
}

func write(t *testing.T, db *gorm.DB, op operation, id, body string) any {
	t.Helper()
	result, err := invoke(db, op, id, "", body)
	if err != nil {
		t.Fatalf("id=%q body=%q: %v", id, body, err)
	}
	return result
}

func list[T any](t *testing.T, db *gorm.DB, op operation, query string, total int64) []T {
	t.Helper()
	result, err := invoke(db, op, "", query, "")
	if err != nil {
		t.Fatalf("query=%q: %v", query, err)
	}
	p := result.(catalog.Page)
	if p.Total != total {
		t.Fatalf("query=%q: total=%d, want %d", query, p.Total, total)
	}
	return *p.List.(*[]T)
}

func TestCategoriesAndTags(t *testing.T) {
	s, db := setup(t)
	first := write(t, db, s.CreateCategory, "", `{"name":"  水果  ","sort":3}`).(catalog.Category)
	if first.Name != "水果" {
		t.Fatalf("untrimmed name: %+v", first)
	}
	write(t, db, s.CreateCategory, "", `{"name":"海鲜","sort":1}`)
	write(t, db, s.CreateCategory, "", `{"name":"零食","sort":1}`)
	rows := list[catalog.Category](t, db, s.ListCategories, "page_size=2", 3)
	if len(rows) != 2 || rows[0].ID != 2 || rows[1].ID != 3 {
		t.Fatalf("unstable sort: %+v", rows)
	}
	rows = list[catalog.Category](t, db, s.PublicCategories, "page_size=2&page=2", 3)
	if len(rows) != 1 || rows[0].ID != first.ID {
		t.Fatalf("wrong second page: %+v", rows)
	}
	write(t, db, s.UpdateCategory, "1", `{"name":"鲜果","sort":0}`)
	rows = list[catalog.Category](t, db, s.PublicCategories, "", 3)
	if rows[0].Name != "鲜果" || rows[0].Sort != 0 {
		t.Fatalf("category update: %+v", rows)
	}
	write(t, db, s.DeleteCategory, "1", "")
	list[catalog.Category](t, db, s.ListCategories, "", 2)

	write(t, db, s.CreateTag, "", `{"name":"推荐"}`)
	write(t, db, s.CreateTag, "", `{"name":"特价"}`)
	if _, err := invoke(db, s.CreateTag, "", "", `{"name":"  推荐 "}`); err == nil {
		t.Fatal("duplicate tag was accepted")
	}
	write(t, db, s.UpdateTag, "2", `{"name":"新品"}`)
	tags := list[catalog.Tag](t, db, s.PublicTags, "page_size=1&page=2", 2)
	if len(tags) != 1 || tags[0].Name != "新品" {
		t.Fatalf("tag update: %+v", tags)
	}
	write(t, db, s.DeleteTag, "2", "")
	list[catalog.Tag](t, db, s.ListTags, "", 1)

	var logs []foundation.AuditLog
	if err := db.Order("id").Find(&logs).Error; err != nil {
		t.Fatal(err)
	}
	if len(logs) != 9 || logs[3].Action != "category.update" || !strings.Contains(logs[3].BeforeSummary, "水果") ||
		!strings.Contains(logs[3].AfterSummary, "鲜果") || logs[8].ActorID != 7 || logs[8].Action != "tag.delete" {
		t.Fatalf("unexpected audit history: %+v", logs)
	}
}

func TestInvalidRequests(t *testing.T) {
	s, db := setup(t)
	for _, tc := range []struct {
		name            string
		op              operation
		id, query, body string
		want            error
	}{
		{"blank", s.CreateTag, "", "", `{"name":" "}`, catalog.ErrInvalid},
		{"long", s.CreateCategory, "", "", `{"name":"` + strings.Repeat("茶", 65) + `"}`, catalog.ErrInvalid},
		{"unknown", s.CreateZone, "", "", `{"name":"A","enabled":true,"image_url":"URL"}`, catalog.ErrInvalid},
		{"missing enabled", s.CreateZone, "", "", `{"name":"A"}`, catalog.ErrInvalid},
		{"invalid path", s.DeleteTag, "0", "", "", catalog.ErrInvalid},
		{"missing category", s.UpdateCategory, "1", "", `{"name":"A"}`, gorm.ErrRecordNotFound},
		{"missing zone", s.PublicZone, "1", "", "", gorm.ErrRecordNotFound},
		{"invalid page", s.ListTags, "", "page=0", "", catalog.ErrInvalid},
		{"large page", s.PublicZones, "", "page_size=101", "", catalog.ErrInvalid},
		{"bad zone", s.Products, "", "zone_id=0", "", catalog.ErrInvalid},
		{"bad category", s.Products, "", "category_id=not_an_id", "", catalog.ErrInvalid},
		{"bad tag", s.Products, "", "tag_id=9223372036854775808", "", catalog.ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := invoke(db, tc.op, tc.id, tc.query, tc.body); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestProductReferencesSurviveSoftDelete(t *testing.T) {
	s, db := setup(t)
	insert(t, db,
		&catalog.Category{ID: 1}, &catalog.Tag{ID: 1}, &catalog.Zone{ID: 1},
		&catalog.Product{ID: 1, CategoryID: 1, ZoneID: 1},
		&catalog.ProductTag{TagID: 1, ProductID: 1},
	)
	for _, state := range []string{"unpublished", "soft deleted"} {
		t.Run(state, func(t *testing.T) {
			if state == "soft deleted" {
				if err := db.Delete(&catalog.Product{}, 1).Error; err != nil {
					t.Fatal(err)
				}
			}
			for name, op := range map[string]operation{
				"tag": s.DeleteTag, "category": s.DeleteCategory, "zone": s.DeleteZone,
			} {
				if _, err := invoke(db, op, "1", "", ""); !errors.Is(err, catalog.ErrConflict) {
					t.Fatalf("%s deletion: %v", name, err)
				}
			}
		})
	}
}

func assertImage(t *testing.T, db *gorm.DB, id uint64, refs int64, status string) {
	t.Helper()
	var f media.UploadFile
	if err := db.Take(&f, id).Error; err != nil {
		t.Fatal(err)
	}
	if f.ContentRefs != refs || f.Status != status {
		t.Fatalf("file %d: %+v, want refs=%d status=%s", id, f, refs, status)
	}
}

func TestZoneImagesAndVisibility(t *testing.T) {
	s, db := setup(t)
	insert(t, db, &[]media.UploadFile{
		{ID: 1, StorageKey: "a.png", Type: "image", Status: "temporary"},
		{ID: 2, StorageKey: "b.png", Type: "image", Status: "temporary"},
		{ID: 3, StorageKey: "c.mp4", Type: "video", Status: "temporary"},
	})
	const first = `{"name":"A","sort":5,"enabled":true,"image_file_id":1}`
	zone := write(t, db, s.CreateZone, "", first).(catalog.Zone)
	if zone.ImageURL != "https://cdn.example/a.png" {
		t.Fatalf("missing image: %+v", zone)
	}
	var stored catalog.Zone
	if err := db.Take(&stored, zone.ID).Error; err != nil || stored.ImageURL != "" || stored.ImageFileID != 1 {
		t.Fatalf("stored image: %+v, %v", stored, err)
	}
	write(t, db, s.UpdateZone, "1", first)
	assertImage(t, db, 1, 1, "bound")
	write(t, db, s.CreateZone, "", `{"name":"B","enabled":false,"image_file_id":1}`)
	assertImage(t, db, 1, 2, "bound")
	admin := list[catalog.Zone](t, db, s.ListZones, "", 2)
	public := list[catalog.Zone](t, db, s.PublicZones, "", 1)
	if len(admin) != 2 || admin[0].ID != 2 || len(public) != 1 || public[0].ID != 1 || public[0].ImageURL != zone.ImageURL {
		t.Fatalf("zone lists: %+v / %+v", admin, public)
	}
	if _, err := invoke(db, s.PublicZone, "2", "", ""); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("disabled zone: %v", err)
	}
	if _, err := invoke(db, s.UpdateZone, "1", "", `{"name":"A","enabled":true,"image_file_id":3}`); !errors.Is(err, catalog.ErrInvalid) {
		t.Fatalf("video as image: %v", err)
	}
	assertImage(t, db, 1, 2, "bound")
	write(t, db, s.UpdateZone, "1", `{"name":"A","enabled":true,"image_file_id":2}`)
	assertImage(t, db, 1, 1, "bound")
	assertImage(t, db, 2, 1, "bound")
	s.Files = media.New("", "/new-cdn")
	detail, err := invoke(db, s.PublicZone, "1", "", "")
	if err != nil || detail.(catalog.Zone).ImageURL != "/new-cdn/b.png" {
		t.Fatalf("current CDN: %+v, %v", detail, err)
	}
	write(t, db, s.UpdateZone, "1", `{"name":"A","enabled":false,"image_file_id":0}`)
	assertImage(t, db, 2, 0, "temporary")
	list[catalog.Zone](t, db, s.PublicZones, "", 0)
	write(t, db, s.DeleteZone, "2", "")
	assertImage(t, db, 1, 0, "temporary")
	list[catalog.Zone](t, db, s.ListZones, "", 1)
}

func TestZoneAuditFailureRollsBack(t *testing.T) {
	s, db := setup(t)
	insert(t, db, &media.UploadFile{ID: 1, StorageKey: "a.png", Type: "image", Status: "temporary"})
	write(t, db, s.CreateZone, "", `{"name":"A","enabled":true,"image_file_id":1}`)
	if err := db.Migrator().DropTable(&foundation.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke(db, s.UpdateZone, "1", "", `{"name":"B","enabled":false}`); err == nil {
		t.Fatal("update succeeded without audit")
	}
	if _, err := invoke(db, s.DeleteZone, "1", "", ""); err == nil {
		t.Fatal("delete succeeded without audit")
	}
	assertImage(t, db, 1, 1, "bound")
	rows := list[catalog.Zone](t, db, s.PublicZones, "", 1)
	if rows[0].Name != "A" || rows[0].ImageFileID != 1 {
		t.Fatalf("zone was changed: %+v", rows)
	}
}
