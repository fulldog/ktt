package router

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"
	"go.uber.org/zap"

	_ "github.com/fulldog/ktt/daigou-backend/docs"
	"github.com/fulldog/ktt/daigou-backend/internal/admin"
	"github.com/fulldog/ktt/daigou-backend/internal/business"
	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/config"
	"github.com/fulldog/ktt/daigou-backend/internal/directory"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/home"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/product"
	"github.com/fulldog/ktt/daigou-backend/internal/refund"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
	"github.com/fulldog/ktt/daigou-backend/internal/store"
	"github.com/fulldog/ktt/daigou-backend/internal/trade"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

func New(s *store.Store, cfg config.Config, log *zap.Logger, wx member.WeChat, pay *wxpay.Client) *gin.Engine {
	r := gin.New()
	_ = r.SetTrustedProxies(nil)
	r.RedirectTrailingSlash = false
	r.HandleMethodNotAllowed = true
	registry := prometheus.NewRegistry()
	r.Use(observe(log, registry), recoverRequest(log))
	r.NoRoute(func(c *gin.Context) {
		response.JSON(c, http.StatusNotFound, 40401, "资源不存在", nil)
	})
	r.NoMethod(func(c *gin.Context) {
		response.JSON(c, http.StatusMethodNotAllowed, 40501, "请求方法不支持", nil)
	})
	r.GET("/healthz", func(c *gin.Context) {
		response.JSON(c, http.StatusOK, 0, "ok", nil)
	})
	r.GET("/readyz", func(c *gin.Context) {
		if err := s.Ping(c.Request.Context()); err != nil {
			response.JSON(c, http.StatusServiceUnavailable, 50301, "依赖未就绪", nil)
			return
		}
		response.JSON(c, http.StatusOK, 0, "ok", nil)
	})
	r.GET("/metrics", gin.WrapH(promhttp.HandlerFor(registry, promhttp.HandlerOpts{})))
	r.GET("/swagger/*any", ginSwagger.WrapHandler(swaggerFiles.Handler))
	files := media.New(cfg.MediaDir, cfg.MediaBaseURL)
	if pay == nil {
		pay = &wxpay.Client{}
	}
	r.GET("/media/:key", files.Serve)
	r.HEAD("/media/:key", files.Serve)
	r.POST("/pay/wechat/notify", trade.Callback(s.DB, pay))
	r.POST("/pay/wechat/refund-notify", refund.Callback(s.DB, pay))
	g := r.Group("/admin/v1")
	g.Use(func(c *gin.Context) {
		// A28 bounds its multipart stream separately from JSON requests.
		if c.FullPath() != "/admin/v1/uploads" {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10)
		}
		c.Header("Cache-Control", "no-store")
	})
	admin.Register(g, s.DB, cfg.JWTKey, files)
	api := r.Group("/api/v1")
	api.Use(func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 32<<10)
		c.Header("Cache-Control", "no-store")
	})
	member.Register(api, s.DB, cfg.JWTKey, wx)
	for _, route := range business.Routes(files, pay) {
		switch route.Code[0] {
		case 'A':
			admin.Mount(g, s.DB, cfg.JWTKey, route)
		case 'C':
			member.Mount(api, s.DB, cfg.JWTKey, route)
		}
	}
	d := directory.Service{Files: files}
	page := home.Service{Files: files}
	api.GET("/home/banners", catalog.Public(s.DB, page.PublicBanners))
	api.GET("/home/notices", catalog.Public(s.DB, page.PublicNotices))
	api.GET("/home/notices/:id", catalog.Public(s.DB, page.PublicNotice))
	api.GET("/zones", catalog.Public(s.DB, d.PublicZones))
	api.GET("/zones/:id", catalog.Public(s.DB, d.PublicZone))
	api.GET("/categories", catalog.Public(s.DB, d.PublicCategories))
	api.GET("/tags", catalog.Public(s.DB, d.PublicTags))
	api.GET("/products", catalog.Public(s.DB, d.Products))
	api.GET("/products/:id", product.Reader{Files: files}.Public(s.DB))
	api.GET("/pickup-points", catalog.Public(s.DB, group.PublicPoints))
	api.GET("/pickup-points/:id", catalog.Public(s.DB, pickup.Detail))
	return r
}

func observe(log *zap.Logger, registry *prometheus.Registry) gin.HandlerFunc {
	duration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name: "ktt_http_request_duration_seconds",
		Help: "Time spent serving HTTP requests.",
	}, []string{"route", "status"})
	registry.MustRegister(duration)
	return func(c *gin.Context) {
		start := time.Now()
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		trace := hex.EncodeToString(id[:])
		c.Header(response.TraceHeader, trace)
		c.Next()
		// Never log the URL, query, body, auth headers or a panic's value.
		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		status := c.Writer.Status()
		elapsed := time.Since(start)
		duration.WithLabelValues(route, strconv.Itoa(status)).Observe(elapsed.Seconds())
		log.Info("http", zap.String("trace_id", trace), zap.String("route", route),
			zap.Int("status", status), zap.Duration("elapsed", elapsed))
	}
}

func recoverRequest(log *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if recover() != nil {
				log.Error("request panic", zap.String("trace_id", c.Writer.Header().Get(response.TraceHeader)))
				c.Abort()
				if !c.Writer.Written() {
					response.JSON(c, http.StatusInternalServerError, 50001, "内部异常", nil)
				}
			}
		}()
		c.Next()
	}
}
