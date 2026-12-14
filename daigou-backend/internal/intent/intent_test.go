package intent

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

const line = `{"name":" 牛奶 ","spec":"250ml","unit":"盒","quantity":2,"remark":" 冷藏 "}`
const body = `{"items":[` + line + `]}`

type fixture struct {
	db     *gorm.DB
	routes map[string]endpoint.Route
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) fixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger:  logger.Default.LogMode(logger.Silent),
		NowFunc: func() time.Time { return time.Date(2026, 12, 14, 6, 0, 0, 0, time.UTC) },
	})
	must(t, err)
	pool, err := db.DB()
	must(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { must(t, pool.Close()) })
	must(t, db.AutoMigrate(&member.User{}, &foundation.AuditLog{}, &variant.SKU{}, &variant.StockLedger{}))
	must(t, db.AutoMigrate(group.Models()...))
	must(t, db.AutoMigrate(Models()...))
	for _, id := range []uint64{1, 2, 7, 8} {
		must(t, db.Create(&member.User{ID: id, OpenID: fmt.Sprint(id), IsLeader: id >= 7}).Error)
	}
	for _, uid := range []uint64{7, 8} {
		for _, point := range []uint64{3, 4} {
			must(t, db.Create(&group.LeaderScope{
				UserID: uid, ProductID: 11, PickupPointID: point, Enabled: true,
			}).Error)
		}
	}
	for _, g := range []group.Group{
		{ID: 41, LeaderID: 7, PickupPointIDs: []uint64{3, 4}},
		{ID: 42, LeaderID: 7, PickupPointIDs: []uint64{3}},
		{ID: 43, LeaderID: 8, PickupPointIDs: []uint64{3}},
	} {
		g.Status, g.CutoffAt = "open", db.NowFunc().Add(time.Hour)
		must(t, db.Create(&g).Error)
		must(t, db.Create(&group.Item{GroupID: g.ID, ProductID: 11, SKUID: 31, LimitQty: 10}).Error)
	}
	f := fixture{db: db, routes: make(map[string]endpoint.Route)}
	for _, r := range Routes() {
		if r.Public || r.Handler == nil || r.Name == "" || !strings.HasPrefix(r.Path, "/") {
			t.Fatalf("invalid route: %+v", r)
		}
		f.routes[r.Code] = r
	}
	if len(f.routes) != 9 || len(Routes()) != 9 || len(Models()) != 2 {
		t.Fatal("expected nine unique private routes and two tables")
	}
	return f
}

func (f fixture) serve(code string, actor uint64, id, query, data string) *httptest.ResponseRecorder {
	r := f.routes[code]
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(r.Method, strings.Replace(r.Path, ":id", id, 1)+query, strings.NewReader(data))
	c.Params = gin.Params{{Key: "id", Value: id}}
	c.Header(response.TraceHeader, "intent-test")
	if code[0] == 'A' {
		c.Set("admin_id", actor)
	} else {
		c.Set("user_id", actor)
	}
	endpoint.Serve(c, f.db, r.Handler)
	return w
}

func (f fixture) call(t *testing.T, code string, actor uint64, id, query, data string, want int) json.RawMessage {
	t.Helper()
	w := f.serve(code, actor, id, query, data)
	var envelope struct {
		Code int
		Data json.RawMessage
	}
	must(t, json.Unmarshal(w.Body.Bytes(), &envelope))
	if w.Code != want || (want == 200 && envelope.Code != 0) ||
		(want != 200 && (envelope.Code != want*100+1 || string(envelope.Data) != "null")) {
		t.Fatalf("%s want %d got %d %s", code, want, w.Code, w.Body.String())
	}
	return envelope.Data
}

type page[T any] struct {
	List  []T
	Total int
}

func decode[T any](t *testing.T, data json.RawMessage) T {
	t.Helper()
	var out T
	must(t, json.Unmarshal(data, &out))
	return out
}

