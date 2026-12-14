package main

import (
	"context"
	"errors"
	"flag"
	"os"

	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/admin"
	"github.com/fulldog/ktt/daigou-backend/internal/app"
	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

func main() {
	bootstrap := flag.Bool("bootstrap", false, "initialize the first administrator if the account table is empty")
	demo := flag.Bool("demo", false, "queue one local SQLite demo event for the worker")
	testAccounts := flag.Bool("test-accounts", false, "create three local SQLite role fixtures using KTT_TEST_ACCOUNT_PASSWORD")
	testCatalog := flag.Bool("test-catalog", false, "create a local SQLite zone, category and tag for product testing")
	flag.Parse()
	app.Main("setup", func(ctx context.Context, p *app.Process) error {
		if (*demo || *testAccounts || *testCatalog) && p.Config.LocalDB == "" {
			return errors.New("-demo, -test-accounts and -test-catalog are restricted to KTT_LOCAL_DB")
		}
		if err := p.Store.Migrate(ctx); err != nil {
			return err
		}
		p.Log.Info("schema migrated")
		if *bootstrap {
			err := admin.Bootstrap(ctx, p.Store.DB, os.Getenv("KTT_ADMIN_USER"), os.Getenv("KTT_ADMIN_PASSWORD"))
			if err != nil {
				return errors.New("admin initialization failed: check KTT_ADMIN_USER, KTT_ADMIN_PASSWORD and database")
			}
			p.Log.Info("initial administrator present")
		}
		if *testAccounts {
			if err := admin.SeedTestAccounts(ctx, p.Store.DB, os.Getenv("KTT_TEST_ACCOUNT_PASSWORD")); err != nil {
				return errors.New("test account setup failed: check bootstrap, KTT_TEST_ACCOUNT_PASSWORD and role names")
			}
			p.Log.Info("local role fixtures present")
		}
		if *testCatalog {
			fixture, err := catalog.SeedFixture(ctx, p.Store.DB)
			if err != nil {
				return err
			}
			p.Log.Info("local product references", zap.Any("catalog", fixture))
		}
		if *demo {
			return p.Store.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				return foundation.EnqueueDemo(tx, "w01:demo", nil)
			})
		}
		return nil
	})
}
