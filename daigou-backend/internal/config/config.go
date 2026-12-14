// Package config loads process settings without logging secret values.
package config

import (
	"errors"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/viper"
)

type Config struct {
	HTTPAddr      string
	CronEnabled   bool
	MySQLDSN      string
	RedisAddr     string
	RedisPassword string
	RedisDB       int
	LocalDB       string
	JWTKey        []byte
	WeChatAppID   string
	WeChatSecret  string
	WeChatPush    bool
	MediaDir      string
	MediaBaseURL  string
}

// Load uses the explicitly selected YAML file, then environment overrides.
// Only the API needs the signing key; it is never read from a YAML file.
func Load(api bool) (Config, error) {
	v := viper.New()
	v.SetEnvPrefix("KTT")
	v.AutomaticEnv()
	v.SetDefault("http_addr", "127.0.0.1:8080")
	v.SetDefault("cron_enabled", true)
	v.SetDefault("media_dir", "uploads")
	v.SetDefault("media_base_url", "/media")
	v.SetDefault("redis_db", 0)
	if path := os.Getenv("KTT_CONFIG"); path != "" {
		v.SetConfigFile(path)
		if err := v.ReadInConfig(); err != nil {
			return Config{}, errors.New("KTT_CONFIG: cannot read or parse configuration")
		}
	}
	c := Config{
		HTTPAddr:      v.GetString("http_addr"),
		MySQLDSN:      v.GetString("mysql_dsn"),
		RedisAddr:     v.GetString("redis_addr"),
		RedisPassword: v.GetString("redis_password"),
		LocalDB:       v.GetString("local_db"),
	}
	if c.LocalDB != "" {
		if c.MySQLDSN != "" || c.RedisAddr != "" {
			return Config{}, errors.New("KTT_LOCAL_DB cannot be combined with MySQL or Redis")
		}
	} else {
		if strings.TrimSpace(c.MySQLDSN) == "" {
			return Config{}, errors.New("KTT_MYSQL_DSN is required")
		}
		if _, _, err := net.SplitHostPort(c.RedisAddr); err != nil {
			return Config{}, errors.New("KTT_REDIS_ADDR must be host:port")
		}
		n, err := strconv.Atoi(v.GetString("redis_db"))
		if err != nil || n < 0 {
			return Config{}, errors.New("KTT_REDIS_DB must be a non-negative integer")
		}
		c.RedisDB = n
	}
	if api {
		enabled, err := strconv.ParseBool(v.GetString("cron_enabled"))
		if err != nil {
			return Config{}, errors.New("KTT_CRON_ENABLED must be true or false")
		}
		c.CronEnabled = enabled
		host, _, err := net.SplitHostPort(c.HTTPAddr)
		if err != nil {
			return Config{}, errors.New("KTT_HTTP_ADDR must be host:port")
		}
		if c.LocalDB != "" && !net.ParseIP(host).IsLoopback() {
			return Config{}, errors.New("local mode requires loopback KTT_HTTP_ADDR")
		}
		c.JWTKey = []byte(os.Getenv("KTT_JWT_SECRET"))
		if len(strings.TrimSpace(string(c.JWTKey))) < 32 {
			return Config{}, errors.New("KTT_JWT_SECRET requires at least 32 bytes")
		}
		c.WeChatAppID = strings.TrimSpace(os.Getenv("KTT_WECHAT_APP_ID"))
		c.WeChatSecret = strings.TrimSpace(os.Getenv("KTT_WECHAT_APP_SECRET"))
		if (c.WeChatAppID == "") != (c.WeChatSecret == "") {
			return Config{}, errors.New("KTT_WECHAT_APP_ID and KTT_WECHAT_APP_SECRET must be provided together")
		}
		push := os.Getenv("KTT_WECHAT_PUSH_ENABLED")
		if push == "" {
			push = "false"
		}
		c.WeChatPush, err = strconv.ParseBool(push)
		if err != nil {
			return Config{}, errors.New("KTT_WECHAT_PUSH_ENABLED must be true or false")
		}
		c.MediaDir = strings.TrimSpace(v.GetString("media_dir"))
		if c.MediaDir == "" {
			return Config{}, errors.New("KTT_MEDIA_DIR must be a directory")
		}
		c.MediaBaseURL = strings.TrimRight(strings.TrimSpace(v.GetString("media_base_url")), "/")
		if c.MediaBaseURL != "/media" {
			base, err := url.Parse(c.MediaBaseURL)
			if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil ||
				base.ForceQuery || base.RawQuery != "" || base.Fragment != "" {
				return Config{}, errors.New("KTT_MEDIA_BASE_URL must be /media or an HTTPS prefix without credentials, query or fragment")
			}
		}
	}
	return c, nil
}
