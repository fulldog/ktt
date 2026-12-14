package member

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
	"github.com/fulldog/ktt/daigou-backend/pkg/wechat"
)

// WeChat exchanges one-time codes for an OpenID or authorized phone number.
type WeChat interface {
	Login(context.Context, string) (string, error)
	Phone(context.Context, string) (string, error)
}

type handler struct {
	db  *gorm.DB
	key []byte
	wx  WeChat
}

type CodeRequest struct {
	Code string `json:"code" binding:"required" maxLength:"512"`
}

type RefreshRequest struct {
	RefreshToken string `json:"refresh_token" binding:"required"`
}

type ProfileRequest struct {
	Nickname  *string `json:"nickname" maxLength:"64"`
	AvatarURL *string `json:"avatar_url" maxLength:"1024"`
}

// Response documents the standard response envelope for Swagger.
type Response struct {
	Code    int    `json:"code"`
	Msg     string `json:"msg"`
	Data    any    `json:"data"`
	TraceID string `json:"trace_id"`
}

// Register mounts C01–C05 on /api/v1. A nil wx disables only code exchanges.
func Register(g *gin.RouterGroup, db *gorm.DB, key []byte, wx WeChat) {
	if len(key) == 0 {
		panic("member: missing JWT signing key")
	}
	h := &handler{db: db, key: bytes.Clone(key), wx: wx}
	g.POST("/auth/wechat-login", h.login)
	g.POST("/auth/refresh", h.refresh)
	g.GET("/user/profile", h.authenticated(h.profile))
	g.PUT("/user/profile", h.authenticated(h.edit))
	g.POST("/user/phone", h.authenticated(h.phone))
}

func Mount(g *gin.RouterGroup, db *gorm.DB, key []byte, route endpoint.Route) {
	serve := func(c *gin.Context) { endpoint.Serve(c, db, route.Handler) }
	if !route.Public {
		h := &handler{db: db, key: key}
		serve = h.authenticated(func(c *gin.Context, _ User) {
			endpoint.Serve(c, db, route.Handler)
		})
	}
	g.Handle(route.Method, route.Path, serve)
}

func badRequest(c *gin.Context) {
	response.JSON(c, http.StatusBadRequest, 40001, "参数错误", nil)
}

func channelError(c *gin.Context, err error) {
	if errors.Is(err, wechat.ErrInvalidCode) {
		response.JSON(c, http.StatusBadRequest, 40001, "微信授权码无效或已过期", nil)
		return
	}
	response.JSON(c, http.StatusServiceUnavailable, 50301, "微信服务暂不可用", nil)
}

func respond(c *gin.Context, data any, err error) {
	switch {
	case err == nil:
		c.Header("Cache-Control", "no-store")
		response.JSON(c, http.StatusOK, 0, "ok", data)
	case errors.Is(err, errInvalid):
		response.JSON(c, http.StatusUnauthorized, 40101, "请重新登录", nil)
	default:
		response.JSON(c, http.StatusInternalServerError, 50001, "内部异常", nil)
	}
}

func (h *handler) authenticated(next func(*gin.Context, User)) gin.HandlerFunc {
	return func(c *gin.Context) {
		parts := strings.Fields(c.GetHeader("Authorization"))
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			respond(c, nil, errInvalid)
			return
		}
		session, err := h.parse(parts[1], accessToken)
		if err != nil {
			respond(c, nil, err)
			return
		}
		u, err := currentUser(h.db.WithContext(c.Request.Context()), session.UserID, session.Version)
		if err != nil {
			respond(c, nil, err)
			return
		}
		c.Set("user_id", u.ID)
		next(c, u)
	}
}

func (h *handler) wechatCode(c *gin.Context) string {
	if h.wx == nil {
		channelError(c, nil)
		return ""
	}
	var req CodeRequest
	if !request.Decode(c, &req) || strings.TrimSpace(req.Code) == "" || len(req.Code) > 512 {
		badRequest(c)
		return ""
	}
	return req.Code
}

