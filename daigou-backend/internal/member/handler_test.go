package member

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/golang-jwt/jwt/v5"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
	"github.com/fulldog/ktt/daigou-backend/pkg/wechat"
)

const (
	testKey = "member-test-signing-key-for-local-tests"
	login   = "POST /auth/wechat-login"
	refresh = "POST /auth/refresh"
	profile = "GET /user/profile"
	edit    = "PUT /user/profile"
	phone   = "POST /user/phone"
)

type fakeWeChat struct{}

func (fakeWeChat) Login(_ context.Context, code string) (string, error) {
	switch code {
	case "login-one", "login-two":
		return "OpenID-private", nil
	case "secondary":
		return "openid-private", nil
	case "expired":
		return "", fmt.Errorf("private-error: %w", wechat.ErrInvalidCode)
	default:
		return "", errors.New("private-error")
	}
}

func (fakeWeChat) Phone(ctx context.Context, code string) (string, error) {
	if code == "phone-code" {
		return "13812345678", nil
	}
	return fakeWeChat{}.Login(ctx, code)
}

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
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
	if err := db.AutoMigrate(&User{}, &foundation.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	return db
}

type testAPI struct{ http.Handler }

func routes(db *gorm.DB, wx WeChat) testAPI {
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Header(response.TraceHeader, "trace-test") })
	Register(r.Group("/api/v1"), db, []byte(testKey), wx)
	return testAPI{r}
}

func (api testAPI) request(route, token, body string) *httptest.ResponseRecorder {
	method, path, _ := strings.Cut(route, " ")
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	api.ServeHTTP(w, req)
	return w
}

