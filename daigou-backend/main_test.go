package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/app"
	"github.com/fulldog/ktt/daigou-backend/internal/config"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/store"
)

func TestHTTPAndCronShareLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := config.Config{LocalDB: ":memory:", JWTKey: make([]byte, 32), CronEnabled: true}
	s, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.Transaction(func(tx *gorm.DB) error {
		return foundation.EnqueueDemo(tx, "combined-service", nil)
	}); err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, &app.Process{Store: s, Config: cfg, Log: zap.NewNop()}, listener)
	}()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(12 * time.Second):
			t.Error("combined service did not shut down")
		}
	}()
	client := http.Client{Timeout: 3 * time.Second}
	checkReady := func() {
		t.Helper()
		resp, err := client.Get("http://" + listener.Addr().String() + "/readyz")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("readiness: %s", resp.Status)
		}
	}
	checkReady()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case <-tick.C:
			var count int64
			if err := s.DB.Model(&foundation.AuditLog{}).Where("action = ?", "demo.consumed").Count(&count).Error; err != nil {
				t.Fatal(err)
			}
			if count == 1 {
				checkReady()
				return
			}
		case <-timeout:
			t.Fatal("scheduled task was not consumed while serving HTTP")
		}
	}
}
