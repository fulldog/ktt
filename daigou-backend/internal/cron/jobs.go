// Package cron schedules background work in the HTTP service process.
package cron

import (
	"context"
	"errors"

	scheduler "github.com/robfig/cron/v3"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/fulfillment"
	"github.com/fulldog/ktt/daigou-backend/internal/marketing"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
	"github.com/fulldog/ktt/daigou-backend/internal/refund"
	"github.com/fulldog/ktt/daigou-backend/internal/trade"
	"github.com/fulldog/ktt/daigou-backend/pkg/wechat"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

// Deps shares the API process database. Pay and Notify may be disabled.
type Deps struct {
	DB     *gorm.DB
	Log    *zap.Logger
	Pay    *wxpay.Client
	Notify notify.Sender
}

// Start shares the service's database. The caller must stop the scheduler
// and wait for its active jobs before closing the connection pool.
func Start(ctx context.Context, deps Deps) (*scheduler.Cron, error) {
	db, log := deps.DB, deps.Log
	s := scheduler.New(scheduler.WithChain(scheduler.SkipIfStillRunning(scheduler.DiscardLogger)))
	_, err := s.AddFunc("@every 5s", func() {
		// A failed background job must not take the HTTP service down.
		defer func() {
			if recover() != nil {
				log.Error("outbox job panicked")
			}
		}()
		if err := RunOnce(ctx, db, log); err != nil && ctx.Err() == nil {
			log.Error("outbox processing failed", zap.Bool("manual_review", errors.Is(err, foundation.ErrRetryLimit)))
		}
	})
	if err != nil {
		return nil, err
	}
	_, err = s.AddFunc("@every 1m", func() {
		defer func() {
			if recover() != nil {
				log.Error("business job panicked")
			}
		}()
		run := func(name string, err error) {
			if err != nil && ctx.Err() == nil && !errors.Is(err, wechat.ErrPushDisabled) {
				log.Error("business job failed", zap.String("job", name))
			}
		}
		run("trade", trade.Tick(ctx, db, deps.Pay))
		run("refund", refund.Tick(ctx, db, deps.Pay))
		run("fulfillment", fulfillment.Tick(ctx, db))
		run("marketing", marketing.Tick(ctx, db))
		run("notify", notify.Tick(ctx, db, deps.Notify))
	})
	if err != nil {
		return nil, err
	}
	s.Start()
	log.Info("workers started")
	return s, nil
}

func RunOnce(ctx context.Context, db *gorm.DB, log *zap.Logger) error {
	handle := foundation.DemoConsumer(db, func(tx *gorm.DB, key string, _ []byte) error {
		return tx.Create(&foundation.AuditLog{
			ActorType: "worker", ObjectType: "demo", Action: "demo.consumed", AfterSummary: key,
		}).Error
	})
	claimed, err := foundation.RunOnce(ctx, db, handle)
	if claimed && err == nil {
		log.Info("demo task processed")
	}
	return err
}