func TestAssignmentAndProgress(t *testing.T) {
	f := setup(t)
	r := decode[Request](t, f.call(t, "C23", 1, "", "", body, 200))
	if r.ID != 1 || r.UserID != 1 || r.Status != pending || r.AssigneeID != 0 || r.Version != 1 ||
		len(r.Items) != 1 || r.Items[0].Name != "牛奶" || r.Items[0].Remark != "冷藏" || r.CreatedAt.Hour() != 14 {
		t.Fatalf("unexpected submission: %+v", r)
	}
	f.call(t, "C25", 2, "1", "", "", 403)
	f.call(t, "C25", 7, "1", "", "", 403)
	f.call(t, "C28", 7, "1", "", `{"version":1,"status":"processing"}`, 403)
	for _, code := range []string{"C26", "C27"} {
		if p := decode[page[any]](t, f.call(t, code, 7, "", "", "", 200)); p.Total != 0 || len(p.List) != 0 {
			t.Fatalf("unassigned data in %s: %+v", code, p)
		}
	}
	p := decode[page[Request]](t, f.call(t, "A36", 90, "", "?assignee_id=0&status=pending", "", 200))
	if p.Total != 1 || len(p.List) != 1 || len(p.List[0].Items) != 1 {
		t.Fatalf("missing queue or items: %+v", p)
	}
	f.call(t, "A38", 90, "1", "", `{"version":1,"assignee_id":2}`, 403)
	f.call(t, "A38", 90, "1", "", `{"version":1,"assignee_id":7}`, 200)
	f.call(t, "C25", 7, "1", "", "", 200)
	f.call(t, "C28", 7, "1", "", `{"version":2,"assignee_id":8,"status":"processing"}`, 400)
	f.call(t, "C28", 7, "1", "", `{"version":2,"status":"processing"}`, 200)
	f.call(t, "A38", 90, "1", "", `{"version":2,"assignee_id":8}`, 409)
	f.call(t, "A38", 90, "1", "", `{"version":3,"assignee_id":8}`, 200)
	f.call(t, "C25", 7, "1", "", "", 403)
	f.call(t, "C28", 7, "1", "", `{"version":4,"status":"completed"}`, 403)
	f.call(t, "C28", 8, "1", "", `{"version":4,"status":"pending"}`, 409)
	f.call(t, "C28", 8, "1", "", `{"version":4,"status":"rejected","reason":" "}`, 400)
	f.call(t, "C28", 8, "1", "", `{"version":4,"status":"rejected","reason":"缺货"}`, 200)
	f.call(t, "A38", 90, "1", "", `{"version":5,"status":"completed"}`, 409)
	r = decode[Request](t, f.call(t, "C25", 1, "1", "", "", 200))
	if r.Version != 5 || r.HandlerID != 8 || r.HandlerType != "leader" || r.Status != rejected ||
		r.Reason != "缺货" || r.HandledAt == nil || r.HandledAt.Hour() != 14 {
		t.Fatalf("owner progress: %+v", r)
	}
	var logs []foundation.AuditLog
	must(t, f.db.Order("id").Find(&logs).Error)
	if len(logs) != 5 || logs[0].ActorID != 1 || logs[1].ActorType != "admin" || logs[1].ActorID != 90 ||
		logs[4].Reason != "缺货" || logs[4].BeforeSummary != logs[3].AfterSummary || logs[4].TraceID != "intent-test" {
		t.Fatalf("audit trail: %+v", logs)
	}
}

func TestScopeBeforeAggregationAndPagination(t *testing.T) {
	f := setup(t)
	for _, id := range []int{41, 42, 43} {
		f.call(t, "C23", 1, "", "", fmt.Sprintf(`{"group_id":%d,"items":[%s]}`, id, line), 200)
	}
	data := `{"group_id":42,"items":[` + line + `,` + line + `,
		{"name":"牛奶","spec":"250ml","unit":"箱","quantity":3},
		{"name":"牛奶","spec":"250ML","unit":"盒","quantity":4}]}`
	f.call(t, "C23", 2, "", "", data, 200)
	f.call(t, "C25", 8, "1", "", "", 403)
	f.call(t, "A38", 90, "1", "", `{"version":1,"assignee_id":8}`, 403)
	must(t, f.db.Model(&group.LeaderScope{}).Where("user_id = 7 AND pickup_point_id = 4").
		Update("expires_at", f.db.NowFunc()).Error)
	f.call(t, "C25", 7, "1", "", "", 403)
	f.call(t, "C28", 7, "1", "", `{"version":1,"status":"processing"}`, 403)
	p := decode[page[Request]](t, f.call(t, "C26", 7, "", "?page_size=1", "", 200))
	if p.Total != 2 || len(p.List) != 1 || p.List[0].GroupID != 42 {
		t.Fatalf("out-of-scope group counted: %+v", p)
	}
	s := decode[page[Summary]](t, f.call(t, "C27", 7, "", "?page_size=2", "", 200))
	if s.Total != 3 || len(s.List) != 2 || s.List[0].RequestCount != 2 || s.List[0].Quantity != 6 ||
		s.List[0].GroupID != 42 || s.List[1].Unit != "箱" || s.List[1].Quantity != 3 {
		t.Fatalf("wrong summary: %+v", s)
	}
	s = decode[page[Summary]](t, f.call(t, "C27", 7, "", "?group_id=42&page_size=2&page=2", "", 200))
	if s.Total != 3 || len(s.List) != 1 || s.List[0].Spec != "250ML" || s.List[0].Quantity != 4 {
		t.Fatalf("wrong second page: %+v", s)
	}
	s = decode[page[Summary]](t, f.call(t, "A37", 90, "", "", "", 200))
	if s.Total != 5 {
		t.Fatalf("admin merged different scopes: %+v", s)
	}
	must(t, f.db.Model(&group.Group{}).Where("id = 42").Update("leader_id", 8).Error)
	for _, uid := range []uint64{7, 8} {
		s = decode[page[Summary]](t, f.call(t, "C27", uid, "", "?group_id=42", "", 200))
		if s.Total != 0 {
			t.Fatalf("transfer leaked requests before reassignment: %+v", s)
		}
	}
	f.call(t, "A38", 90, "2", "", `{"version":1,"assignee_id":8}`, 200)
	f.call(t, "C25", 8, "2", "", "", 200)
	must(t, f.db.Model(&member.User{}).Where("id = 8").Update("is_leader", false).Error)
	f.call(t, "C27", 8, "", "", "", 403)
	f.call(t, "C25", 8, "2", "", "", 403)
	f.call(t, "C25", 1, "2", "", "", 200)
}
