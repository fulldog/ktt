package media

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

// Minimal ISO BMFF fixture for MP4 signature detection and byte-range tests.
const mp4 = "\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isommp42\x00\x00\x00\x0cmdatdata"

func setup(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(append(Models(), &catalog.Product{}, &foundation.AuditLog{})...); err != nil {
		t.Fatal(err)
	}
	products := []catalog.Product{{ID: 1, Name: "first", Content: "unchanged"}, {ID: 2, Name: "second"}}
	if err := db.Create(&products).Error; err != nil {
		t.Fatal(err)
	}
	return New(t.TempDir(), ""), db
}

func pngBytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 1))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func contextFor(method, id, body string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(method, "/", strings.NewReader(body))
	c.Set("admin_id", uint64(7))
	c.Params = gin.Params{{Key: "id", Value: id}}
	return c
}

func multipartRequest(t *testing.T, field, name string, data []byte, count int) *gin.Context {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	for i := 0; i < count; i++ {
		part, err := writer.CreateFormFile(field, name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	c := contextFor("POST", "", buf.String())
	c.Request.Header.Set("Content-Type", writer.FormDataContentType())
	return c
}

func upload(t *testing.T, s *Service, db *gorm.DB, name string, data []byte) UploadResult {
	t.Helper()
	result, err := s.Upload(multipartRequest(t, "file", name, data, 1), db)
	if err != nil {
		t.Fatal(err)
	}
	file := result.(UploadResult)
	var row UploadFile
	if err := db.Take(&row, file.FileID).Error; err != nil {
		t.Fatal(err)
	}
	if row.UploaderID != 7 || row.Status != temporary || file.Size != int64(len(data)) || file.URL != "/media/"+row.StorageKey {
		t.Fatalf("unexpected upload: %+v, %+v", file, row)
	}
	return file
}

func replace(t *testing.T, s *Service, db *gorm.DB, id, body string) []Item {
	t.Helper()
	result, err := s.Replace(contextFor("PUT", id, body), db)
	if err != nil {
		t.Fatal(err)
	}
	var productID uint64
	if _, err := fmt.Sscan(id, &productID); err != nil {
		t.Fatal(err)
	}
	items, err := s.List(db, productID)
	if err != nil || items == nil || !slices.Equal(items, result.([]Item)) {
		t.Fatalf("List = %+v, %v; Replace = %+v", items, err, result)
	}
	return items
}

func TestArrangeAndProtectSharedFiles(t *testing.T) {
	s, db := setup(t)
	imageFile := upload(t, s, db, "photo.png", pngBytes(t))
	video := upload(t, s, db, "clip.mp4", []byte(mp4))
	body := fmt.Sprintf(`{"items":[{"file_id":%d,"usage":"detail"},{"file_id":%d,"usage":"cover"}]}`, video.FileID, imageFile.FileID)
	items := replace(t, s, db, "1", body)
	if len(items) != 2 || items[0].Sort != 1 || items[0].Type != "video" || items[0].Usage != detail ||
		items[1].Sort != 2 || items[1].Type != "image" || items[1].Usage != cover {
		t.Fatalf("wrong order or media types: %+v", items)
	}
	public, err := json.Marshal(items)
	if err != nil || bytes.Contains(public, []byte("storage_key")) || bytes.Contains(public, []byte("uploader")) ||
		bytes.Contains(public, []byte("status")) || bytes.Contains(public, []byte(s.local.Dir)) {
		t.Fatalf("public items: %s, %v", public, err)
	}
	cdn := New(s.local.Dir, "https://cdn.example/media/")
	list, err := cdn.List(db, 1)
	if err != nil || len(list) != 2 || list[0].URL != "https://cdn.example"+video.URL {
		t.Fatalf("CDN list: %+v, %v", list, err)
	}
	second := fmt.Sprintf(`{"items":[{"file_id":%d,"usage":"detail"}]}`, video.FileID)
	replace(t, s, db, "2", second)
	deleteVideo := func() error {
		_, err := s.Delete(contextFor("DELETE", fmt.Sprint(video.FileID), ""), db)
		return err
	}
	if err := deleteVideo(); !errors.Is(err, catalog.ErrConflict) {
		t.Fatalf("delete referenced: %v", err)
	}
	const clear = `{"items":[]}`
	if got := replace(t, s, db, "1", clear); len(got) != 0 {
		t.Fatalf("clear returned %+v", got)
	}
	remaining, err := s.List(db, 2)
	if err != nil || len(remaining) != 1 || remaining[0].FileID != video.FileID {
		t.Fatalf("other product changed: %+v, %v", remaining, err)
	}
	if err := deleteVideo(); !errors.Is(err, catalog.ErrConflict) {
		t.Fatalf("deleted another product's video: %v", err)
	}
	replace(t, s, db, "2", clear)
	if err := deleteVideo(); err != nil {
		t.Fatal(err)
	}
	if err := deleteVideo(); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("repeat delete: %v", err)
	}
	if _, err := s.Replace(contextFor("PUT", "1", body), db); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("bound deleted video: %v", err)
	}
	var product catalog.Product
	if err := db.Take(&product, 1).Error; err != nil || product.Content != "unchanged" {
		t.Fatalf("product changed: %+v, %v", product, err)
	}
	var audits int64
	if err := db.Model(&foundation.AuditLog{}).Where("actor_id = ?", 7).Count(&audits).Error; err != nil || audits != 7 {
		t.Fatalf("want two uploads, four replacements and one delete; got %d, %v", audits, err)
	}
}

