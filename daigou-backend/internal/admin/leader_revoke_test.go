package admin

import (
	"errors"
	"testing"

	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
)

func TestLeaderRevocationPermanentlyDisablesGrants(t *testing.T) {
	api, token := newUserAPI(t)
	const grant = `{"is_leader":true}`
	const revoke = `{"is_leader":false}`
	api.manage(t, token, "PUT", "/users/1", grant, 200)
	api.manage(t, token, "PUT", "/users/2", grant, 200)
	if err := api.db.Create(&[]group.LeaderScope{
		{UserID: 1, ProductID: 11, PickupPointID: 3, Enabled: true},
		{UserID: 1, ProductID: 12, PickupPointID: 4, Enabled: true},
		{UserID: 2, ProductID: 11, PickupPointID: 3, Enabled: true},
	}).Error; err != nil {
		t.Fatal(err)
	}
	// A late audit failure must roll the earlier scope update back too.
	if err := api.db.Exec(`CREATE TRIGGER reject_demotion BEFORE INSERT ON t_audit_log
		WHEN NEW.action = 'user.leader' BEGIN SELECT RAISE(ABORT, 'audit unavailable'); END`).Error; err != nil {
		t.Fatal(err)
	}
	api.manage(t, token, "PUT", "/users/1", revoke, 500)
	if err := group.CheckLeader(api.db, 1, 11, 3); err != nil {
		t.Fatalf("failed demotion changed access: %v", err)
	}
	if err := api.db.Exec("DROP TRIGGER reject_demotion").Error; err != nil {
		t.Fatal(err)
	}
	api.manage(t, token, "PUT", "/users/1", revoke, 200)
	api.manage(t, token, "PUT", "/users/1", revoke, 200)
	api.manage(t, token, "PUT", "/users/1", grant, 200)
	for _, pair := range [][2]uint64{{11, 3}, {12, 4}} {
		if err := group.CheckLeader(api.db, 1, pair[0], pair[1]); !errors.Is(err, endpoint.ErrForbidden) {
			t.Fatalf("grant %v restored after reappointment: %v", pair, err)
		}
	}
	if err := group.CheckLeader(api.db, 2, 11, 3); err != nil {
		t.Fatalf("other leader lost access: %v", err)
	}
	var logs []foundation.AuditLog
	if err := api.db.Where("action = ?", "leader_scope.revoke").Find(&logs).Error; err != nil || len(logs) != 1 ||
		logs[0].ObjectID != 1 || logs[0].BeforeSummary != "2" || logs[0].AfterSummary != "0" {
		t.Fatalf("scope audits: %+v, %v", logs, err)
	}
}
