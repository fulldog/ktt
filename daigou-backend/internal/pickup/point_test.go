package pickup

import (
	"errors"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

func TestDeleteProtectsHistoricalReferences(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"))
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	if err := db.AutoMigrate(&Point{}, &foundation.AuditLog{}); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"CREATE TABLE t_admin (point_assigned INTEGER, pickup_point_id INTEGER)",
		"CREATE TABLE t_leader_scope (pickup_point_id INTEGER, enabled INTEGER)",
		"CREATE TABLE t_order (pickup_point_id INTEGER, status TEXT)",
		"CREATE TABLE t_group (pickup_point_ids TEXT, status TEXT)",
		"INSERT INTO t_admin VALUES (1,1),(0,2)",
		"INSERT INTO t_leader_scope VALUES (3,1),(4,0)",
		"INSERT INTO t_order VALUES (5,'completed'),(6,'cancelled')",
		`INSERT INTO t_group VALUES ('[12, 7]','completed'),('[8]','open')`,
	} {
		if err := db.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		id   uint64
		want error
	}{
		{"assigned admin", 1, catalog.ErrConflict},
		{"not assigned and not 12", 2, nil},
		{"leader grant", 3, catalog.ErrConflict},
		{"inactive grant", 4, catalog.ErrConflict},
		{"completed order", 5, catalog.ErrConflict},
		{"cancelled order", 6, catalog.ErrConflict},
		{"completed group", 7, catalog.ErrConflict},
		{"open group", 8, catalog.ErrConflict},
		{"first of several points", 12, catalog.ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.Create(&Point{ID: tc.id, Name: tc.name}).Error; err != nil {
				t.Fatal(err)
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Set("admin_id", uint64(7))
			c.Params = gin.Params{{Key: "id", Value: strconv.FormatUint(tc.id, 10)}}
			if _, err := Delete(c, db); !errors.Is(err, tc.want) {
				t.Fatalf("delete: %v, want %v", err, tc.want)
			}
			var n int64
			if err := db.Model(&Point{}).Where("id = ?", tc.id).Count(&n).Error; err != nil || (n == 1) != (tc.want != nil) {
				t.Fatalf("remaining point count: %d, error: %v", n, err)
			}
		})
	}
	var logs []foundation.AuditLog
	if err := db.Find(&logs).Error; err != nil || len(logs) != 1 || logs[0].ObjectID != 2 || logs[0].ActorID != 7 {
		t.Fatalf("delete audits: %+v, %v", logs, err)
	}
}
