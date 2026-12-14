package group

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

type fixture struct {
	db     *gorm.DB
	now    time.Time
	router *gin.Engine
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{now: time.Date(2030, 3, 1, 4, 0, 0, 0, time.UTC)}
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger:  logger.Default.LogMode(logger.Silent),
		NowFunc: func() time.Time { return f.now },
	})
	must(t, err)
	f.db = db
	pool, err := db.DB()
	must(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	models := append(Models(), &member.User{}, &pickup.Point{}, &catalog.Zone{}, &catalog.Product{},
		&variant.SKU{}, &media.UploadFile{}, &media.ProductMedia{})
	models = append(models, foundation.Models()...)
	models = append(models, notify.Models()...)
	must(t, db.AutoMigrate(models...))
	must(t, db.Create(&[]member.User{
		{ID: 7, OpenID: "leader1", IsLeader: true},
		{ID: 8, OpenID: "leader2", IsLeader: true},
		{ID: 9, OpenID: "user"},
	}).Error)
	must(t, db.Create(&[]pickup.Point{
		{ID: 3, Name: "西店", Enabled: true}, {ID: 4, Name: "东店", Enabled: true}, {ID: 5, Name: "停用"},
	}).Error)
	must(t, db.Create(&[]catalog.Zone{{ID: 2, Enabled: true}, {ID: 6, Enabled: true}}).Error)
	must(t, db.Create(&[]catalog.Product{
		{ID: 11, Name: "苹果", ZoneID: 2, CategoryID: 6, Published: true},
		{ID: 12, Name: "牛奶", ZoneID: 2, CategoryID: 7, Published: true},
		{ID: 13, Name: "柿子", ZoneID: 6, CategoryID: 6, Published: true},
	}).Error)
	for sku, product := range map[uint64]uint64{31: 11, 32: 12, 33: 13, 34: 11} {
		must(t, db.Create(&variant.SKU{Active: true, SKUView: variant.SKUView{
			ID: sku, ProductID: product, SpecKey: fmt.Sprintf("|1:%d|", sku), PriceCents: 2100, Available: 20,
		}}).Error)
	}
	must(t, db.Create(&media.UploadFile{ID: 1, StorageKey: "fruit.jpg", Type: "image", Status: "bound"}).Error)
	must(t, db.Create(&media.ProductMedia{ProductID: 11, FileID: 1, Usage: "cover", Sort: 1}).Error)
	gin.SetMode(gin.TestMode)
	f.router = gin.New()
	f.router.GET("/api/v1/pickup-points", catalog.Public(db, PublicPoints))
	routes := Routes(media.New("", "/cdn"))
	if len(routes) != 13 || len(Models()) != 3 {
		t.Fatal("incorrect module registration count")
	}
	seen := make(map[string]bool)
	for _, r := range routes {
		if r.Public != slices.Contains([]string{"C13", "C16", "C21"}, r.Code) || r.Name == "" || seen[r.Code] {
			t.Fatalf("invalid route: %+v", r)
		}
		seen[r.Code] = true
		prefix := "/api/v1"
		if r.Code[0] == 'A' {
			prefix = "/admin/v1"
		}
		f.router.Handle(r.Method, prefix+r.Path, func(c *gin.Context) {
			uid, _ := strconv.ParseUint(c.GetHeader("Test-User"), 10, 64)
			if r.Code[0] == 'A' {
				c.Set("admin_id", uint64(100))
			} else {
				c.Set("user_id", uid)
			}
			c.Header(response.TraceHeader, "group-test")
			endpoint.Serve(c, db, r.Handler)
		})
	}
	return f
}

func (f *fixture) call(t *testing.T, uid uint64, method, path string, body any, status int, dst any) {
	t.Helper()
	var data []byte
	if body != nil {
		b, err := json.Marshal(body)
		must(t, err)
		data = b
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(data))
	r.Header.Set("Test-User", strconv.FormatUint(uid, 10))
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s: got %d %s, expected %d", method, path, w.Code, w.Body.String(), status)
	}
	var envelope struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	must(t, json.Unmarshal(w.Body.Bytes(), &envelope))
	if (status == 200 && envelope.Code != 0) || (status != 200 && envelope.Code != status*100+1) {
		t.Fatalf("wrong response: %s", w.Body.String())
	}
	if dst != nil {
		must(t, json.Unmarshal(envelope.Data, dst))
	}
}

var apple = ScopeInput{ProductID: 11, PickupPointID: 3}

func (f *fixture) grant(t *testing.T, userID uint64, scopes ...ScopeInput) {
	t.Helper()
	if scopes == nil {
		scopes = []ScopeInput{}
	}
	f.call(t, 0, "PUT", fmt.Sprintf("/admin/v1/users/%d/leader-scope", userID), ScopeRequest{Scopes: scopes}, 200, nil)
}

