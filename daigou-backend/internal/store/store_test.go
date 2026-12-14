package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/admin"
	"github.com/fulldog/ktt/daigou-backend/internal/config"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

func TestSQLiteSchema(t *testing.T) {
	exercise(t, config.Config{LocalDB: ":memory:"})
}

func TestW03PointMigration(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, config.Config{LocalDB: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Reproduce the pre-W04 schema without the assignment confirmation flag.
	type legacyAdmin struct {
		ID             uint64 `gorm:"primaryKey"`
		Username       string `gorm:"size:64;not null;uniqueIndex"`
		PasswordHash   string `gorm:"size:60;not null"`
		RoleID         uint64 `gorm:"not null;index"`
		PickupPointID  uint64 `gorm:"not null"`
		Enabled        bool   `gorm:"not null"`
		SessionVersion uint64 `gorm:"not null;default:0"`
		CreatedAt      time.Time
		UpdatedAt      time.Time
	}
	if err := s.DB.Table("t_admin").AutoMigrate(&legacyAdmin{}); err != nil {
		t.Fatal(err)
	}
	a := legacyAdmin{Username: "legacy", PasswordHash: "test-only", RoleID: 1, PickupPointID: 1, Enabled: true, SessionVersion: 3}
	if err := s.DB.Table("t_admin").Create(&a).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		var n int64
		if err := s.DB.Table("t_admin").Where("username = ? AND pickup_point_id = ? AND point_assigned = ? AND session_version = ?", "legacy", 1, false, 3).
			Count(&n).Error; err != nil || n != 1 {
			t.Fatalf("migration changed legacy account or granted point access: %v", err)
		}
	}
}

func TestW01Upgrade(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, config.Config{LocalDB: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// W01 had accounts and roles, but no catalog, role links or members.
	if err := s.DB.AutoMigrate(append(foundation.Models(), admin.Models()[:2]...)...); err != nil {
		t.Fatal(err)
	}
	if err := admin.Bootstrap(ctx, s.DB, "original", "local-only"); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSchema(ctx); err == nil {
		t.Fatal("old schema accepted without setup")
	}
	for range 2 {
		if err := s.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.CheckSchema(ctx); err != nil {
			t.Fatal(err)
		}
		var n int64
		err := s.DB.Table("t_admin a").
			Joins("JOIN t_role_permission rp ON rp.role_id = a.role_id").
			Joins("JOIN t_permission p ON p.id = rp.permission_id").
			Where("a.username = ? AND p.code = ?", "original", "A07").Count(&n).Error
		if err != nil || n != 1 {
			t.Fatalf("original administrator should have one role creation grant, got %d: %v", n, err)
		}
		if err := s.DB.Table("t_admin").Count(&n).Error; err != nil || n != 1 {
			t.Fatal("migration should not create test accounts")
		}
	}
}

// Only connect to the isolated test stack, never the application's configured database.
func TestMySQLRedis(t *testing.T) {
	if os.Getenv("KTT_INTEGRATION") != "1" {
		t.Skip("requires compose.test.yaml and KTT_INTEGRATION=1")
	}
	pass, redisPass := os.Getenv("KTT_TEST_PASSWORD"), os.Getenv("KTT_REDIS_PASSWORD")
	if pass == "" || redisPass == "" {
		t.Fatal("missing test stack passwords")
	}
	exercise(t, config.Config{
		MySQLDSN:  "ktt_test:" + pass + "@tcp(127.0.0.1:13306)/ktt_test",
		RedisAddr: "127.0.0.1:16379", RedisPassword: redisPass,
	})
}

func exercise(t *testing.T, cfg config.Config) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("demo:%d", time.Now().UnixNano())
	if s.cache != nil {
		if err := s.cache.Set(ctx, key, "ready", time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
		if v, err := s.cache.Get(ctx, key).Result(); err != nil || v != "ready" {
			t.Fatal("Redis round trip failed")
		}
	}
	abort := errors.New("business rollback")
	req := foundation.Request{ActorType: "test", RequestKey: key, Operation: "smoke"}
	_, err = foundation.Do(ctx, s.DB, req, func(tx *gorm.DB) (string, error) {
		if err := foundation.EnqueueDemo(tx, key, nil); err != nil {
			return "", err
		}
		return "", abort
	})
	if !errors.Is(err, abort) {
		t.Fatalf("expected rollback: %v", err)
	}
	var count int64
	if err := s.DB.Model(&foundation.LocalMessage{}).Where("event_key = ?", key).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("rolled back event should not be visible")
	}
	var executions atomic.Int32
	fn := func(tx *gorm.DB) (string, error) {
		executions.Add(1)
		return key, foundation.EnqueueDemo(tx, key, nil)
	}
	var group sync.WaitGroup
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			if ref, err := foundation.Do(ctx, s.DB, req, fn); err != nil || ref != key {
				t.Errorf("unexpected result %s, %v", ref, err)
			}
		}()
	}
	group.Wait()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if ref, err := foundation.Do(ctx, s.DB, req, fn); err != nil || ref != key || executions.Load() != 1 {
		t.Fatalf("expected one committed effect across migrations: %d, %v", executions.Load(), err)
	}
	var handled atomic.Int32
	handle := func(_ context.Context, event string, _ []byte) error {
		if event != key {
			return errors.New("unexpected event: start a clean test stack without workers")
		}
		handled.Add(1)
		return nil
	}
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			if _, err := foundation.RunOnce(ctx, s.DB, handle); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	if handled.Load() != 1 {
		t.Fatalf("demo executed %d times", handled.Load())
	}
}
