package home

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
)

type operation func(*gin.Context, *gorm.DB) (any, error)

func setup(t *testing.T) (Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger:  logger.Default.LogMode(logger.Silent),
		NowFunc: func() time.Time { return time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { pool.Close() })
	models := append(Models(), media.Models()...)
	models = append(models, &catalog.Zone{}, &catalog.Product{}, &foundation.AuditLog{})
	if err := db.AutoMigrate(models...); err != nil {
		t.Fatal(err)
	}
	files := []media.UploadFile{
		{ID: 1, Type: "image", Status: "temporary", StorageKey: "a.jpg"},
		{ID: 2, Type: "image", Status: "temporary", StorageKey: "b.jpg"},
		{ID: 3, Type: "video", Status: "temporary", StorageKey: "v.mp4"},
		{ID: 4, Type: "image", Status: "deleted", StorageKey: "c.jpg"},
	}
	if err := db.Create(&files).Error; err != nil {
		t.Fatal(err)
	}
	return Service{Files: media.New("", "https://cdn.test")}, db
}

func contextFor(id, query, body string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/?"+query, strings.NewReader(body))
	c.Set("admin_id", uint64(7))
	c.Params = gin.Params{{Key: "id", Value: id}}
	return c
}

func call(t *testing.T, db *gorm.DB, op operation, id, body string) any {
	t.Helper()
	data, err := op(contextFor(id, "", body), db)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Check the JSON list shape and ordering regardless of the concrete slice type.
func checkPage(t *testing.T, db *gorm.DB, op operation, query string, total int64, ids ...uint64) {
	t.Helper()
	data, err := op(contextFor("", query, ""), db)
	if err != nil {
		t.Fatal(err)
	}
	page := data.(catalog.Page)
	raw, err := json.Marshal(page.List)
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		ID       uint64 `json:"id"`
		FileID   uint64 `json:"file_id"`
		ImageURL string `json:"image_url"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	got := make([]uint64, len(rows))
	for i, row := range rows {
		got[i] = row.ID
		if row.FileID != 0 && !strings.HasPrefix(row.ImageURL, "https://cdn.test/") {
			t.Fatalf("missing image URL for file %d: %s", row.FileID, raw)
		}
	}
	if rows == nil || page.Total != total || !slices.Equal(got, ids) {
		t.Fatalf("got total=%d list=%s, want total=%d ids=%v", page.Total, raw, total, ids)
	}
}

func checkFile(t *testing.T, db *gorm.DB, id uint64, refs int64, status string) {
	t.Helper()
	var file media.UploadFile
	if err := db.Take(&file, id).Error; err != nil {
		t.Fatal(err)
	}
	if file.ContentRefs != refs || file.Status != status {
		t.Fatalf("file %d: got %d/%s, want %d/%s", id, file.ContentRefs, file.Status, refs, status)
	}
}

func TestBannerWindowAndOrder(t *testing.T) {
	s, db := setup(t)
	const active = `{"file_id":1,"target_type":"none","published":true,"sort":2,"starts_at":"2026-12-14T08:00:00+08:00","ends_at":"2026-12-14T01:00:00Z"}`
	b := call(t, db, s.CreateBanner, "", active).(Banner)
	if b.ImageURL != "https://cdn.test/a.jpg" || b.EndsAt.Format(time.RFC3339) != "2026-12-14T09:00:00+08:00" {
		t.Fatalf("unexpected response: %+v", b)
	}
	call(t, db, s.CreateBanner, "", `{"file_id":1,"target_type":"none","published":true,"sort":2}`)
	call(t, db, s.CreateBanner, "", `{"file_id":2,"target_type":"none","published":true,"sort":1}`)
	call(t, db, s.CreateBanner, "", `{"file_id":1,"target_type":"none","published":false}`)
	checkPage(t, db, s.ListBanners, "", 4, 4, 3, 1, 2)
	checkPage(t, db, s.PublicBanners, "", 3, 3, 1, 2)
	checkPage(t, db, s.PublicBanners, "page_size=1&page=2", 3, 1)
	for _, tc := range []struct {
		name  string
		delta time.Duration
		ids   []uint64
	}{
		{"before start", -time.Millisecond, []uint64{3, 2}},
		{"just before end", time.Hour - time.Millisecond, []uint64{3, 1, 2}},
		{"at end", time.Hour, []uint64{3, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := db.Session(&gorm.Session{NowFunc: func() time.Time { return db.NowFunc().Add(tc.delta) }})
			checkPage(t, at, s.PublicBanners, "", int64(len(tc.ids)), tc.ids...)
		})
	}
	call(t, db, s.UpdateBanner, "1", `{"file_id":1,"target_type":"none","sort":0,"published":false}`)
	checkPage(t, db, s.PublicBanners, "", 2, 3, 2)
	checkPage(t, db, s.ListBanners, "", 4, 1, 4, 3, 2)
	var saved Banner
	if err := db.Take(&saved, 1).Error; err != nil || saved.StartsAt != nil || saved.EndsAt != nil {
		t.Fatalf("time limits not cleared: %+v, err=%v", saved, err)
	}
	checkFile(t, db, 1, 3, "bound")
}

func TestNoticeLifecycle(t *testing.T) {
	s, db := setup(t)
	const guide = `{"kind":"guide","title":" 代购说明 ","content":"内容","sort":2,"published":true}`
	const draft = `{"kind":"notice","title":"预告","content":"草稿正文","sort":0,"published":false}`
	call(t, db, s.CreateNotice, "", guide)
	call(t, db, s.CreateNotice, "", draft)
	call(t, db, s.CreateNotice, "", `{"kind":"notice","title":"通知","content":"正文","sort":1,"published":true}`)
	checkPage(t, db, s.ListNotices, "", 3, 2, 3, 1)
	checkPage(t, db, s.PublicNotices, "", 2, 3, 1)
	checkPage(t, db, s.PublicNotices, "kind=guide", 1, 1)
	if _, err := s.PublicNotice(contextFor("2", "", ""), db); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("draft detail: %v", err)
	}
	call(t, db, s.UpdateNotice, "2", guide)
	n := call(t, db, s.PublicNotice, "2", "").(Notice)
	if n.Kind != "guide" || n.Title != "代购说明" || n.Content != "内容" {
		t.Fatalf("unexpected detail: %+v", n)
	}
	checkPage(t, db, s.PublicNotices, "page=2&page_size=2", 3, 2)
	call(t, db, s.UpdateNotice, "1", draft)
	checkPage(t, db, s.PublicNotices, "", 2, 3, 2)
	call(t, db, s.DeleteNotice, "2", "")
	checkPage(t, db, s.ListNotices, "", 2, 1, 3)
	checkPage(t, db, s.PublicNotices, "", 1, 3)
	if _, err := s.PublicNotice(contextFor("2", "", ""), db); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("deleted detail: %v", err)
	}
	var logs []foundation.AuditLog
	if err := db.Where("object_type = ? AND actor_id = ?", "notice", 7).Order("id").Find(&logs).Error; err != nil {
		t.Fatal(err)
	}
	if len(logs) != 6 || logs[3].Action != "notice.update" || logs[3].BeforeSummary == logs[3].AfterSummary ||
		strings.Contains(logs[3].BeforeSummary, "草稿正文") || logs[5].Action != "notice.delete" {
		t.Fatalf("unexpected audits: %+v", logs)
	}
}

func TestBannerTargetsFollowVisibilityBeforePagination(t *testing.T) {
	s, db := setup(t)
	z := catalog.Zone{ID: 1, Enabled: true}
	p := catalog.Product{ID: 1, ZoneID: z.ID, Published: true}
	if err := db.Create(&z).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	call(t, db, s.CreateNotice, "", `{"kind":"notice","title":"预告","content":"正文"}`)
	for _, target := range []string{"zone", "product", "notice"} {
		call(t, db, s.CreateBanner, "", fmt.Sprintf(`{"file_id":1,"target_type":%q,"target_id":1,"published":true}`, target))
	}
	call(t, db, s.CreateBanner, "", `{"file_id":1,"target_type":"none","published":true}`)
	checkPage(t, db, s.PublicBanners, "", 3, 1, 2, 4)
	call(t, db, s.UpdateNotice, "1", `{"kind":"notice","title":"通知","content":"正文","published":true}`)
	checkPage(t, db, s.PublicBanners, "", 4, 1, 2, 3, 4)
	call(t, db, s.UpdateBanner, "3", `{"file_id":1,"target_type":"notice","target_id":1,"published":false}`)
	checkPage(t, db, s.PublicBanners, "", 3, 1, 2, 4)
	call(t, db, s.UpdateBanner, "3", `{"file_id":1,"target_type":"notice","target_id":1,"published":true,"starts_at":"2026-12-14T08:00:00+08:00"}`)
	if err := db.Model(&z).Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	checkPage(t, db, s.PublicBanners, "page_size=1", 2, 3)
	if err := db.Model(&z).Update("enabled", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&p).Update("published", false).Error; err != nil {
		t.Fatal(err)
	}
	checkPage(t, db, s.PublicBanners, "", 3, 1, 3, 4)
	if err := db.Model(&p).Update("published", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&p).Error; err != nil {
		t.Fatal(err)
	}
	call(t, db, s.DeleteNotice, "1", "")
	checkPage(t, db, s.PublicBanners, "", 2, 1, 4)
	if err := db.Delete(&z).Error; err != nil {
		t.Fatal(err)
	}
	checkPage(t, db, s.PublicBanners, "", 1, 4)
	checkPage(t, db, s.ListBanners, "", 4, 1, 2, 3, 4)
	call(t, db, s.UpdateBanner, "1", `{"file_id":1,"target_type":"zone","target_id":1,"published":false}`)
	call(t, db, s.UpdateBanner, "1", `{"file_id":1,"target_type":"none","target_id":0,"published":true}`)
	checkPage(t, db, s.PublicBanners, "", 2, 1, 4)
}

func TestBannerImageLifecycleAndRollback(t *testing.T) {
	s, db := setup(t)
	const first = `{"file_id":1,"target_type":"none","published":true}`
	const second = `{"file_id":2,"target_type":"none","published":true}`
	call(t, db, s.CreateBanner, "", first)
	call(t, db, s.CreateBanner, "", first)
	checkFile(t, db, 1, 2, "bound")
	b := call(t, db, s.UpdateBanner, "1", second).(Banner)
	if b.ImageURL != "https://cdn.test/b.jpg" {
		t.Fatalf("wrong replacement URL: %q", b.ImageURL)
	}
	checkFile(t, db, 1, 1, "bound")
	checkFile(t, db, 2, 1, "bound")
	call(t, db, s.DeleteBanner, "2", "")
	checkFile(t, db, 1, 0, "temporary")
	checkPage(t, db, s.ListBanners, "", 1, 1)
	checkPage(t, db, s.PublicBanners, "", 1, 1)
	if _, err := s.DeleteBanner(contextFor("2", "", ""), db); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	// Force a late failure after the file and owner changes.
	if err := db.Migrator().DropTable(&foundation.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateBanner(contextFor("1", "", first), db); err == nil {
		t.Fatal("replacement committed without an audit")
	}
	if _, err := s.DeleteBanner(contextFor("1", "", ""), db); err == nil {
		t.Fatal("withdrawal committed without an audit")
	}
	checkFile(t, db, 1, 0, "temporary")
	checkFile(t, db, 2, 1, "bound")
	var saved Banner
	if err := db.Take(&saved, 1).Error; err != nil || saved.FileID != 2 {
		t.Fatalf("owner not rolled back: %+v, err=%v", saved, err)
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
		{"invalid id", s.PublicNotice, "0", "", "", catalog.ErrInvalid},
		{"unknown notice", s.DeleteNotice, "99", "", "", gorm.ErrRecordNotFound},
		{"unknown banner", s.UpdateBanner, "99", "", `{"file_id":1,"target_type":"none"}`, gorm.ErrRecordNotFound},
		{"pagination", s.PublicBanners, "", "page_size=101", "", catalog.ErrInvalid},
		{"kind filter", s.PublicNotices, "", "kind=other", "", catalog.ErrInvalid},
		{"kind", s.CreateNotice, "", "", `{"kind":"other","title":"a","content":"b"}`, catalog.ErrInvalid},
		{"empty title", s.CreateNotice, "", "", `{"kind":"guide","title":" ","content":"b"}`, catalog.ErrInvalid},
		{"long content", s.CreateNotice, "", "", `{"kind":"notice","title":"a","content":"` + strings.Repeat("字", 8001) + `"}`, catalog.ErrInvalid},
		{"unknown field", s.CreateBanner, "", "", `{"file_id":1,"target_type":"none","url":"https://example.com"}`, catalog.ErrInvalid},
		{"external target", s.CreateBanner, "", "", `{"file_id":1,"target_type":"url","target_id":1}`, catalog.ErrInvalid},
		{"missing target id", s.CreateBanner, "", "", `{"file_id":1,"target_type":"zone"}`, catalog.ErrInvalid},
		{"none with id", s.CreateBanner, "", "", `{"file_id":1,"target_type":"none","target_id":1}`, catalog.ErrInvalid},
		{"missing target", s.CreateBanner, "", "", `{"file_id":1,"target_type":"product","target_id":88}`, gorm.ErrRecordNotFound},
		{"bad time", s.CreateBanner, "", "", `{"file_id":1,"target_type":"none","starts_at":"2026-12-13"}`, catalog.ErrInvalid},
		{"empty window", s.CreateBanner, "", "", `{"file_id":1,"target_type":"none","starts_at":"2026-12-14T08:00:00+08:00","ends_at":"2026-12-14T00:00:00Z"}`, catalog.ErrInvalid},
		{"negative sort", s.CreateBanner, "", "", `{"file_id":1,"target_type":"none","sort":-1}`, catalog.ErrInvalid},
		{"zero file", s.CreateBanner, "", "", `{"file_id":0,"target_type":"none"}`, catalog.ErrInvalid},
		{"video", s.CreateBanner, "", "", `{"file_id":3,"target_type":"none"}`, catalog.ErrInvalid},
		{"unavailable file", s.CreateBanner, "", "", `{"file_id":4,"target_type":"none"}`, catalog.ErrConflict},
		{"missing file", s.CreateBanner, "", "", `{"file_id":5,"target_type":"none"}`, gorm.ErrRecordNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.op(contextFor(tc.id, tc.query, tc.body), db); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	checkFile(t, db, 1, 0, "temporary")
	checkPage(t, db, s.ListBanners, "", 0)
	checkPage(t, db, s.ListNotices, "", 0)
}
