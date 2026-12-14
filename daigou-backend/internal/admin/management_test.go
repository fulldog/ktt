package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
)

func (api testAPI) manage(t *testing.T, token, method, path, body string, want int) json.RawMessage {
	t.Helper()
	req := httptest.NewRequest(method, "/admin/v1"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	api.router.ServeHTTP(w, req)
	var result struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	wantCode := 0
	if want != 200 {
		wantCode = want*100 + 1
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != want || result.Code != wantCode {
		t.Fatalf("%s %s: want %d, got %d (code %d)", method, path, want, w.Code, result.Code)
	}
	if bytes.Contains(w.Body.Bytes(), []byte("password")) || bytes.Contains(w.Body.Bytes(), []byte("$2a$")) {
		t.Fatal("private account fields returned")
	}
	return result.Data
}

func parse[T any](t *testing.T, data []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestRoleAndAccountLifecycle(t *testing.T) {
	api := newTestAPI(t)
	if _, err := pickup.SeedLocalPoints(api.db); err != nil {
		t.Fatal(err)
	}
	root := api.login(t).AccessToken
	api.manage(t, "", "GET", "/roles", "", 401)
	api.manage(t, root, "GET", "/admins?page_size=101", "", 400)
	catalog := parse[[]Permission](t, api.manage(t, root, "GET", "/permissions", "", 200))
	if len(catalog) == 0 {
		t.Fatal("empty permission catalog")
	}
	api.manage(t, root, "POST", "/roles", `{"code":"bad","name":"invalid","permissions":["A999"]}`, 400)
	api.manage(t, root, "POST", "/roles", `{"code":"bad","name":"invalid","permissions":["A07"]}`, 403)
	const body = `{"code":"support","name":"客服","permissions":["A05","A06"]}`
	r := parse[RoleView](t, api.manage(t, root, "POST", "/roles", body, 200))
	api.manage(t, root, "POST", "/roles", body, 409)
	rolePath := fmt.Sprintf("/roles/%d", r.ID)
	create := fmt.Sprintf(`{"username":"support","password":"test-password","role_id":%d,"pickup_point_id":1}`, r.ID)
	a := parse[AccountView](t, api.manage(t, root, "POST", "/admins", create, 200))
	api.manage(t, root, "POST", "/admins", create, 409)
	api.manage(t, root, "DELETE", rolePath, "", 409)
	api.manage(t, root, "DELETE", "/roles/1", "", 409)
	list := parse[struct {
		List  []AccountView
		Total int
	}](t, api.manage(t, root, "GET", "/admins?page_size=1&page=2", "", 200))
	if list.Total != 2 || len(list.List) != 1 || list.List[0] != a || !a.Enabled {
		t.Fatal("account list missing new account")
	}
	login := LoginRequest{"support", "test-password"}
	pair := parse[TokenPair](t, api.call(t, "login", "", login, 0))
	api.manage(t, pair.AccessToken, "GET", "/admins", "", 403)
	api.manage(t, pair.AccessToken, "GET", "/permissions", "", 200)
	roles := parse[struct{ List []RoleView }](t, api.manage(t, pair.AccessToken, "GET", "/roles", "", 200))
	if len(roles.List) != 2 || !slices.Equal(roles.List[1].Permissions, []string{"A05", "A06"}) {
		t.Fatal("role grants not returned")
	}
	api.manage(t, root, "PUT", rolePath, `{"name":"只读","permissions":["A06"]}`, 200)
	if err := SeedPermissions(context.Background(), api.db); err != nil {
		t.Fatal(err)
	}
	api.manage(t, pair.AccessToken, "GET", "/permissions", "", 403)
	api.manage(t, pair.AccessToken, "GET", "/roles", "", 200)
	target := fmt.Sprintf("/admins/%d", a.ID)
	disable := fmt.Sprintf(`{"role_id":%d,"pickup_point_id":2,"enabled":false}`, r.ID)
	api.manage(t, root, "PUT", target, disable, 200)
	api.call(t, "me", pair.AccessToken, nil, 40101)
	api.call(t, "login", "", login, 40301)
	api.manage(t, root, "DELETE", rolePath, "", 409)
	other := parse[RoleView](t, api.manage(t, root, "POST", "/roles", `{"code":"other","name":"其他","permissions":[]}`, 200))
	enable := fmt.Sprintf(`{"role_id":%d,"pickup_point_id":2,"enabled":true}`, other.ID)
	api.manage(t, root, "PUT", target, enable, 200)
	api.call(t, "refresh", "", RefreshRequest{pair.RefreshToken}, 40101)
	api.manage(t, root, "DELETE", rolePath, "", 200)
	api.manage(t, root, "DELETE", rolePath, "", 404)
	var count int64
	if err := api.db.Model(&rolePermission{}).Where("role_id = ?", r.ID).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("orphan grants after deletion")
	}
	if err := api.db.Model(&foundation.AuditLog{}).Where("action = ?", "admin.update").Count(&count).Error; err != nil || count != 2 {
		t.Fatal("account assignments missing audit events")
	}
}

func TestLocalRoleFixtures(t *testing.T) {
	api := newTestAPI(t)
	for _, password := range []string{"fixture-only", "do-not-overwrite"} {
		if err := SeedTestAccounts(context.Background(), api.db, password); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string][]string{
		"test_operations": {
			"A100", "A101", "A102", "A103", "A104", "A105", "A106", "A107", "A108", "A109",
			"A110", "A111", "A112", "A113", "A114", "A115", "A116", "A117", "A118", "A119",
			"A120", "A123", "A124", "A125",
			"A13", "A14", "A15", "A16", "A17", "A18", "A19", "A20", "A21", "A22", "A23",
			"A24", "A25", "A26", "A27", "A28", "A29", "A30", "A31", "A32", "A33", "A34",
			"A35", "A36", "A37", "A38", "A39", "A40", "A41", "A42", "A43", "A44", "A45",
			"A46", "A47", "A48", "A49", "A50", "A51", "A52", "A53", "A54", "A56", "A57",
			"A61", "A62", "A63", "A64", "A65", "A66",
			"A67", "A68", "A69", "A70", "A71", "A72", "A73", "A74", "A75",
			"A76", "A77", "A78", "A79", "A80", "A81", "A82", "A83", "A84", "A85", "A86",
			"A87", "A88", "A89", "A90", "A91", "A92", "A93", "A94", "A95", "A96", "A97",
			"A98", "A99",
		},
		"test_verifier": {"A126", "A59", "A60"},
		"test_finance":  {"A120", "A121", "A122", "A55", "A56", "A58"},
	} {
		t.Run(name, func(t *testing.T) {
			login := LoginRequest{name, "fixture-only"}
			pair := parse[TokenPair](t, api.call(t, "login", "", login, 0))
			me := parse[Identity](t, api.call(t, "me", pair.AccessToken, nil, 0))
			if !slices.Equal(me.Permissions, want) {
				t.Fatalf("grants %v, want %v", me.Permissions, want)
			}
			api.manage(t, pair.AccessToken, "POST", "/roles", "{}", 403)
		})
	}
}

func TestLegacyPointMustBeAssignedExplicitly(t *testing.T) {
	api := newTestAPI(t)
	ctx := context.Background()
	if err := SeedTestAccounts(ctx, api.db, "fixture-only"); err != nil {
		t.Fatal(err)
	}
	// A W03 number can match a new point by accident. The database value
	// must not grant scope or prevent a same-number reassignment via A12.
	var clerk account
	if err := api.db.Where("username = ?", "test_verifier").Take(&clerk).Error; err != nil {
		t.Fatal(err)
	}
	if err := api.db.Model(&clerk).Update("point_assigned", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := SeedTestAccounts(ctx, api.db, "different"); err != nil {
		t.Fatal(err)
	}
	check := func(want uint64) {
		t.Helper()
		login := LoginRequest{clerk.Username, "fixture-only"}
		pair := parse[TokenPair](t, api.call(t, "login", "", login, 0))
		me := parse[Identity](t, api.call(t, "me", pair.AccessToken, nil, 0))
		if me.PickupPointID != want {
			t.Fatalf("effective point = %d, want %d", me.PickupPointID, want)
		}
	}
	check(0)
	root := api.login(t).AccessToken
	body := fmt.Sprintf(`{"role_id":%d,"pickup_point_id":%d,"enabled":true}`, clerk.RoleID, clerk.PickupPointID)
	api.manage(t, root, "PUT", fmt.Sprintf("/admins/%d", clerk.ID), body, 200)
	check(clerk.PickupPointID)
}
