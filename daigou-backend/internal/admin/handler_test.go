package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
)

const testKey = "admin-session-test-key-32-bytes!"

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := db.AutoMigrate(append(Models(), &foundation.AuditLog{}, &pickup.Point{})...); err != nil {
		t.Fatal(err)
	}
	if err := SeedPermissions(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestBootstrap(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	if err := Bootstrap(ctx, db, "operator", ""); err == nil {
		t.Fatal("empty initial password accepted")
	}
	if err := Bootstrap(ctx, db, "operator", "initial"); err != nil {
		t.Fatal(err)
	}
	if err := Bootstrap(ctx, db, "other", "changed"); err != nil {
		t.Fatal(err)
	}
	for _, model := range []any{&account{}, &role{}} {
		var n int64
		if err := db.Model(model).Count(&n).Error; err != nil || n != 1 {
			t.Fatalf("%T count: %d, err: %v", model, n, err)
		}
	}
	var a account
	if err := db.Take(&a).Error; err != nil {
		t.Fatal(err)
	}
	if a.Username != "operator" || bcrypt.CompareHashAndPassword([]byte(a.PasswordHash), []byte("initial")) != nil {
		t.Fatal("initial credentials not preserved")
	}
}

type testAPI struct {
	db     *gorm.DB
	router http.Handler
}

func newTestAPI(t *testing.T) testAPI {
	t.Helper()
	db := testDB(t)
	if err := Bootstrap(context.Background(), db, "operator", "test-password"); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	Register(r.Group("/admin/v1"), db, []byte(testKey), media.New(t.TempDir(), ""))
	return testAPI{db, r}
}

func (api testAPI) call(t *testing.T, action, token string, body any, wantCode int) json.RawMessage {
	t.Helper()
	method := http.MethodPost
	if action == "me" {
		method = http.MethodGet
	}
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, "/admin/v1/auth/"+action, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	api.router.ServeHTTP(w, req)
	var result struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("%s: HTTP %d, invalid JSON: %v", action, w.Code, err)
	}
	wantStatus := http.StatusOK
	if wantCode != 0 {
		wantStatus = wantCode / 100
	}
	if w.Code != wantStatus || result.Code != wantCode {
		t.Fatalf("%s: HTTP %d code %d, want HTTP %d code %d", action, w.Code, result.Code, wantStatus, wantCode)
	}
	return result.Data
}

func (api testAPI) login(t *testing.T) TokenPair {
	t.Helper()
	data := api.call(t, "login", "", LoginRequest{"operator", "test-password"}, 0)
	var pair TokenPair
	if err := json.Unmarshal(data, &pair); err != nil {
		t.Fatal(err)
	}
	return pair
}

func TestSessionLifecycle(t *testing.T) {
	api := newTestAPI(t)
	first := api.login(t)
	var identity map[string]any
	if err := json.Unmarshal(api.call(t, "me", first.AccessToken, nil, 0), &identity); err != nil {
		t.Fatal(err)
	}
	if len(identity) != 7 || identity["permissions"] == nil || identity["username"] != "operator" || identity["role_code"] != "admin" ||
		identity["pickup_point_id"] != float64(0) || identity["id"] == nil || identity["role_id"] == nil ||
		identity["role_name"] == nil {
		t.Fatal("unexpected public identity fields")
	}
	second := api.login(t)
	api.call(t, "me", first.AccessToken, nil, 40101)
	api.call(t, "refresh", "", RefreshRequest{first.RefreshToken}, 40101)

	var next TokenPair
	data := api.call(t, "refresh", "", RefreshRequest{second.RefreshToken}, 0)
	if err := json.Unmarshal(data, &next); err != nil {
		t.Fatal(err)
	}
	api.call(t, "refresh", "", RefreshRequest{second.RefreshToken}, 40101)
	api.call(t, "me", second.AccessToken, nil, 40101)
	api.call(t, "logout", second.AccessToken, nil, 40101)
	api.call(t, "me", next.AccessToken, nil, 0)
	api.call(t, "logout", next.AccessToken, nil, 0)
	api.call(t, "me", next.AccessToken, nil, 40101)
	api.call(t, "refresh", "", RefreshRequest{next.RefreshToken}, 40101)
	var actions []string
	if err := api.db.Model(&foundation.AuditLog{}).Order("id").Pluck("action", &actions).Error; err != nil {
		t.Fatal(err)
	}
	if len(actions) != 4 || actions[0] != "admin.login" || actions[1] != "admin.login" ||
		actions[2] != "admin.refresh" || actions[3] != "admin.logout" {
		t.Fatalf("unexpected audit events: %v", actions)
	}
}

func TestDisabledAccount(t *testing.T) {
	api := newTestAPI(t)
	pair := api.login(t)
	if err := api.db.Model(&account{}).Where("username = ?", "operator").Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	api.call(t, "login", "", LoginRequest{"operator", "test-password"}, 40301)
	api.call(t, "me", pair.AccessToken, nil, 40301)
	api.call(t, "refresh", "", RefreshRequest{pair.RefreshToken}, 40301)
	api.call(t, "logout", pair.AccessToken, nil, 40301)
}

func TestTokenContract(t *testing.T) {
	api := newTestAPI(t)
	api.call(t, "login", "", LoginRequest{}, 40001)
	api.call(t, "login", "", LoginRequest{"operator", "wrong"}, 40101)
	api.call(t, "refresh", "", RefreshRequest{}, 40001)
	api.call(t, "me", "", nil, 40101)
	pair := api.login(t)
	api.call(t, "me", pair.RefreshToken, nil, 40101)
	api.call(t, "logout", pair.RefreshToken, nil, 40101)
	api.call(t, "refresh", "", RefreshRequest{pair.AccessToken}, 40101)

	for _, tc := range []struct {
		kind, raw string
		ttl       time.Duration
	}{
		{"access", pair.AccessToken, 2 * time.Hour},
		{"refresh", pair.RefreshToken, 30 * 24 * time.Hour},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			var c claims
			_, err := jwt.ParseWithClaims(tc.raw, &c, func(*jwt.Token) (any, error) {
				return []byte(testKey), nil
			}, jwt.WithValidMethods([]string{"HS256"}))
			if err != nil || c.Type != tc.kind || c.IssuedAt == nil || c.ExpiresAt == nil ||
				c.ExpiresAt.Sub(c.IssuedAt.Time) != tc.ttl {
				t.Fatalf("invalid token type, signature or lifetime: %v", err)
			}
			if tc.kind == "access" {
				other, err := jwt.NewWithClaims(jwt.SigningMethodHS512, c).SignedString([]byte(testKey))
				if err != nil {
					t.Fatal(err)
				}
				api.call(t, "me", other, nil, 40101)
			}
		})
	}
}

func TestStaleVersionCannotAdvance(t *testing.T) {
	api := newTestAPI(t)
	pair := api.login(t)
	h := handler{db: api.db, key: []byte(testKey)}
	ctx := context.Background()
	// Simulate a request paused after validation while another request rotates.
	stale, err := h.session(ctx, pair.RefreshToken, refreshToken)
	if err != nil {
		t.Fatal(err)
	}
	api.call(t, "refresh", "", RefreshRequest{pair.RefreshToken}, 0)
	if err := h.advance(ctx, stale, "admin.refresh", "test"); !errors.Is(err, errInvalid) {
		t.Fatalf("stale update: got %v, want invalid session", err)
	}
}
