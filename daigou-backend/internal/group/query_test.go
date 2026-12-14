package group

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

func TestSearchPaginationAndVisibility(t *testing.T) {
	f := setup(t)
	f.grant(t, 7, apple, ScopeInput{ProductID: 12, PickupPointID: 3}, ScopeInput{ProductID: 13, PickupPointID: 3})
	r := f.input()
	r.LeaderID = 7
	r.Items = append(r.Items, ItemInput{SKUID: 34, PriceCents: 2000, LimitQty: 5})
	for _, title := range []string{"水果 100%_鲜", "水果团 B"} {
		r.Title = title
		f.call(t, 0, "POST", "/admin/v1/groups", r, 200, nil)
	}
	f.now = f.now.Add(time.Minute)
	r.Title = "水果团 C"
	f.call(t, 0, "POST", "/admin/v1/groups", r, 200, nil)
	r.Title = "水果团 D"
	r.Items = []ItemInput{{SKUID: 32, PriceCents: 2000, LimitQty: 5}}
	f.call(t, 0, "POST", "/admin/v1/groups", r, 200, nil)
	r.Title = "水果团 E"
	r.ZoneID = 6
	r.Items[0].SKUID = 33
	f.call(t, 0, "POST", "/admin/v1/groups", r, 200, nil)
	type result struct {
		List  []Card `json:"list"`
		Total int    `json:"total"`
	}
	const base = "/api/v1/groups?zone_id=2&category_id=6&keyword=水果"
	for _, tt := range []struct {
		name, path string
		want       []uint64
		total      int
	}{
		{"first page", base + "&page_size=2", []uint64{3, 1}, 3},
		{"second page", base + "&page_size=2&page=2", []uint64{2}, 3},
		{"ascending ties", base + "&sort=asc", []uint64{1, 2, 3}, 3},
		{"literal percent underscore", "/api/v1/groups?keyword=%25_", []uint64{1}, 1},
		{"second category", "/api/v1/groups?category_id=7&leader_id=7", []uint64{4}, 1},
		{"different zone", "/api/v1/groups?zone_id=6", []uint64{5}, 1},
		{"not a product search", "/api/v1/groups?keyword=苹果", nil, 0},
		{"admin filter", "/admin/v1/groups?leader_id=7&status=open", []uint64{3, 4, 5, 1, 2}, 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var page result
			f.call(t, 0, "GET", tt.path, nil, 200, &page)
			var ids []uint64
			for _, card := range page.List {
				ids = append(ids, card.ID)
				if card.ID <= 3 && card.CoverURL != "/cdn/fruit.jpg" {
					t.Fatalf("cover: %+v", card)
				}
			}
			if page.Total != tt.total || !slices.Equal(ids, tt.want) {
				t.Fatalf("result: %+v", page)
			}
		})
	}
	for _, query := range []string{"zone_id=0", "category_id=x", "page=0", "page_size=101", "status=unknown", "sort=created_at%20DESC"} {
		f.call(t, 0, "GET", "/api/v1/groups?"+query, nil, 400, nil)
	}
	must(t, f.db.Model(&catalog.Product{}).Where("id = ?", 11).Update("published", false).Error)
	must(t, f.db.Model(&catalog.Zone{}).Where("id = ?", 6).Update("enabled", false).Error)
	var page result
	f.call(t, 0, "GET", "/api/v1/groups?keyword=水果", nil, 200, &page)
	if page.Total != 1 || len(page.List) != 1 || page.List[0].ID != 4 {
		t.Fatalf("visibility: %+v", page)
	}
	f.call(t, 0, "GET", "/api/v1/groups/1", nil, 404, nil)
	f.call(t, 0, "GET", "/api/v1/groups/5/share", nil, 404, nil)
	f.call(t, 0, "GET", "/admin/v1/groups/1", nil, 200, nil)
	f.call(t, 0, "GET", "/admin/v1/groups", nil, 200, &page)
	if page.Total != 5 {
		t.Fatalf("admin total: %d", page.Total)
	}
	must(t, f.db.Model(&variant.SKU{}).Where("id = ?", 32).Update("active", false).Error)
	f.call(t, 0, "GET", "/api/v1/groups", nil, 200, &page)
	if page.Total != 0 {
		t.Fatalf("inactive SKU leaked: %+v", page)
	}
	for _, id := range []uint64{1, 4, 5} {
		if _, err := LockForTrade(f.db, id, 3); !errors.Is(err, catalog.ErrConflict) {
			t.Fatalf("hidden group %d allowed trade: %v", id, err)
		}
	}
}

