package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/fulldog/ktt/daigou-backend/internal/admin"
	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/config"
	"github.com/fulldog/ktt/daigou-backend/internal/directory"
	"github.com/fulldog/ktt/daigou-backend/internal/home"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/product"
	"github.com/fulldog/ktt/daigou-backend/internal/store"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

type productAPI struct {
	base   string
	client *http.Client
	token  string
}

func (a productAPI) send(t *testing.T, method, path, mime string, body io.Reader, want int, dst any) {
	t.Helper()
	req, err := http.NewRequest(method, a.base+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mime)
	if a.token != "" && strings.HasPrefix(path, "/admin/") {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	res, err := a.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var result struct {
		Code  int             `json:"code"`
		Trace string          `json:"trace_id"`
		Data  json.RawMessage `json:"data"`
	}
	code := 0
	if want != 200 {
		code = want*100 + 1
	}
	if err := json.NewDecoder(res.Body).Decode(&result); err != nil || res.StatusCode != want ||
		result.Code != code || result.Trace == "" || result.Trace != res.Header.Get("X-Request-ID") {
		t.Fatalf("%s %s: got %d code=%d, want %d: %v", method, path, res.StatusCode, result.Code, want, err)
	}
	if dst != nil {
		if err := json.Unmarshal(result.Data, dst); err != nil {
			t.Fatal(err)
		}
	}
}

func (a productAPI) call(t *testing.T, method, path, body string, want int, dst any) {
	t.Helper()
	a.send(t, method, path, "application/json", strings.NewReader(body), want, dst)
}

func (a productAPI) uploadCover(t *testing.T) media.UploadResult {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	file, err := form.CreateFormFile("file", "cover.png")
	if err != nil {
		t.Fatal(err)
	}
	// A real PNG larger than the JSON limit exercises the multipart exception.
	encoder := png.Encoder{CompressionLevel: png.NoCompression}
	if err := encoder.Encode(file, image.NewRGBA(image.Rect(0, 0, 128, 128))); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	var upload media.UploadResult
	a.send(t, "POST", "/admin/v1/uploads", form.FormDataContentType(), &body, 200, &upload)
	if upload.Size <= 32<<10 || upload.Status != "temporary" || upload.FileID == 0 {
		t.Fatal("unexpected upload")
	}
	return upload
}

func TestProductLifecycle(t *testing.T) {
	ctx := context.Background()
	cfg := config.Config{LocalDB: ":memory:", JWTKey: bytes.Repeat([]byte("p"), 32), MediaDir: t.TempDir()}
	s, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := admin.Bootstrap(ctx, s.DB, "root", "root-test-only"); err != nil {
		t.Fatal(err)
	}
	if err := admin.SeedTestAccounts(ctx, s.DB, "fixture-only"); err != nil {
		t.Fatal(err)
	}
	ref, err := catalog.SeedFixture(ctx, s.DB)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := catalog.SeedFixture(ctx, s.DB); err != nil || again != ref {
		t.Fatal("fixture changed on rerun")
	}
	server := httptest.NewServer(New(s, cfg, zap.NewNop(), nil, nil))
	defer server.Close()
	api := productAPI{base: server.URL, client: server.Client()}
	api.client.Timeout = 5 * time.Second
	const products = "/admin/v1/products"
	api.call(t, "GET", products, "", 401, nil)
	var login admin.TokenPair
	api.call(t, "POST", "/admin/v1/auth/login", `{"username":"test_finance","password":"fixture-only"}`, 200, &login)
	api.token = login.AccessToken
	api.call(t, "POST", products, "{}", 403, nil)
	api.call(t, "POST", "/admin/v1/uploads", "", 403, nil)
	api.call(t, "POST", "/admin/v1/auth/login", `{"username":"test_operations","password":"fixture-only"}`, 200, &login)
	api.token = login.AccessToken

	body := fmt.Sprintf(`{"name":"茶叶","zone_id":%d,"category_id":%d,"content":"冷藏","tag_ids":[%d]}`, ref.ZoneID, ref.CategoryID, ref.TagID)
	var p catalog.Product
	api.call(t, "POST", products, body, 200, &p)
	if p.Published || p.ID == 0 {
		t.Fatal("new product must be an unpublished draft")
	}
	path := fmt.Sprintf("%s/%d", products, p.ID)
	public := fmt.Sprintf("/api/v1/products/%d", p.ID)
	api.call(t, "GET", public, "", 404, nil)
	api.call(t, "PATCH", path+"/status", `{"published":true}`, 409, nil)
	api.call(t, "PUT", path, strings.Replace(body, "冷藏", "避光", 1), 200, nil)
	api.call(t, "PUT", path, `{"name":"错误","zone_id":999,"category_id":1}`, 404, nil)
	api.call(t, "PUT", path, strings.Replace(body, `"tag_ids":[`, `"tag_ids":[999,`, 1), 400, nil)
	var draft product.Detail
	api.call(t, "GET", path, "", 200, &draft)
	if draft.Name != "茶叶" || draft.Content != "避光" || !slices.Equal(draft.TagIDs, []uint64{ref.TagID}) {
		t.Fatal("invalid edit changed product or tags")
	}

	var g variant.SpecGroup
	api.call(t, "POST", path+"/spec-groups", `{"name":"包装"}`, 200, &g)
	group := fmt.Sprintf("/admin/v1/spec-groups/%d", g.ID)
	api.call(t, "PUT", group, `{"name":"净重"}`, 200, nil)
	var v variant.SpecValue
	api.call(t, "POST", group+"/values", `{"value":"小"}`, 200, &v)
	value := fmt.Sprintf("/admin/v1/spec-values/%d", v.ID)
	api.call(t, "PUT", value, `{"value":"50g"}`, 200, nil)
	api.call(t, "POST", group+"/values", `{"value":"100g"}`, 200, nil)
	api.call(t, "POST", group+"/values", `{"value":"100g"}`, 409, nil)
	api.call(t, "DELETE", value, "", 409, nil)
	api.call(t, "DELETE", group, "", 409, nil)
	api.call(t, "GET", path+"/spec-groups", "", 200, nil)
	var skus []variant.SKUView
	api.call(t, "GET", path+"/skus", "", 200, &skus)
	if len(skus) != 2 {
		t.Fatalf("got %d SKUs", len(skus))
	}
	for i, sku := range skus {
		adjust := fmt.Sprintf("/admin/v1/skus/%d", sku.ID)
		change := fmt.Sprintf(`{"version":%d,"price_cents":%d,"available":%d}`, sku.Version, 1000+i*500, 8-i)
		api.call(t, "PUT", adjust, change, 200, nil)
		api.call(t, "PUT", adjust, change, 409, nil)
		if i == 0 {
			api.call(t, "PATCH", path+"/status", `{"published":true}`, 409, nil)
		}
	}
	file := api.uploadCover(t)
	filePath := fmt.Sprintf("/admin/v1/uploads/%d", file.FileID)
	api.call(t, "PUT", path+"/media", fmt.Sprintf(`{"items":[{"file_id":%d,"usage":"cover"}]}`, file.FileID), 200, nil)
	api.call(t, "DELETE", filePath, "", 409, nil)
	api.call(t, "PATCH", path+"/status", `{"published":true}`, 200, nil)
	api.call(t, "PUT", group, `{"name":"禁止操作"}`, 409, nil)
	var detail product.Detail
	api.call(t, "GET", public, "", 200, &detail)
	if len(detail.SKUs) != 2 || detail.SKUs[0].PriceCents != 1000 || detail.SKUs[1].PriceCents != 1500 ||
		detail.SKUs[0].Available != 8 || detail.SKUs[1].Available != 7 || len(detail.SpecGroups) != 1 ||
		len(detail.SpecGroups[0].Values) != 2 || len(detail.Media) != 1 || detail.Media[0].URL != file.URL || detail.Content != "避光" {
		t.Fatal("public product detail does not match the admin configuration")
	}
	res, err := api.client.Head(server.URL + file.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || res.ContentLength != file.Size {
		t.Fatal("media origin unavailable")
	}
	zonePath := fmt.Sprintf("/admin/v1/zones/%d", ref.ZoneID)
	zoneBody := fmt.Sprintf(`{"name":"春茶","enabled":true,"image_file_id":%d}`, file.FileID)
	api.call(t, "PUT", zonePath, zoneBody, 200, nil)
	var banner home.Banner
	api.call(t, "POST", "/admin/v1/banners", fmt.Sprintf(`{"file_id":%d,"target_type":"product","target_id":%d,"published":true}`, file.FileID, p.ID), 200, &banner)
	var banners struct{ Total int }
	api.call(t, "GET", "/api/v1/home/banners", "", 200, &banners)
	filter := fmt.Sprintf("/api/v1/products?zone_id=%d&category_id=%d&tag_id=%d", ref.ZoneID, ref.CategoryID, ref.TagID)
	var cards struct {
		List  []directory.ProductCard
		Total int
	}
	api.call(t, "GET", filter, "", 200, &cards)
	if banners.Total != 1 || cards.Total != 1 || len(cards.List) != 1 || cards.List[0].ID != p.ID ||
		cards.List[0].MinPriceCents != 1000 || cards.List[0].Available != 15 || cards.List[0].CoverURL != file.URL {
		t.Fatal("product card, banner and detail do not agree")
	}
	api.call(t, "PUT", zonePath, strings.Replace(zoneBody, "true", "false", 1), 200, nil)
	api.call(t, "GET", "/api/v1/home/banners", "", 200, &banners)
	api.call(t, "GET", filter, "", 200, &cards)
	if banners.Total != 0 || cards.Total != 0 {
		t.Fatal("closing the zone left a product or banner visible")
	}
	api.call(t, "GET", public, "", 404, nil)
	api.call(t, "PATCH", path+"/status", `{"published":false}`, 200, nil)
	api.call(t, "PATCH", path+"/status", `{"published":true}`, 409, nil)
	api.call(t, "PUT", zonePath, zoneBody, 200, nil)
	api.call(t, "GET", public, "", 404, nil)
	api.call(t, "PUT", path+"/media", `{"items":[]}`, 200, nil)
	api.call(t, "DELETE", filePath, "", 409, nil)
	api.call(t, "DELETE", fmt.Sprintf("/admin/v1/banners/%d", banner.ID), "", 200, nil)
	api.call(t, "DELETE", filePath, "", 409, nil)
	api.call(t, "PUT", zonePath, `{"name":"春茶","enabled":true}`, 200, nil)
	api.call(t, "DELETE", filePath, "", 200, nil)
	api.call(t, "DELETE", path, "", 200, nil)
	api.call(t, "GET", path, "", 404, nil)
	api.call(t, "GET", path+"/skus", "", 404, nil)
	var page struct{ Total int }
	api.call(t, "GET", products+"?published=false", "", 200, &page)
	if page.Total != 0 {
		t.Fatal("soft-deleted product listed")
	}
	var saved catalog.Product
	if err := s.DB.Unscoped().Take(&saved, p.ID).Error; err != nil || !saved.DeletedAt.Valid {
		t.Fatal("product history lost")
	}
	var n int64
	if err := s.DB.Model(&variant.StockLedger{}).Count(&n).Error; err != nil || n != 2 {
		t.Fatal("stock events lost or duplicated")
	}
}