func (api testAPI) call(t *testing.T, route, token, body string, want int) json.RawMessage {
	t.Helper()
	w := api.request(route, token, body)
	var result struct {
		Code  int             `json:"code"`
		Data  json.RawMessage `json:"data"`
		Trace string          `json:"trace_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	status := http.StatusOK
	if want != 0 {
		status = want / 100
	}
	if w.Code != status || result.Code != want || result.Trace != "trace-test" {
		t.Fatalf("%s: got HTTP %d code %d trace %q, want %d/%d with trace", route, w.Code, result.Code, result.Trace, status, want)
	}
	if want != 0 && string(result.Data) != "null" {
		t.Fatalf("%s returned data on failure", route)
	}
	checkRedacted(t, w.Body.String())
	return result.Data
}

func checkRedacted(t *testing.T, raw string) {
	t.Helper()
	for _, s := range []string{"openid", "open_id", "13812345678", "private-error", "phone-code", "login-one", "session_version"} {
		if strings.Contains(strings.ToLower(raw), s) {
			t.Fatalf("sensitive field or value %q exposed", s)
		}
	}
}

func readData[T any](t *testing.T, data json.RawMessage) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (api testAPI) signIn(t *testing.T) TokenPair {
	t.Helper()
	return readData[TokenPair](t, api.call(t, login, "", `{"code":"login-one"}`, 0))
}

func refreshBody(token string) string {
	return fmt.Sprintf(`{"refresh_token":%q}`, token)
}

func TestProfileAndSessionLifecycle(t *testing.T) {
	db := testDB(t)
	api := routes(db, fakeWeChat{})
	first := api.signIn(t)
	data := api.call(t, profile, first.AccessToken, "", 0)
	initial := readData[Profile](t, data)
	if len(readData[map[string]any](t, data)) != 5 || initial.ID == 0 || initial.IsLeader || initial.Phone != "" {
		t.Fatal("unexpected initial profile")
	}
	api.call(t, edit, first.AccessToken, `{"nickname":" 小张 "}`, 0)
	api.call(t, edit, first.AccessToken, `{"avatar_url":"https://example.test/user.png"}`, 0)
	bound := readData[Profile](t, api.call(t, phone, first.AccessToken, `{"code":"phone-code"}`, 0))
	want := Profile{ID: initial.ID, Nickname: "小张", AvatarURL: "https://example.test/user.png", Phone: "138****5678"}
	if bound != want {
		t.Fatalf("bad profile after binding: %+v", bound)
	}
	var stored User
	if err := db.Take(&stored, initial.ID).Error; err != nil || stored.Phone != "13812345678" || stored.Profile() != want {
		t.Fatalf("unexpected persisted profile: %v", err)
	}
	for _, leader := range []bool{true, false, true} {
		if err := db.Model(&User{}).Where("id = ?", initial.ID).Update("is_leader", leader).Error; err != nil {
			t.Fatal(err)
		}
		want.IsLeader = leader
		if got := readData[Profile](t, api.call(t, profile, first.AccessToken, "", 0)); got != want {
			t.Fatalf("role change not reflected: %+v", got)
		}
	}
	second := readData[TokenPair](t, api.call(t, login, "", `{"code":"login-two"}`, 0))
	api.call(t, profile, first.AccessToken, "", 40101)
	api.call(t, refresh, "", refreshBody(first.RefreshToken), 40101)
	next := readData[TokenPair](t, api.call(t, refresh, "", refreshBody(second.RefreshToken), 0))
	api.call(t, profile, second.AccessToken, "", 40101)
	api.call(t, refresh, "", refreshBody(second.RefreshToken), 40101)
	if got := readData[Profile](t, api.call(t, profile, next.AccessToken, "", 0)); got != want {
		t.Fatalf("identity changed after login and refresh: %+v", got)
	}

	var logs []foundation.AuditLog
	actions := []string{"user.login", "user.profile", "user.profile", "user.phone", "user.login", "user.refresh"}
	if err := db.Order("id").Find(&logs).Error; err != nil || len(logs) != len(actions) {
		t.Fatalf("audit entries: %d, err: %v", len(logs), err)
	}
	for i, log := range logs {
		if log.Action != actions[i] || log.ActorType != "user" || log.ObjectType != "user" ||
			log.ActorID != initial.ID || log.ObjectID != initial.ID || log.TraceID != "trace-test" {
			t.Errorf("wrong actor, target, trace or action for event %d", i)
		}
	}
	raw := fmt.Sprint(logs)
	checkRedacted(t, raw)
	for _, s := range []string{"小张", "example.test", first.AccessToken, second.RefreshToken} {
		if strings.Contains(raw, s) {
			t.Fatal("audit contains raw user input or token")
		}
	}
	other := readData[TokenPair](t, api.call(t, login, "", `{"code":"secondary"}`, 0))
	if p := readData[Profile](t, api.call(t, profile, other.AccessToken, "", 0)); p.ID == initial.ID || p.IsLeader {
		t.Fatal("OpenIDs differing only in case were merged")
	}
}

func TestProfileAllowlist(t *testing.T) {
	api := routes(testDB(t), fakeWeChat{})
	pair := api.signIn(t)
	for _, tc := range []struct{ name, route, body string }{
		{"login role", login, `{"code":"login-one","is_leader":true}`},
		{"role", edit, `{"nickname":"x","is_leader":true}`},
		{"direct phone", edit, `{"nickname":"x","phone":"13812345678"}`},
		{"other account", edit, `{"nickname":"x","id":2}`},
		{"empty", edit, `{}`},
		{"blank", edit, `{"nickname":"  "}`},
		{"invalid avatar", edit, `{"avatar_url":"data:text/plain,x"}`},
		{"trailing json", edit, `{"nickname":"x"}{"is_leader":true}`},
		{"phone without code", phone, `{"phone":"13812345678"}`},
		{"phone override", phone, `{"code":"phone-code","phone":"13812345678"}`},
		{"blank code", phone, `{"code":" "}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api.call(t, tc.route, pair.AccessToken, tc.body, 40001)
		})
	}
	p := readData[Profile](t, api.call(t, profile, pair.AccessToken, "", 0))
	if p.IsLeader || p.Phone != "" || p.Nickname != "" {
		t.Fatal("rejected edit changed the user's profile")
	}
}

func TestChannelFailuresAndDisabledWeChat(t *testing.T) {
	db := testDB(t)
	api := routes(db, fakeWeChat{})
	pair := api.signIn(t)
	disabled := routes(db, nil)
	for _, route := range []string{login, phone} {
		api.call(t, route, pair.AccessToken, `{"code":"expired"}`, 40001)
		api.call(t, route, pair.AccessToken, `{"code":"unavailable"}`, 50301)
		disabled.call(t, route, pair.AccessToken, `{"code":"valid"}`, 50301)
	}
	next := readData[TokenPair](t, disabled.call(t, refresh, "", refreshBody(pair.RefreshToken), 0))
	disabled.call(t, edit, next.AccessToken, `{"nickname":"张三"}`, 0)
	disabled.call(t, profile, next.AccessToken, "", 0)
}