func (f *fixture) input() GroupRequest {
	return GroupRequest{Title: " 周末水果团 ", ZoneID: 2, MinQuantity: 3, CutoffAt: f.now.Add(time.Hour),
		PickupStart: f.now.Add(time.Hour * 2), PickupEnd: f.now.Add(time.Hour * 3), PickupNote: "到店提货",
		PickupPointIDs: []uint64{3}, Items: []ItemInput{{ProductID: 11, SKUID: 31, PriceCents: 1990, LimitQty: 20}}}
}

func (f *fixture) create(t *testing.T) Group {
	t.Helper()
	f.grant(t, 7, apple)
	var g Group
	f.call(t, 7, "POST", "/api/v1/groups", f.input(), 200, &g)
	if g.ID == 0 || g.Version != 1 || g.Status != "open" || g.Decision != "pending" || g.LeaderID != 7 {
		t.Fatalf("bad new group: %+v", g)
	}
	return g
}

func TestExactPairsRevocationAndExpiry(t *testing.T) {
	f := setup(t)
	second := ScopeInput{ProductID: 12, PickupPointID: 4}
	f.grant(t, 7, apple, second)
	var scopes ScopeResult
	f.call(t, 0, "GET", "/admin/v1/users/7/leader-scope", nil, 200, &scopes)
	if !scopes.IsLeader || len(scopes.Scopes) != 2 || scopes.Scopes[0].GrantedBy != 100 {
		t.Fatalf("scope: %+v", scopes)
	}
	r := f.input()
	f.call(t, 9, "POST", "/api/v1/groups", r, 403, nil)
	r.LeaderID = 7
	f.call(t, 8, "POST", "/api/v1/groups", r, 403, nil)
	r.PickupPointIDs = []uint64{4}
	f.call(t, 7, "POST", "/api/v1/groups", r, 403, nil)
	f.call(t, 0, "POST", "/admin/v1/groups", r, 403, nil)
	r.PickupPointIDs = []uint64{3, 4}
	r.Items = append(r.Items, ItemInput{SKUID: 32, PriceCents: 1000, LimitQty: 2})
	f.call(t, 7, "POST", "/api/v1/groups", r, 403, nil)
	milk3 := ScopeInput{ProductID: 12, PickupPointID: 3}
	apple4 := ScopeInput{ProductID: 11, PickupPointID: 4}
	f.grant(t, 7, apple, second, milk3, apple4)
	f.call(t, 7, "POST", "/api/v1/groups", r, 200, nil)
	if ids, err := PointIDs(f.db, 1); err != nil || !slices.Equal(ids, []uint64{3, 4}) {
		t.Fatalf("allowed points: %v %v", ids, err)
	}
	until := f.now.Add(time.Minute)
	milk3.ExpiresAt = &until
	f.grant(t, 7, apple, second, milk3)
	if ids, err := PointIDs(f.db, 1); err != nil || !slices.Equal(ids, []uint64{3}) {
		t.Fatalf("partial revocation: %v %v", ids, err)
	}
	must(t, CheckLeaderGroup(f.db, 7, 1, 3))
	for _, err := range []error{CheckLeader(f.db, 7, 11, 4), CheckLeaderGroup(f.db, 8, 1, 3), CheckLeaderGroup(f.db, 7, 1, 0)} {
		if !errors.Is(err, endpoint.ErrForbidden) {
			t.Fatalf("authorization: %v", err)
		}
	}
	f.now = until
	if ids, err := PointIDs(f.db, 1); err != nil || len(ids) != 0 {
		t.Fatalf("expired points: %v %v", ids, err)
	}
	if _, err := LockForTrade(f.db, 1, 3); !errors.Is(err, endpoint.ErrForbidden) {
		t.Fatalf("expired trade: %v", err)
	}
	f.grant(t, 7)
	f.call(t, 7, "POST", "/api/v1/groups/1/close", nil, 403, nil)
	r.Version = 1
	f.call(t, 7, "PUT", "/api/v1/groups/1", r, 403, nil)
	f.call(t, 7, "POST", "/api/v1/groups", f.input(), 403, nil)
	f.grant(t, 7, apple, second, ScopeInput{ProductID: 12, PickupPointID: 3}, apple4)
	must(t, f.db.Model(&member.User{}).Where("id = ?", 7).Update("is_leader", false).Error)
	f.call(t, 7, "POST", "/api/v1/groups/1/close", nil, 403, nil)
	f.call(t, 7, "POST", "/api/v1/groups", f.input(), 403, nil)
	f.call(t, 0, "POST", "/admin/v1/groups/1/close", nil, 200, nil)
	f.grant(t, 7)
}

