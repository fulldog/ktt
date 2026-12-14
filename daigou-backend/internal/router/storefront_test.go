package router

import (
	"bytes"
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/fulldog/ktt/daigou-backend/internal/admin"
	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/config"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/home"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/store"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

func storefront(t *testing.T) productAPI {
	t.Helper()
	api, _ := storefrontWithStore(t)
	return api
}

func storefrontWithStore(t *testing.T) (productAPI, *store.Store) {
	t.Helper()
	ctx := context.Background()
	cfg := config.Config{LocalDB: ":memory:", JWTKey: bytes.Repeat([]byte("t"), 32), MediaDir: t.TempDir()}
	s, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := admin.Bootstrap(ctx, s.DB, "operator", "local-only"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(New(s, cfg, zap.NewNop(), nil, nil))
	t.Cleanup(server.Close)
	api := productAPI{base: server.URL, client: server.Client()}
	api.client.Timeout = 5 * time.Second
	var pair admin.TokenPair
	api.call(t, "POST", "/admin/v1/auth/login", `{"username":"operator","password":"local-only"}`, 200, &pair)
	api.token = pair.AccessToken
	return api, s
}

func TestPickupAssignmentLifecycle(t *testing.T) {
	root := storefront(t)
	const points = "/admin/v1/pickup-points"
	const public = "/api/v1/pickup-points"
	const east = `{"name":"东站","address":"示例路1号","phone":"010-00000001","business_hours":"09:00–18:00","enabled":true}`
	const west = `{"name":"西站","address":"示例路2号","phone":"010-00000002","business_hours":"08:00–17:00","enabled":true}`
	var a, b pickup.Point
	root.call(t, "POST", points, strings.Replace(east, "010-00000001", "bad", 1), 400, nil)
	root.call(t, "POST", points, east, 200, &a)
	root.call(t, "POST", points, west, 200, &b)
	var list struct {
		List  []pickup.Point
		Total int
	}
	root.call(t, "GET", public+"?page_size=1&page=2", "", 200, &list)
	if list.Total != 2 || len(list.List) != 1 || list.List[0] != b {
		t.Fatal("second point not selectable")
	}
	first := fmt.Sprintf("/%d", a.ID)
	var detail pickup.Point
	root.call(t, "GET", public+first, "", 200, &detail)
	if detail != a || detail.Address == "" || detail.Phone == "" || detail.BusinessHours == "" {
		t.Fatal("incomplete point details")
	}
	root.call(t, "GET", public+"?group_id=0", "", 400, nil)
	root.call(t, "GET", public+"?group_id=42", "", 404, nil)
	var role admin.RoleView
	root.call(t, "POST", "/admin/v1/roles", `{"code":"clerk","name":"核销员","permissions":["A59","A60","A126"]}`, 200, &role)
	create := func(id uint64) string {
		return fmt.Sprintf(`{"role_id":%d,"pickup_point_id":%d,"username":"clerk","password":"fixture-only"}`, role.ID, id)
	}
	var account admin.AccountView
	root.call(t, "POST", "/admin/v1/admins", create(999), 404, nil)
	root.call(t, "POST", "/admin/v1/admins", create(a.ID), 200, &account)
	change := func(id uint64) string {
		return fmt.Sprintf(`{"role_id":%d,"pickup_point_id":%d,"enabled":true}`, role.ID, id)
	}
	target := fmt.Sprintf("/admin/v1/admins/%d", account.ID)
	clerk := root
	signIn := func() {
		var pair admin.TokenPair
		clerk.call(t, "POST", "/admin/v1/auth/login", `{"username":"clerk","password":"fixture-only"}`, 200, &pair)
		clerk.token = pair.AccessToken
	}
	assertPoint := func(want uint64) {
		t.Helper()
		var me admin.Identity
		clerk.call(t, "GET", "/admin/v1/auth/me", "", 200, &me)
		if me.PickupPointID != want {
			t.Fatalf("effective point %d, want %d", me.PickupPointID, want)
		}
	}
	signIn()
	assertPoint(a.ID)
	clerk.call(t, "DELETE", points+first, "", 403, nil)
	root.call(t, "DELETE", points+first, "", 409, nil)
	root.call(t, "PUT", points+first, strings.Replace(east, "true", "false", 1), 200, nil)
	assertPoint(0)
	root.call(t, "GET", public+first, "", 404, nil)
	root.call(t, "GET", public, "", 200, &list)
	if list.Total != 1 || len(list.List) != 1 || list.List[0].ID != b.ID {
		t.Fatal("disabled point visible")
	}
	root.call(t, "GET", points, "", 200, &list)
	if list.Total != 2 {
		t.Fatal("disabled point missing from admin")
	}
	root.call(t, "POST", "/admin/v1/admins", create(a.ID), 409, nil)
	root.call(t, "PUT", target, change(a.ID), 409, nil)
	root.call(t, "PUT", target, change(b.ID), 200, nil)
	clerk.call(t, "GET", "/admin/v1/auth/me", "", 401, nil)
	signIn()
	assertPoint(b.ID)
	root.call(t, "DELETE", points+first, "", 200, nil)
	root.call(t, "PUT", target, change(a.ID), 404, nil)
}

func TestStorefrontGroupPickupPoints(t *testing.T) {
	api, s := storefrontWithStore(t)
	now := time.Now().UTC()
	for _, row := range []any{
		&member.User{ID: 7, IsLeader: true, OpenID: "point-leader"},
		&catalog.Zone{ID: 1, Enabled: true},
		&catalog.Product{ID: 11, Name: "苹果", ZoneID: 1, Published: true},
		&variant.SKU{SKUView: variant.SKUView{ID: 31, ProductID: 11, PriceCents: 100, Available: 5}, Active: true},
		&pickup.Point{ID: 3, Name: "东站", Enabled: true},
		&pickup.Point{ID: 4, Name: "西站", Enabled: true},
		&group.LeaderScope{UserID: 7, ProductID: 11, PickupPointID: 4, Enabled: true},
		&group.Group{ID: 42, LeaderID: 7, ZoneID: 1, Title: "水果团", PickupPointIDs: []uint64{4},
			Status: "open", Decision: "pending", Version: 1, CutoffAt: now.Add(time.Hour),
			PickupStart: now.Add(2 * time.Hour), PickupEnd: now.Add(3 * time.Hour)},
		&group.Item{GroupID: 42, ProductID: 11, SKUID: 31, PriceCents: 100, LimitQty: 5},
	} {
		if err := s.DB.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	const url = "/api/v1/pickup-points?group_id=42"
	var page struct {
		List  []pickup.Point
		Total int
	}
	api.call(t, "GET", url, "", 200, &page)
	if page.Total != 1 || len(page.List) != 1 || page.List[0].ID != 4 {
		t.Fatalf("wrong group points: %+v", page)
	}
	api.call(t, "DELETE", "/admin/v1/pickup-points/4", "", 409, nil)
	if err := s.DB.Model(&group.LeaderScope{}).Where("user_id = ?", 7).Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	api.call(t, "GET", url, "", 200, &page)
	if page.Total != 0 || page.List == nil || len(page.List) != 0 {
		t.Fatalf("revoked group must not fall back to store points: %+v", page)
	}
}

func TestHomeGuideAndBanner(t *testing.T) {
	api := storefront(t)
	const guide = `{"kind":"guide","title":"代购说明","content":"先选点位","sort":1,"published":true}`
	const notices = "/admin/v1/notices"
	const public = "/api/v1/home/notices"
	const banners = "/admin/v1/banners"
	var notice home.Notice
	api.call(t, "POST", notices, guide, 200, &notice)
	id := fmt.Sprintf("/%d", notice.ID)
	api.call(t, "GET", public+id, "", 200, nil)
	var page struct{ Total int }
	api.call(t, "GET", public+"?kind=guide", "", 200, &page)
	if page.Total != 1 {
		t.Fatal("published guide missing")
	}
	file := api.uploadCover(t)
	var banner home.Banner
	body := fmt.Sprintf(`{"file_id":%d,"target_type":"notice","target_id":%d,"published":true}`, file.FileID, notice.ID)
	api.call(t, "POST", banners, body, 200, &banner)
	api.call(t, "GET", "/api/v1/home/banners", "", 200, &page)
	if page.Total != 1 || banner.ImageURL != file.URL {
		t.Fatal("banner missing")
	}
	api.call(t, "PUT", notices+id, strings.Replace(guide, "true", "false", 1), 200, nil)
	api.call(t, "GET", public+id, "", 404, nil)
	api.call(t, "GET", "/api/v1/home/banners", "", 200, &page)
	if page.Total != 0 {
		t.Fatal("hidden notice still linked")
	}
	api.call(t, "DELETE", notices+id, "", 200, nil)
	api.call(t, "DELETE", fmt.Sprintf("%s/%d", banners, banner.ID), "", 200, nil)
	api.call(t, "DELETE", fmt.Sprintf("/admin/v1/uploads/%d", file.FileID), "", 200, nil)
}
