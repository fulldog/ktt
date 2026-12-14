package admin

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
)

func newUserAPI(t *testing.T) (testAPI, string) {
	t.Helper()
	api := newTestAPI(t)
	if err := api.db.AutoMigrate(append(LabelModels(), &member.User{}, &group.LeaderScope{})...); err != nil {
		t.Fatal(err)
	}
	users := []member.User{
		{ID: 1, OpenID: "private-id", Nickname: "小李", Phone: "13812345678", AvatarURL: "avatar", Points: 99, Growth: 88, SessionVersion: 7},
		{ID: 2, OpenID: "other"},
		{ID: 3, OpenID: "third"},
	}
	if err := api.db.Create(&users).Error; err != nil {
		t.Fatal(err)
	}
	return api, api.login(t).AccessToken
}

func TestUserLabelsAndBlacklist(t *testing.T) {
	api, token := newUserAPI(t)
	check := func(data []byte, leader, blocked bool, labels ...string) {
		t.Helper()
		for _, private := range []string{"private-id", "openid", "13812345678", "session_version", "points", "growth"} {
			if bytes.Contains(data, []byte(private)) {
				t.Fatalf("private field returned: %s", private)
			}
		}
		u := parse[UserView](t, data)
		if u.ID != 1 || u.Nickname != "小李" || u.AvatarURL != "avatar" || u.Phone != "138****5678" ||
			u.IsLeader != leader || u.Blacklisted != blocked || u.Labels == nil || !slices.Equal(u.Labels, labels) {
			t.Fatalf("unexpected user: %+v", u)
		}
	}
	const path = "/users/1"
	check(api.manage(t, token, "GET", path, "", 200), false, false)
	check(api.manage(t, token, "PUT", path, `{"is_leader":true,"blacklisted":true,"labels":[" 团购 ","VIP"]}`, 200), true, true, "VIP", "团购")
	check(api.manage(t, token, "PUT", path, `{"labels":["VIP","团购"],"blacklisted":true}`, 200), true, true, "VIP", "团购")
	check(api.manage(t, token, "GET", path, "", 200), true, true, "VIP", "团购")
	api.manage(t, token, "PUT", "/users/2", `{"labels":["VIP"]}`, 200)

	for _, tc := range []struct {
		query string
		total int
		id    uint64
	}{
		{"label=VIP&is_leader=true&blacklisted=true", 1, 1},
		{"label=VIP&blacklisted=false", 1, 2},
		{"label=VIP&page=2&page_size=1", 2, 2},
		{"label=VI", 0, 0},
		{"label=团购&is_leader=false", 0, 0},
	} {
		t.Run(tc.query, func(t *testing.T) {
			data := api.manage(t, token, "GET", "/users?"+tc.query, "", 200)
			page := parse[struct {
				Total int
				List  []UserView
			}](t, data)
			if page.Total != tc.total || page.List == nil || len(page.List) != min(tc.total, 1) ||
				(tc.id != 0 && page.List[0].ID != tc.id) {
				t.Fatalf("unexpected page: %s", data)
			}
			if tc.id == 1 && (page.List[0].Phone != "138****5678" || !slices.Equal(page.List[0].Labels, []string{"VIP", "团购"})) {
				t.Fatalf("list lost masked phone or omitted other memberships: %s", data)
			}
		})
	}
	check(api.manage(t, token, "PUT", path, `{"is_leader":false}`, 200), false, true, "VIP", "团购")
	check(api.manage(t, token, "PUT", path, `{"blacklisted":false}`, 200), false, false, "VIP", "团购")
	check(api.manage(t, token, "PUT", path, `{"labels":[]}`, 200), false, false)
	check(api.manage(t, token, "GET", path, "", 200), false, false)
	other := parse[UserView](t, api.manage(t, token, "GET", "/users/2", "", 200))
	if !slices.Equal(other.Labels, []string{"VIP"}) {
		t.Fatal("clearing one user removed a shared label from another")
	}
	var logs []foundation.AuditLog
	if err := api.db.Where("object_type = ? AND object_id = ?", "user", 1).Order("id").Find(&logs).Error; err != nil {
		t.Fatal(err)
	}
	if len(logs) != 6 {
		t.Fatalf("expected one audit per actual change, got %+v", logs)
	}
	for _, log := range logs {
		if log.ActorID == 0 || log.ActorType != "admin" || log.BeforeSummary == log.AfterSummary {
			t.Fatalf("incomplete audit: %+v", log)
		}
	}
	if logs[4].Action != "user.blacklist" || logs[4].BeforeSummary != "true" || logs[4].AfterSummary != "false" ||
		logs[5].Action != "user.labels" || logs[5].BeforeSummary != `["VIP","团购"]` || logs[5].AfterSummary != `[]` {
		t.Fatalf("missing unblock or label removal audit: %+v", logs)
	}
	var user member.User
	if err := api.db.Take(&user, 1).Error; err != nil || user.Points != 99 || user.Growth != 88 || user.SessionVersion != 7 {
		t.Fatalf("unrelated account data changed: %v", err)
	}
}

func TestUserUpdateValidationAndRollback(t *testing.T) {
	api, token := newUserAPI(t)
	for _, body := range []string{
		`{}`, `{"unknown":true,"is_leader":true}`, `{"BLACKLISTED":true}`, `{"points":100}`, `{"labels":null,"is_leader":true}`,
		`{"blacklisted":"false"}`, `{"labels":[" "]}`, `{"labels":["A"," A "]}`, `{"labels":[1]}`, `{"is_leader":true}{}`,
		`{"labels":["` + strings.Repeat("字", 65) + `"]}`,
	} {
		api.manage(t, token, "PUT", "/users/1", body, 400)
	}
	for _, query := range []string{"label=+", "blacklisted=no", "is_leader=", "unsupported=1", "label=a&label=b"} {
		api.manage(t, token, "GET", "/users?"+query, "", 400)
	}
	api.manage(t, token, "PUT", "/users/999", `{"labels":["不存在"]}`, 404)
	api.manage(t, token, "PUT", "/users/1", `{"labels":["原标签"]}`, 200)
	if err := api.db.Exec(`CREATE TRIGGER reject_label_audit BEFORE INSERT ON t_audit_log
		WHEN NEW.action = 'user.labels' BEGIN SELECT RAISE(ABORT, 'audit unavailable'); END`).Error; err != nil {
		t.Fatal(err)
	}
	api.manage(t, token, "PUT", "/users/1", `{"is_leader":true,"blacklisted":true,"labels":["新标签"]}`, 500)
	u := parse[UserView](t, api.manage(t, token, "GET", "/users/1", "", 200))
	if u.IsLeader || u.Blacklisted || !slices.Equal(u.Labels, []string{"原标签"}) {
		t.Fatalf("partial update after failed audit: %+v", u)
	}
	var count int64
	if err := api.db.Model(&UserLabel{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("label definitions after rollback: %d, %v", count, err)
	}
	if err := api.db.Model(&foundation.AuditLog{}).Where("object_type = ?", "user").Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("user audits after rollback: %d, %v", count, err)
	}
}
