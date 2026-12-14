package group

import (
	"context"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

func TestOverlappingCloseDueBatches(t *testing.T) {
	f := setup(t)
	groups := make([]Group, 102)
	for i := range groups {
		groups[i] = Group{
			LeaderID: 7, ZoneID: 2, Status: "open", Decision: "pending", Version: 1, CutoffAt: f.now,
			PickupPointIDs: []uint64{3}, PickupStart: f.now.Add(time.Hour), PickupEnd: f.now.Add(2 * time.Hour),
		}
	}
	groups[0].CutoffAt = f.now.Add(time.Second)
	must(t, f.db.CreateInBatches(&groups, 25).Error)
	results := make(chan error, 3)
	for range 2 {
		go func() { results <- CloseDue(context.Background(), f.db) }()
	}
	go func() {
		_, err := cutoff(f.db, actor{kind: "admin", id: 100}, groups[1].ID, 1)
		results <- err
	}()
	for range 3 {
		must(t, <-results)
	}
	var closed, logs int64
	must(t, f.db.Model(&Group{}).Where("status = 'closed' AND decision = 'pending' AND version = 2").Count(&closed).Error)
	must(t, f.db.Model(&foundation.AuditLog{}).Where("action = ?", "group.close").Count(&logs).Error)
	if closed != 101 || logs != closed {
		t.Fatalf("closed=%d audit=%d", closed, logs)
	}
}

// Check the MySQL dialect without a network connection. This guards SQL
// generation only; real lock contention requires an isolated MySQL deployment.
func TestMySQLLockSQL(t *testing.T) {
	f := setup(t)
	pool, err := f.db.DB()
	must(t, err)
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: pool, SkipInitializeWithVersion: true}),
		&gorm.Config{DryRun: true, DisableAutomaticPing: true})
	must(t, err)
	query := visible(db).Clauses(readLock).Take(&Group{}, 1)
	must(t, query.Error)
	if sql := query.Statement.SQL.String(); !strings.Contains(sql, "FROM `t_group`") || !strings.HasSuffix(sql, "FOR SHARE") {
		t.Fatalf("unexpected MySQL visibility query: %s", sql)
	}
	query = db.Clauses(writeLock).Where("group_id = ?", 1).Order("sku_id").Find(&[]Item{})
	must(t, query.Error)
	if sql := query.Statement.SQL.String(); !strings.HasSuffix(sql, "ORDER BY sku_id FOR UPDATE") {
		t.Fatalf("unexpected MySQL item locks: %s", sql)
	}
}