func TestServeMedia(t *testing.T) {
	s, db := setup(t)
	video := upload(t, s, db, "clip.mp4", []byte(mp4))
	pngData := pngBytes(t)
	photo := upload(t, s, db, "photo.png", pngData)
	router := gin.New()
	router.GET("/media/:key", s.Serve)
	router.HEAD("/media/:key", s.Serve)
	fetch := func(method, url, byteRange string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, url, nil)
		req.Header.Set("Range", byteRange)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	if rec := fetch("GET", photo.URL, ""); rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), pngData) || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("image: %v", rec)
	}
	if rec := fetch("HEAD", video.URL, ""); rec.Code != 200 || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != fmt.Sprint(len(mp4)) {
		t.Fatalf("HEAD: %v", rec)
	}
	if rec := fetch("GET", video.URL, "bytes=4-7"); rec.Code != 206 || rec.Body.String() != "ftyp" || rec.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("range: %v", rec)
	}
	if rec := fetch("GET", video.URL, "bytes=999-"); rec.Code != 416 {
		t.Fatalf("bad range: %v", rec)
	}
	if _, err := s.Delete(contextFor("DELETE", fmt.Sprint(video.FileID), ""), db); err != nil {
		t.Fatal(err)
	}
	if rec := fetch("GET", video.URL, ""); rec.Code != 404 {
		t.Fatalf("deleted file: %v", rec)
	}
}