// login godoc
// @Summary C01 微信登录
// @Tags 小程序会话
// @Accept json
// @Produce json
// @Param body body CodeRequest true "wx.login 授权码"
// @Success 200 {object} Response{data=TokenPair}
// @Failure 400,500,503 {object} Response
// @Router /api/v1/auth/wechat-login [post]
func (h *handler) login(c *gin.Context) {
	code := h.wechatCode(c)
	if code == "" {
		return
	}
	ctx := c.Request.Context()
	openID, err := h.wx.Login(ctx, code)
	if err != nil || strings.TrimSpace(openID) == "" || len(openID) > 128 {
		channelError(c, err)
		return
	}
	pair, err := h.loginSession(ctx, openID, c.Writer.Header().Get(response.TraceHeader))
	respond(c, pair, err)
}

// refresh godoc
// @Summary C02 轮换访问令牌与刷新令牌
// @Tags 小程序会话
// @Accept json
// @Produce json
// @Param body body RefreshRequest true "当前刷新令牌"
// @Success 200 {object} Response{data=TokenPair}
// @Failure 400,401,500 {object} Response
// @Router /api/v1/auth/refresh [post]
func (h *handler) refresh(c *gin.Context) {
	var req RefreshRequest
	if !request.Decode(c, &req) || strings.TrimSpace(req.RefreshToken) == "" {
		badRequest(c)
		return
	}
	pair, err := h.refreshSession(c.Request.Context(), req.RefreshToken, c.Writer.Header().Get(response.TraceHeader))
	respond(c, pair, err)
}

// profile godoc
// @Summary C03 当前资料与团长身份
// @Tags 小程序用户
// @Produce json
// @Security UserBearer
// @Success 200 {object} Response{data=Profile}
// @Failure 401,500 {object} Response
// @Router /api/v1/user/profile [get]
func (h *handler) profile(c *gin.Context, u User) {
	respond(c, u.Profile(), nil)
}

// edit godoc
// @Summary C04 更新昵称或头像
// @Tags 小程序用户
// @Accept json
// @Produce json
// @Security UserBearer
// @Param body body ProfileRequest true "昵称和头像地址至少提供一项"
// @Success 200 {object} Response{data=Profile}
// @Failure 400,401,500 {object} Response
// @Router /api/v1/user/profile [put]
func (h *handler) edit(c *gin.Context, u User) {
	var req ProfileRequest
	if !request.Decode(c, &req) || (req.Nickname == nil && req.AvatarURL == nil) {
		badRequest(c)
		return
	}
	fields := make(map[string]any, 2)
	if req.Nickname != nil {
		name := strings.TrimSpace(*req.Nickname)
		if name == "" || utf8.RuneCountInString(name) > 64 {
			badRequest(c)
			return
		}
		fields["nickname"] = name
	}
	if req.AvatarURL != nil {
		avatar := strings.TrimSpace(*req.AvatarURL)
		parsed, err := url.Parse(avatar)
		if err != nil || len(avatar) > 1024 || parsed.Hostname() == "" || parsed.User != nil ||
			(parsed.Scheme != "https" && parsed.Scheme != "http") {
			badRequest(c)
			return
		}
		fields["avatar_url"] = avatar
	}
	profile, err := h.update(c.Request.Context(), u, fields, "user.profile", c.Writer.Header().Get(response.TraceHeader))
	respond(c, profile, err)
}

var phoneNumber = regexp.MustCompile(`^\+?[0-9]{7,15}$`)

// phone godoc
// @Summary C05 绑定微信授权的手机号
// @Tags 小程序用户
// @Accept json
// @Produce json
// @Security UserBearer
// @Param body body CodeRequest true "getPhoneNumber 授权码"
// @Success 200 {object} Response{data=Profile}
// @Failure 400,401,500,503 {object} Response
// @Router /api/v1/user/phone [post]
func (h *handler) phone(c *gin.Context, u User) {
	code := h.wechatCode(c)
	if code == "" {
		return
	}
	ctx := c.Request.Context()
	number, err := h.wx.Phone(ctx, code)
	if err != nil || !phoneNumber.MatchString(number) {
		channelError(c, err)
		return
	}
	profile, err := h.update(ctx, u, map[string]any{"phone": number}, "user.phone", c.Writer.Header().Get(response.TraceHeader))
	respond(c, profile, err)
}
