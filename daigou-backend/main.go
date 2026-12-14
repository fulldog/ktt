package main

import (
	"context"
	"errors"
	"flag"
	"net"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/fulldog/ktt/daigou-backend/internal/app"
	"github.com/fulldog/ktt/daigou-backend/internal/cron"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
	"github.com/fulldog/ktt/daigou-backend/internal/router"
	"github.com/fulldog/ktt/daigou-backend/pkg/wechat"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

// @title 代购小程序与管理后台 API
// @version 1.0
// @description 双端会话、权限、资料与商品目录。金额单位为分；成功业务码为 0，错误响应含 trace_id。
// @BasePath /
// @securityDefinitions.apikey AdminBearer
// @in header
// @name Authorization
// @description 填写 Bearer 和后台访问令牌，以空格分隔。
// @securityDefinitions.apikey UserBearer
// @in header
// @name Authorization
// @description 填写 Bearer 和小程序访问令牌，以空格分隔。
func main() {
	once := flag.Bool("once", false, "process one due demo task without starting HTTP")
	flag.Parse()
	if *once {
		app.Main("cron", func(ctx context.Context, p *app.Process) error {
			return cron.RunOnce(ctx, p.Store.DB, p.Log)
		})
		return
	}
	app.Main("api", run)
}

func run(ctx context.Context, p *app.Process) error {
	gin.SetMode(gin.ReleaseMode)
	listener, err := net.Listen("tcp", p.Config.HTTPAddr)
	if err != nil {
		return errors.New("cannot listen on KTT_HTTP_ADDR")
	}
	defer listener.Close()
	return serve(ctx, p, listener)
}

func serve(ctx context.Context, p *app.Process, listener net.Listener) error {
	var wx member.WeChat
	var sender notify.Sender
	if p.Config.WeChatAppID != "" {
		client := wechat.New(p.Config.WeChatAppID, p.Config.WeChatSecret)
		wx = client
		sender = wechat.NewPushSender(client, p.Config.WeChatPush)
	}
	pay, err := wxpay.NewFromEnv()
	if err != nil {
		return errors.New("cannot initialize WeChat Pay from WXPAY_* configuration")
	}
	server := &http.Server{
		Handler:           router.New(p.Store, p.Config, p.Log, wx, pay),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       time.Minute,
	}
	// Only start consuming after binding the HTTP port successfully.
	var stopJobs func() context.Context
	if p.Config.CronEnabled {
		// Let an already claimed task finish during the shutdown grace period.
		jobCtx, cancelJobs := context.WithCancel(context.WithoutCancel(ctx))
		defer cancelJobs()
		jobs, err := cron.Start(jobCtx, cron.Deps{
			DB: p.Store.DB, Log: p.Log.Named("cron"), Pay: pay, Notify: sender,
		})
		if err != nil {
			return err
		}
		stopJobs = jobs.Stop
	}
	p.Log.Info("listening", zap.String("address", listener.Addr().String()))
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	var serveErr error
	select {
	case serveErr = <-done:
	case <-ctx.Done():
	}

	// Drain HTTP and cron together before app releases the shared store.
	drain, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var stopped context.Context
	if stopJobs != nil {
		stopped = stopJobs()
	}
	err = errors.Join(serveErr, server.Shutdown(drain))
	if stopped != nil {
		select {
		case <-stopped.Done():
		case <-drain.Done():
			err = errors.Join(err, errors.New("worker shutdown timed out"))
		}
	}
	return err
}
