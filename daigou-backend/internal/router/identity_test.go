package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fulldog/ktt/daigou-backend/internal/admin"
	"github.com/fulldog/ktt/daigou-backend/internal/config"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/store"
)

type testWeChat struct{}

func (testWeChat) Login(context.Context, string) (string, error) { return "private-openid", nil }
func (testWeChat) Phone(context.Context, string) (string, error) { return "13812345678", nil }

func TestLeaderLifecycle(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, config.Config{LocalDB: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := admin.Bootstrap(ctx, s.DB, "root", "test-only"); err != nil {
		t.Fatal(err)
	}
	if err := admin.SeedTestAccounts(ctx, s.DB, "fixture-only"); err != nil {
		t.Fatal(err)
	}
	r := New(s, config.Config{JWTKey: bytes.Repeat([]byte("k"), 32), MediaDir: t.TempDir()}, zap.NewNop(), testWeChat{}, nil)
	checkDocumentedRoutes(t, r)
	call := func(method, path, token, body string, status int, dst any) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var resp struct {
			Data    json.RawMessage `json:"data"`
			TraceID string          `json:"trace_id"`
		}
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &resp) != nil ||
			resp.TraceID == "" || resp.TraceID != w.Header().Get("X-Request-ID") {
			t.Fatalf("%s %s: unexpected status or trace, got %d want %d", method, path, w.Code, status)
		}
		for _, v := range []string{"private-openid", "13812345678", "session_version"} {
			if strings.Contains(w.Body.String(), v) {
				t.Fatal("private field in response")
			}
		}
		if dst != nil {
			if err := json.Unmarshal(resp.Data, dst); err != nil {
				t.Fatal(err)
			}
		}
	}
	var ops, finance admin.TokenPair
	var user member.TokenPair
	call("POST", "/admin/v1/auth/login", "", `{"username":"test_operations","password":"fixture-only"}`, 200, &ops)
	call("POST", "/admin/v1/auth/login", "", `{"username":"test_finance","password":"fixture-only"}`, 200, &finance)
	call("POST", "/api/v1/auth/wechat-login", "", `{"code":"login-code"}`, 200, &user)
	const profile = "/api/v1/user/profile"
	const users = "/admin/v1/users"
	call("GET", profile, ops.AccessToken, "", 401, nil)
	call("GET", users, user.AccessToken, "", 401, nil)
	call("PUT", profile, user.AccessToken, `{"is_leader":true}`, 400, nil)
	call("PUT", profile, user.AccessToken, `{"nickname":"小李"}`, 200, nil)
	call("POST", "/api/v1/user/phone", user.AccessToken, `{"code":"phone-code"}`, 200, nil)
	var page struct {
		List  []member.Profile
		Total int
	}
	call("GET", users, ops.AccessToken, "", 200, &page)
	if page.Total != 1 || len(page.List) != 1 || page.List[0].Phone != "138****5678" || page.List[0].Nickname != "小李" {
		t.Fatal("profile was not visible in the masked back-office list")
	}
	path := fmt.Sprintf("%s/%d", users, page.List[0].ID)
	call("PUT", path, finance.AccessToken, `{"is_leader":true}`, 403, nil)
	call("PUT", path, ops.AccessToken, `{"is_leader":true,"unknown":true}`, 400, nil)
	call("GET", users+"/999", ops.AccessToken, "", 404, nil)
	for _, enabled := range []bool{true, true, false} {
		body := fmt.Sprintf(`{"is_leader":%t}`, enabled)
		var updated, detail, current member.Profile
		call("PUT", path, ops.AccessToken, body, 200, &updated)
		call("GET", path, ops.AccessToken, "", 200, &detail)
		call("GET", profile, user.AccessToken, "", 200, &current)
		if updated.IsLeader != enabled || updated != current || detail != current || current.ID != page.List[0].ID {
			t.Fatal("leader status differs between endpoints")
		}
	}
	var logs []foundation.AuditLog
	if err := s.DB.Where("action = ?", "user.leader").Order("id").Find(&logs).Error; err != nil ||
		len(logs) != 2 || logs[0].AfterSummary != "true" || logs[1].AfterSummary != "false" || logs[0].TraceID == "" {
		t.Fatal("expected one audit record per actual leader status change")
	}
}

func checkDocumentedRoutes(t *testing.T, r *gin.Engine) {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/swagger/doc.json", nil))
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &doc) != nil {
		t.Fatal("Swagger document unavailable")
	}
	for _, route := range r.Routes() {
		if !strings.HasPrefix(route.Path, "/admin/v1/") && !strings.HasPrefix(route.Path, "/api/v1/") {
			continue
		}
		path := strings.NewReplacer(":id", "{id}", ":key", "{key}").Replace(route.Path)
		if doc.Paths[path][strings.ToLower(route.Method)] == nil {
			t.Errorf("not documented: %s %s", route.Method, path)
		}
	}
}