func TestInvalidReplacementPreservesOrder(t *testing.T) {
	s, db := setup(t)
	upload(t, s, db, "photo.png", pngBytes(t))
	upload(t, s, db, "video.mp4", []byte(mp4))
	before := replace(t, s, db, "1", `{"items":[{"file_id":1,"usage":"cover"}]}`)
	for _, tc := range []struct {
		name, id, body string
		want           error
	}{
		{"missing items", "1", `{}`, catalog.ErrInvalid},
		{"null items", "1", `{"items":null}`, catalog.ErrInvalid},
		{"extra field", "1", `{"items":[],"content":"bad"}`, catalog.ErrInvalid},
		{"extra value", "1", `{"items":[]} {}`, catalog.ErrInvalid},
		{"bad product", "0", `{"items":[]}`, catalog.ErrInvalid},
		{"missing product", "99", `{"items":[]}`, gorm.ErrRecordNotFound},
		{"missing file", "1", `{"items":[{"file_id":91,"usage":"cover"}]}`, gorm.ErrRecordNotFound},
		{"bad file ID", "1", `{"items":[{"file_id":0,"usage":"cover"}]}`, catalog.ErrInvalid},
		{"bad usage", "1", `{"items":[{"file_id":1,"usage":"other"}]}`, catalog.ErrInvalid},
		{"duplicate file", "1", `{"items":[{"file_id":1,"usage":"cover"},{"file_id":1,"usage":"detail"}]}`, catalog.ErrInvalid},
		{"video cover", "1", `{"items":[{"file_id":2,"usage":"cover"}]}`, catalog.ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.Replace(contextFor("PUT", tc.id, tc.body), db); !errors.Is(err, tc.want) {
				t.Fatalf("expected %v, got %v", tc.want, err)
			}
			if after, err := s.List(db, 1); err != nil || !slices.Equal(before, after) {
				t.Fatalf("previous arrangement lost: %v, %v", after, err)
			}
		})
	}
}

func TestUploadValidationAndAuditRollback(t *testing.T) {
	s, db := setup(t)
	data := pngBytes(t)
	oversized := multipartRequest(t, "file", "pic.png", data, 1)
	oversized.Request.ContentLength = maxRequestSize + 1
	chunked := multipartRequest(t, "file", "pic.png", data, 1)
	chunked.Request.ContentLength = -1
	// The epilogue arrives after the last boundary, with no Content-Length.
	chunked.Request.Body = io.NopCloser(io.MultiReader(chunked.Request.Body, io.LimitReader(zeroReader{}, maxRequestSize)))
	for name, c := range map[string]*gin.Context{
		"oversized":     oversized,
		"chunked":       chunked,
		"not multipart": contextFor("POST", "", ""),
		"wrong field":   multipartRequest(t, "photo", "pic.png", data, 1),
		"duplicate":     multipartRequest(t, "file", "pic.png", data, 2),
		"invalid type":  multipartRequest(t, "file", "pic.png", []byte("bad"), 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := s.Upload(c, db); !errors.Is(err, catalog.ErrInvalid) {
				t.Fatalf("expected invalid, got %v", err)
			}
		})
	}
	if err := db.Migrator().DropTable(&foundation.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Upload(multipartRequest(t, "file", "image.png", data, 1), db); err == nil {
		t.Fatal("upload succeeded without audit")
	}
	var files int64
	if err := db.Model(&UploadFile{}).Count(&files).Error; err != nil || files != 0 {
		t.Fatalf("unexpected rows: %d, %v", files, err)
	}
	if entries, err := os.ReadDir(s.local.Dir); err != nil || len(entries) != 0 {
		t.Fatalf("orphaned files: %v, %v", entries, err)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestAuditFailurePreservesBindingAndFile(t *testing.T) {
	s, db := setup(t)
	photo := upload(t, s, db, "photo.png", pngBytes(t))
	video := upload(t, s, db, "clip.mp4", []byte(mp4))
	before := replace(t, s, db, "1", `{"items":[{"file_id":1,"usage":"cover"}]}`)
	if err := db.Migrator().DropTable(&foundation.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Replace(contextFor("PUT", "1", `{"items":[]}`), db); err == nil {
		t.Fatal("replacement succeeded without audit")
	}
	if after, err := s.List(db, 1); err != nil || !slices.Equal(before, after) || before[0].FileID != photo.FileID {
		t.Fatalf("lost binding after rollback: %v, %v", after, err)
	}
	if _, err := s.Delete(contextFor("DELETE", fmt.Sprint(video.FileID), ""), db); err == nil {
		t.Fatal("deletion succeeded without audit")
	}
	var row UploadFile
	if err := db.Take(&row, video.FileID).Error; err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.local.Serve(rec, httptest.NewRequest("GET", video.URL, nil), row.StorageKey)
	if rec.Code != 200 || rec.Body.String() != mp4 {
		t.Fatal("lost video after rollback")
	}
}