func TestTokenContract(t *testing.T) {
	api := routes(testDB(t), fakeWeChat{})
	pair := api.signIn(t)
	api.call(t, profile, "", "", 40101)
	api.call(t, edit, "", `{"nickname":"x"}`, 40101)
	api.call(t, phone, "", `{"code":"phone-code"}`, 40101)
	api.call(t, refresh, "", `{}`, 40001)
	api.call(t, profile, pair.RefreshToken, "", 40101)
	api.call(t, refresh, "", refreshBody(pair.AccessToken), 40101)
	for _, tc := range []struct {
		name, token string
		ttl         time.Duration
	}{
		{"access", pair.AccessToken, 2 * time.Hour},
		{"refresh", pair.RefreshToken, 30 * 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c claims
			_, err := jwt.ParseWithClaims(tc.token, &c, func(*jwt.Token) (any, error) {
				return []byte(testKey), nil
			}, jwt.WithValidMethods([]string{"HS256"}))
			if err != nil || c.Issuer == "" || c.Issuer == "daigou-admin" || c.Type != tc.name ||
				c.IssuedAt == nil || c.ExpiresAt == nil || c.ExpiresAt.Sub(c.IssuedAt.Time) != tc.ttl {
				t.Fatalf("wrong token contract: %v", err)
			}
			reject := func(method jwt.SigningMethod, invalid claims) {
				t.Helper()
				raw, err := jwt.NewWithClaims(method, invalid).SignedString([]byte(testKey))
				if err != nil {
					t.Fatal(err)
				}
				if tc.name == "access" {
					api.call(t, profile, raw, "", 40101)
				} else {
					api.call(t, refresh, "", refreshBody(raw), 40101)
				}
			}
			reject(jwt.SigningMethodHS512, c)
			admin := c
			admin.Issuer = "daigou-admin"
			reject(jwt.SigningMethodHS256, admin)
			c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Minute))
			reject(jwt.SigningMethodHS256, c)
			c.ExpiresAt = nil
			reject(jwt.SigningMethodHS256, c)
		})
	}
}

func TestConcurrentLoginAndRefresh(t *testing.T) {
	db := testDB(t)
	api := routes(db, fakeWeChat{})
	const n = 8
	run := func(route, body string, wantOK int) {
		t.Helper()
		statuses := make(chan int, n)
		for range n {
			go func() { statuses <- api.request(route, "", body).Code }()
		}
		ok := 0
		for range n {
			switch status := <-statuses; status {
			case http.StatusOK:
				ok++
			case http.StatusUnauthorized:
			default:
				t.Errorf("%s: unexpected HTTP %d", route, status)
			}
		}
		if ok != wantOK {
			t.Fatalf("%s: got %d successful requests, want %d", route, ok, wantOK)
		}
	}
	run(login, `{"code":"login-one"}`, n)
	var users []User
	if err := db.Find(&users).Error; err != nil || len(users) != 1 || users[0].SessionVersion != n {
		t.Fatalf("concurrent login did not serialize: %d users, err: %v", len(users), err)
	}
	run(refresh, refreshBody(api.signIn(t).RefreshToken), 1)
}

func TestAuditFailureRollsBack(t *testing.T) {
	db := testDB(t)
	api := routes(db, fakeWeChat{})
	pair := api.signIn(t)
	if err := db.Migrator().DropTable(&foundation.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	api.call(t, login, "", `{"code":"secondary"}`, 50001)
	api.call(t, login, "", `{"code":"login-two"}`, 50001)
	api.call(t, refresh, "", refreshBody(pair.RefreshToken), 50001)
	api.call(t, edit, pair.AccessToken, `{"nickname":"x"}`, 50001)
	api.call(t, phone, pair.AccessToken, `{"code":"phone-code"}`, 50001)
	p := readData[Profile](t, api.call(t, profile, pair.AccessToken, "", 0))
	var count int64
	if err := db.Model(&User{}).Count(&count).Error; err != nil || count != 1 || p.Nickname != "" || p.Phone != "" {
		t.Fatalf("uncommitted changes visible after audit failure: %v", err)
	}
}