func TestInvalidInputsNeverPublish(t *testing.T) {
	f := setup(t)
	f.grant(t, 7, apple)
	const scopePath = "/admin/v1/users/7/leader-scope"
	for _, body := range []any{
		map[string]any{}, map[string]any{"scopes": nil},
		ScopeRequest{Scopes: []ScopeInput{apple, apple}},
		ScopeRequest{Scopes: []ScopeInput{{ProductID: 11, PickupPointID: 3, ExpiresAt: &f.now}}},
		ScopeRequest{Scopes: []ScopeInput{{ProductID: 0, PickupPointID: 3}}},
	} {
		f.call(t, 0, "PUT", scopePath, body, 400, nil)
	}
	for _, bad := range []ScopeInput{{ProductID: 11, PickupPointID: 5}, {ProductID: 99, PickupPointID: 3}} {
		f.call(t, 0, "PUT", scopePath, ScopeRequest{Scopes: []ScopeInput{bad}}, 409, nil)
	}
	f.call(t, 0, "PUT", "/admin/v1/users/9/leader-scope", ScopeRequest{Scopes: []ScopeInput{apple}}, 409, nil)
	must(t, CheckLeader(f.db, 7, 11, 3))
	for _, tt := range []struct {
		name   string
		mutate func(*GroupRequest)
		status int
	}{
		{"empty title", func(r *GroupRequest) { r.Title = "  " }, 400},
		{"duplicate points", func(r *GroupRequest) { r.PickupPointIDs = []uint64{3, 3} }, 400},
		{"missing items", func(r *GroupRequest) { r.Items = nil }, 400},
		{"duplicate SKU", func(r *GroupRequest) { r.Items = append(r.Items, r.Items[0]) }, 400},
		{"wrong owner", func(r *GroupRequest) { r.Items[0].ProductID = 12 }, 400},
		{"unknown SKU", func(r *GroupRequest) { r.Items[0].SKUID = 999 }, 404},
		{"wrong zone", func(r *GroupRequest) { r.ZoneID = 6 }, 409},
		{"stock exceeded", func(r *GroupRequest) { r.Items[0].LimitQty = 21 }, 409},
		{"overflow", func(r *GroupRequest) { r.Items[0].PriceCents = math.MaxInt64 }, 400},
		{"unreachable minimum", func(r *GroupRequest) { r.MinQuantity = 21 }, 400},
		{"no time left", func(r *GroupRequest) { r.CutoffAt = f.now }, 400},
		{"pickup before cutoff", func(r *GroupRequest) { r.PickupStart = f.now }, 400},
		{"empty pickup interval", func(r *GroupRequest) { r.PickupEnd = r.PickupStart }, 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := f.input()
			tt.mutate(&r)
			f.call(t, 7, "POST", "/api/v1/groups", r, tt.status, nil)
		})
	}
	f.call(t, 7, "POST", "/api/v1/groups", map[string]any{"status": "open"}, 400, nil)
	f.call(t, 0, "GET", "/api/v1/groups/no", nil, 400, nil)
	f.call(t, 0, "GET", "/api/v1/groups/900", nil, 404, nil)
	var count int64
	must(t, f.db.Model(&Group{}).Count(&count).Error)
	if count != 0 {
		t.Fatalf("%d invalid groups created", count)
	}
}

func TestEditAndDisablePointAndStock(t *testing.T) {
	f := setup(t)
	f.create(t)
	f.grant(t, 7, apple, ScopeInput{ProductID: 11, PickupPointID: 4})
	r := f.input()
	r.Version = 1
	r.PickupPointIDs = []uint64{4}
	f.call(t, 7, "PUT", "/api/v1/groups/1", r, 200, nil)
	if ids, err := PointIDs(f.db, 1); err != nil || !slices.Equal(ids, []uint64{4}) {
		t.Fatalf("serialized replacement: %v %v", ids, err)
	}
	if _, err := LockForTrade(f.db, 1, 3); !errors.Is(err, catalog.ErrConflict) {
		t.Fatalf("wrong point: %v", err)
	}
	must(t, f.db.Model(&Item{}).Where("group_id = 1").Updates(map[string]any{"reserved_qty": 2, "sold_qty": 5}).Error)
	var d Detail
	f.call(t, 0, "GET", "/api/v1/groups/1", nil, 200, &d)
	if !d.CanJoin || d.Items[0].Available != 13 || d.PickupPoints[0].Name != "东店" {
		t.Fatalf("availability: %+v", d)
	}
	must(t, f.db.Model(&variant.SKU{}).Where("id = 31").Update("available", 0).Error)
	f.call(t, 0, "GET", "/api/v1/groups/1", nil, 200, &d)
	if d.CanJoin || d.Items[0].Available != 0 {
		t.Fatalf("stock: %+v", d)
	}
	must(t, f.db.Model(&pickup.Point{}).Where("id = 4").Update("enabled", false).Error)
	if ids, err := PointIDs(f.db, 1); err != nil || len(ids) != 0 {
		t.Fatalf("disabled point: %v %v", ids, err)
	}
	if _, err := LockForTrade(f.db, 1, 4); !errors.Is(err, catalog.ErrConflict) {
		t.Fatalf("disabled point trade: %v", err)
	}
}

func TestAuditFailureRollsBackGroupItemsAndScopes(t *testing.T) {
	f := setup(t)
	f.create(t)
	must(t, f.db.Exec(`CREATE TRIGGER fail_group_audit BEFORE INSERT ON t_audit_log
		BEGIN SELECT RAISE(ABORT, 'audit unavailable'); END`).Error)
	f.call(t, 0, "PUT", "/admin/v1/users/7/leader-scope", ScopeRequest{Scopes: []ScopeInput{}}, 500, nil)
	must(t, CheckLeader(f.db, 7, 11, 3))
	f.call(t, 7, "POST", "/api/v1/groups", f.input(), 500, nil)
	r := f.input()
	r.Version, r.Items[0].PriceCents = 1, 5
	f.call(t, 7, "PUT", "/api/v1/groups/1", r, 500, nil)
	f.call(t, 0, "POST", "/admin/v1/groups/1/close", nil, 500, nil)
	f.now = f.now.Add(time.Hour)
	if err := CloseDue(context.Background(), f.db); err == nil {
		t.Fatal("audit error swallowed")
	}
	var rows []Group
	var items []Item
	must(t, f.db.Find(&rows).Error)
	must(t, f.db.Find(&items).Error)
	if len(rows) != 1 || rows[0].Version != 1 || rows[0].Status != "open" || len(items) != 1 || items[0].PriceCents != 1990 {
		t.Fatalf("partial write: %+v %+v", rows, items)
	}
	var n int64
	must(t, f.db.Model(&foundation.AuditLog{}).Count(&n).Error)
	if n != 2 {
		t.Fatalf("unexpected audit count: %d", n)
	}
	if _, err := PointIDs(f.db, 100); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("missing group: %v", err)
	}
}
