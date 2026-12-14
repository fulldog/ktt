package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSettings(t *testing.T) {
	for _, key := range []string{"CONFIG", "LOCAL_DB", "MYSQL_DSN", "REDIS_ADDR", "REDIS_DB",
		"JWT_SECRET", "HTTP_ADDR", "CRON_ENABLED", "WECHAT_APP_ID", "WECHAT_APP_SECRET", "MEDIA_DIR", "MEDIA_BASE_URL"} {
		t.Setenv("KTT_"+key, "")
	}
	if _, err := Load(true); err == nil || !strings.Contains(err.Error(), "KTT_MYSQL_DSN") {
		t.Fatalf("missing required database setting: %v", err)
	}
	t.Setenv("KTT_LOCAL_DB", "dev.db")
	if _, err := Load(false); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KTT_JWT_SECRET", "short-secret")
	if _, err := Load(true); err == nil || !strings.Contains(err.Error(), "KTT_JWT_SECRET") || strings.Contains(err.Error(), "short-secret") {
		t.Fatalf("invalid signing key should report only the field: %v", err)
	}
	t.Setenv("KTT_JWT_SECRET", strings.Repeat("x", 32))
	t.Setenv("KTT_HTTP_ADDR", "0.0.0.0:8080")
	if _, err := Load(true); err == nil {
		t.Fatal("local mode should not expose the API externally")
	}
	t.Setenv("KTT_HTTP_ADDR", "127.0.0.1:8081")
	if cfg, err := Load(true); err != nil || !cfg.CronEnabled {
		t.Fatalf("cron should run by default: %v", err)
	}
	if cfg, err := Load(true); err != nil || cfg.MediaDir != "uploads" || cfg.MediaBaseURL != "/media" {
		t.Fatalf("unexpected local media defaults: %v", err)
	}
	t.Setenv("KTT_MEDIA_BASE_URL", "https://cdn.example.test/media?bad=1")
	if _, err := Load(true); err == nil || !strings.Contains(err.Error(), "KTT_MEDIA_BASE_URL") {
		t.Fatal("invalid CDN prefix accepted")
	}
	t.Setenv("KTT_MEDIA_BASE_URL", "https://cdn.example.test/media/")
	if cfg, err := Load(true); err != nil || cfg.MediaBaseURL != "https://cdn.example.test/media" {
		t.Fatal("CDN prefix not normalized")
	}
	t.Setenv("KTT_WECHAT_APP_ID", "test-app")
	if _, err := Load(true); err == nil || !strings.Contains(err.Error(), "KTT_WECHAT_APP_SECRET") {
		t.Fatal("partial WeChat credentials accepted")
	}
	if _, err := Load(false); err != nil {
		t.Fatal("setup must be independent of WeChat")
	}
	t.Setenv("KTT_WECHAT_APP_SECRET", "test-value")
	if cfg, err := Load(true); err != nil || cfg.WeChatAppID != "test-app" || cfg.WeChatSecret != "test-value" {
		t.Fatal("WeChat configuration not loaded")
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("redis_addr: localhost:16379\nhttp_addr: localhost:9000\ncron_enabled: false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KTT_CONFIG", path)
	t.Setenv("KTT_MYSQL_DSN", "test")
	if _, err := Load(true); err == nil {
		t.Fatal("mixed database settings accepted")
	}
	t.Setenv("KTT_LOCAL_DB", "")
	cfg, err := Load(true)
	if err != nil || cfg.HTTPAddr != "127.0.0.1:8081" || cfg.RedisAddr != "localhost:16379" || cfg.CronEnabled {
		t.Fatalf("configuration precedence failed: %v", err)
	}
	t.Setenv("KTT_CRON_ENABLED", "true")
	if cfg, err := Load(true); err != nil || !cfg.CronEnabled {
		t.Fatalf("cron environment override failed: %v", err)
	}
	t.Setenv("KTT_CRON_ENABLED", "invalid")
	if _, err := Load(true); err == nil || !strings.Contains(err.Error(), "KTT_CRON_ENABLED") {
		t.Fatal("invalid scheduler setting was not rejected")
	}
	if _, err := Load(false); err != nil {
		t.Fatalf("setup must not depend on the scheduler setting: %v", err)
	}
}
