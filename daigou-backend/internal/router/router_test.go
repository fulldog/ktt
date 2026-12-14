package router

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/fulldog/ktt/daigou-backend/internal/admin"
	"github.com/fulldog/ktt/daigou-backend/internal/config"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/store"
)

func TestHTTPContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	s, err := store.Open(ctx, config.Config{LocalDB: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const password = "test-only-private-value"
	if err := admin.Bootstrap(ctx, s.DB, "tester", password); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	log := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(&logs), zap.InfoLevel))
	r := New(s, config.Config{JWTKey: bytes.Repeat([]byte("k"), 32), MediaDir: t.TempDir()}, log, nil, nil)
	r.GET("/panic", func(*gin.Context) { panic(password) })
	for _, tc := range []struct {
		path   string
		status int
		body   string
	}{
		{"/healthz", 200, `"code":0`},
		{"/readyz", 200, `"code":0`},
		{"/admin/v1/auth/me", 401, `"code":40101`},
		{"/api/v1/user/profile", 401, `"code":40101`},
		{"/admin/v1/auth/login", 405, `"code":40501`},
		{"/not-found", 404, `"code":40401`},
		{"/panic", 500, `"code":50001`},
		{"/swagger/index.html", 200, "swagger-ui"},
		{"/swagger/doc.json", 200, "/admin/v1/auth/refresh"},
		{"/metrics", 200, "ktt_http_request_duration_seconds_count"},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, tc.path+"?value="+password, nil)
		req.Header.Set("Authorization", "Bearer "+password)
		r.ServeHTTP(w, req)
		id := w.Header().Get("X-Request-ID")
		if w.Code != tc.status || id == "" || !strings.Contains(w.Body.String(), tc.body) || strings.Contains(w.Body.String(), password) {
			t.Errorf("unexpected response for %s: status=%d trace=%q", tc.path, w.Code, id)
		}
		if tc.status >= 400 && !strings.Contains(w.Body.String(), `"trace_id":"`+id+`"`) {
			t.Errorf("error trace mismatch at %s", tc.path)
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/v1/auth/login", strings.NewReader(`{"username":"tester","password":"`+password+`"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	var result struct {
		TraceID string          `json:"trace_id"`
		Data    admin.TokenPair `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != 200 || result.TraceID == "" {
		t.Fatal("login response missing trace")
	}
	var entry foundation.AuditLog
	if err := s.DB.Where("action = ?", "admin.login").Take(&entry).Error; err != nil || entry.TraceID != result.TraceID {
		t.Fatal("session and audit record do not share a trace")
	}
	if !strings.Contains(logs.String(), result.TraceID) {
		t.Fatal("request ID missing in access log")
	}
	for _, secret := range []string{password, result.Data.AccessToken, result.Data.RefreshToken} {
		if secret == "" || strings.Contains(logs.String(), secret) {
			t.Fatal("missing auth data or private value in log")
		}
	}
}