func TestLeaderEditTransferTradeAndClose(t *testing.T) {
	f := setup(t)
	g := f.create(t)
	f.grant(t, 8, apple)
	r := f.input()
	r.Version = g.Version
	r.Title = "鲜果团"
	r.Items[0].ProductID = 0
	r.Items[0].PriceCents = 1700
	f.call(t, 8, "PUT", "/api/v1/groups/1", r, 403, nil)
	f.call(t, 8, "POST", "/api/v1/groups/1/close", nil, 403, nil)
	f.call(t, 7, "PUT", "/api/v1/groups/1", r, 200, nil)
	f.call(t, 7, "PUT", "/api/v1/groups/1", r, 409, nil)
	r.Version = 2
	f.call(t, 0, "PUT", "/admin/v1/groups/1", r, 200, nil)
	var d Detail
	f.call(t, 0, "GET", "/admin/v1/groups/1", nil, 200, &d)
	if d.Version != 3 || d.Title != "鲜果团" || len(d.Items) != 1 || d.Items[0].PriceCents != 1700 ||
		d.Items[0].Available != 20 || d.Items[0].ProductName != "苹果" || !d.CanJoin {
		t.Fatalf("detail: %+v", d)
	}
	r.Version = 3
	for _, column := range []string{"reserved_qty", "sold_qty"} {
		must(t, f.db.Model(&Item{}).Where("group_id = 1").Update(column, 2).Error)
		f.call(t, 0, "PUT", "/admin/v1/groups/1", r, 409, nil)
		f.call(t, 7, "PUT", "/api/v1/groups/1", r, 409, nil)
		must(t, f.db.Model(&Item{}).Where("group_id = 1").Update(column, 0).Error)
	}
	must(t, f.db.Transaction(func(tx *gorm.DB) error {
		if _, err := LockForTrade(tx, g.ID, 3); err != nil {
			return err
		}
		return MarkTraded(tx, g.ID)
	}))
	f.call(t, 7, "PUT", "/api/v1/groups/1", r, 409, nil)
	f.call(t, 0, "PUT", "/admin/v1/groups/1", map[string]int{"version": 3, "leader_id": 8}, 200, nil)
	f.call(t, 7, "POST", "/api/v1/groups/1/close", nil, 403, nil)
	f.call(t, 8, "POST", "/api/v1/groups/1/close", CloseRequest{Version: 3}, 409, nil)
	var closed Group
	f.call(t, 8, "POST", "/api/v1/groups/1/close", CloseRequest{Version: 4}, 200, &closed)
	if closed.Status != "closed" || closed.Decision != "pending" || closed.Version != 5 ||
		!closed.CutoffAt.Equal(f.now) || closed.ClosedAt == nil || closed.LeaderID != 8 {
		t.Fatalf("close: %+v", closed)
	}
	must(t, f.db.Model(&Group{}).Where("id = 1").Update("decision", "success").Error)
	f.call(t, 0, "POST", "/admin/v1/groups/1/close", nil, 200, &closed)
	if closed.Version != 5 || closed.Decision != "success" {
		t.Fatalf("repeated close: %+v", closed)
	}
	var logs []foundation.AuditLog
	must(t, f.db.Where("action = ?", "group.close").Find(&logs).Error)
	if len(logs) != 1 || logs[0].ActorID != 8 || logs[0].ActorType != "user" || logs[0].TraceID != "group-test" {
		t.Fatalf("audit: %+v", logs)
	}
}

func TestShareAndDeadlineBeforeScheduler(t *testing.T) {
	f := setup(t)
	g := f.create(t)
	var first, second map[string]any
	f.call(t, 7, "GET", "/api/v1/groups/1/share", nil, 200, &first)
	f.call(t, 9, "GET", "/api/v1/groups/1/share", nil, 200, &second)
	if len(first) != 4 || first["group_id"] != float64(1) || first["title"] != "周末水果团" ||
		first["cover_url"] != "/cdn/fruit.jpg" || first["path"] != "/pages/group/detail?id=1" || second["path"] != first["path"] {
		t.Fatalf("share: %v %v", first, second)
	}
	must(t, CloseDue(context.Background(), f.db))
	f.now = g.CutoffAt.UTC()
	var d Detail
	f.call(t, 0, "GET", "/api/v1/groups/1", nil, 200, &d)
	if d.CanJoin || d.Status != "closed" || d.ClosedAt != nil || len(d.PickupPoints) != 1 {
		t.Fatalf("deadline display: %+v", d)
	}
	if ids, err := PointIDs(f.db, g.ID); err != nil || len(ids) != 0 {
		t.Fatalf("closed points: %v %v", ids, err)
	}
	if _, err := LockForTrade(f.db, g.ID, 3); !errors.Is(err, catalog.ErrConflict) {
		t.Fatalf("deadline trade: %v", err)
	}
	req := f.input()
	req.Version = 1
	f.call(t, 7, "PUT", "/api/v1/groups/1", req, 409, nil)
	f.now = f.now.Add(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := CloseDue(ctx, f.db); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
	for range 2 {
		must(t, CloseDue(context.Background(), f.db))
	}
	f.call(t, 0, "GET", "/api/v1/groups/1", nil, 200, &d)
	if d.Version != 2 || d.CanJoin || d.Decision != "pending" || d.ClosedAt == nil || !d.CutoffAt.Equal(g.CutoffAt) {
		t.Fatalf("scheduler: %+v", d)
	}
	var n int64
	must(t, f.db.Model(&foundation.AuditLog{}).Where("actor_type = ? AND action = ?", "system", "group.close").Count(&n).Error)
	if n != 1 {
		t.Fatalf("scheduler audit count %d", n)
	}
}
