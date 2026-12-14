// Package store owns the database and cache connections of one process.
package store

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/glebarez/sqlite"
	driver "github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/fulldog/ktt/daigou-backend/internal/admin"
	"github.com/fulldog/ktt/daigou-backend/internal/business"
	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/config"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/home"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

type Store struct {
	DB    *gorm.DB
	sql   *sql.DB
	cache *redis.Client
}

func Open(ctx context.Context, cfg config.Config) (*Store, error) {
	var dialect gorm.Dialector
	if cfg.LocalDB != "" {
		dialect = sqlite.Open(cfg.LocalDB)
	} else {
		dsn, err := driver.ParseDSN(cfg.MySQLDSN)
		if err != nil || dsn.DBName == "" {
			return nil, errors.New("KTT_MYSQL_DSN requires a valid database name")
		}
		dsn.ParseTime = true
		dsn.Loc = time.UTC
		dsn.Timeout = 5 * time.Second
		dialect = mysql.New(mysql.Config{DSNConfig: dsn, SkipInitializeWithVersion: true})
	}
	db, err := gorm.Open(dialect, &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
		NowFunc:              func() time.Time { return time.Now().UTC() },
	})
	if err != nil {
		return nil, errors.New("cannot initialize database driver")
	}
	pool, err := db.DB()
	if err != nil {
		return nil, errors.New("cannot initialize database pool")
	}
	s := &Store{DB: db, sql: pool}
	pool.SetMaxOpenConns(16)
	pool.SetMaxIdleConns(4)
	pool.SetConnMaxLifetime(5 * time.Minute)
	if cfg.LocalDB != "" {
		pool.SetMaxOpenConns(1)
		pool.SetConnMaxLifetime(0)
		if err := db.Exec("PRAGMA busy_timeout = 5000").Error; err != nil {
			s.Close()
			return nil, errors.New("cannot open KTT_LOCAL_DB")
		}
	} else {
		s.cache = redis.NewClient(&redis.Options{
			Addr: cfg.RedisAddr, Password: cfg.RedisPassword, DB: cfg.RedisDB,
			ContextTimeoutEnabled: true,
		})
	}
	if err := s.Ping(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.sql.PingContext(ctx); err != nil {
		return errors.New("database unavailable: check database configuration")
	}
	if s.cache != nil && s.cache.Ping(ctx).Err() != nil {
		return errors.New("Redis unavailable: check KTT_REDIS_ADDR and credentials")
	}
	return nil
}

func (s *Store) Close() {
	if s.cache != nil {
		_ = s.cache.Close()
	}
	_ = s.sql.Close()
}

func models() []any {
	all := append(foundation.Models(), admin.Models()...)
	all = append(all, &member.User{})
	all = append(all, catalog.Models()...)
	all = append(all, variant.Models()...)
	all = append(all, media.Models()...)
	all = append(all, home.Models()...)
	all = append(all, &pickup.Point{})
	all = append(all, admin.LabelModels()...)
	return append(all, business.Models()...)
}

// Migrate is invoked explicitly by cmd/setup, never from API or worker startup.
func (s *Store) Migrate(ctx context.Context) error {
	if err := s.DB.WithContext(ctx).AutoMigrate(models()...); err != nil {
		return errors.New("AutoMigrate failed: check schema and migration privileges")
	}
	if err := admin.SeedPermissions(ctx, s.DB); err != nil {
		return errors.New("cannot initialize admin permission catalog")
	}
	if err := admin.EnsurePermissions(ctx, s.DB, routePermissions()); err != nil {
		return errors.New("cannot initialize admin permission catalog")
	}
	return nil
}

func routePermissions() []admin.Permission {
	var extra []admin.Permission
	for _, route := range business.Routes(nil, disabledPay{}) {
		if route.Code != "" && route.Code[0] == 'A' {
			extra = append(extra, admin.Permission{Code: route.Code, Name: route.Name})
		}
	}
	return extra
}

// disabledPay satisfies route registration without a configured channel.
type disabledPay struct{}

func (disabledPay) Prepay(context.Context, wxpay.PrepayRequest) (wxpay.JSAPIParams, error) {
	return wxpay.JSAPIParams{}, wxpay.ErrDisabled
}
func (disabledPay) QueryOrder(context.Context, wxpay.Order) (wxpay.Payment, error) {
	return wxpay.Payment{}, wxpay.ErrDisabled
}
func (disabledPay) CloseOrder(context.Context, string) error { return wxpay.ErrDisabled }
func (disabledPay) PaymentNotify(context.Context, *http.Request, wxpay.OrderLookup) (wxpay.Payment, error) {
	return wxpay.Payment{}, wxpay.ErrDisabled
}
func (disabledPay) Refund(context.Context, wxpay.RefundRequest) (wxpay.Refund, error) {
	return wxpay.Refund{}, wxpay.ErrDisabled
}
func (disabledPay) QueryRefund(context.Context, wxpay.RefundRequest) (wxpay.Refund, error) {
	return wxpay.Refund{}, wxpay.ErrDisabled
}
func (disabledPay) RefundNotify(context.Context, *http.Request, wxpay.RefundLookup) (wxpay.Refund, error) {
	return wxpay.Refund{}, wxpay.ErrDisabled
}
func (disabledPay) DownloadTradeBill(context.Context, string) (wxpay.TradeBill, error) {
	return wxpay.TradeBill{}, wxpay.ErrDisabled
}

func (s *Store) CheckSchema(ctx context.Context) error {
	m := s.DB.WithContext(ctx).Migrator()
	for _, model := range models() {
		if !m.HasTable(model) {
			return errors.New("missing database tables: run cmd/setup first")
		}
	}
	return nil
}
