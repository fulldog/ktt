// Package app wires process dependencies and handles shutdown signals.
package app

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"go.uber.org/zap"

	"github.com/fulldog/ktt/daigou-backend/internal/config"
	"github.com/fulldog/ktt/daigou-backend/internal/store"
)

type Process struct {
	Config config.Config
	Store  *store.Store
	Log    *zap.Logger
}

func Main(name string, run func(context.Context, *Process) error) {
	if err := start(name, run); err != nil {
		fmt.Fprintln(os.Stderr, name+":", err)
		os.Exit(1)
	}
}

func start(name string, run func(context.Context, *Process) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log, err := zap.NewProduction()
	if err != nil {
		return err
	}
	defer log.Sync()
	cfg, err := config.Load(name == "api")
	if err != nil {
		return err
	}
	if cfg.LocalDB != "" {
		log.Warn("development mode: SQLite only, Redis disabled")
	}
	s, err := store.Open(ctx, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	if name != "setup" {
		if err := s.CheckSchema(ctx); err != nil {
			return err
		}
	}
	return run(ctx, &Process{Config: cfg, Store: s, Log: log.Named(name)})
}
