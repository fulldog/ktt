package admin

import (
	"bytes"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/directory"
	"github.com/fulldog/ktt/daigou-backend/internal/home"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/product"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

type LoginRequest struct {
	Username string `json:"username" binding:"required,max=64"`
	Password string `json:"password" binding:"required" format:"password"`
}

type RefreshRequest struct {
	RefreshToken string `json:"refresh_token" binding:"required"`
}

type TokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

type Identity struct {
	ID            uint64   `json:"id"`
	Username      string   `json:"username"`
	RoleID        uint64   `json:"role_id"`
	RoleCode      string   `json:"role_code"`
	RoleName      string   `json:"role_name"`
	PickupPointID uint64   `json:"pickup_point_id"`
	Permissions   []string `json:"permissions"`
}

// AuthResponse documents the common response wrapper for Swagger.
type AuthResponse struct {
	Code    int    `json:"code"`
	Msg     string `json:"msg"`
	Data    any    `json:"data"`
	TraceID string `json:"trace_id"`
}

// Register mounts the back-office routes on /admin/v1.
func Register(g *gin.RouterGroup, db *gorm.DB, key []byte, files *media.Service) {
	if len(key) == 0 {
		panic("admin: missing JWT signing key")
	}
	h := &handler{db: db, key: bytes.Clone(key)}
	g.POST("/auth/login", h.login)
	g.POST("/auth/logout", h.logout)
	g.GET("/auth/me", h.me)
	g.POST("/auth/refresh", h.refresh)
	g.GET("/permissions", h.require("A05", listPermissions))
	g.GET("/roles", h.require("A06", listRoles))
	g.POST("/roles", h.require("A07", createRole))
	g.PUT("/roles/:id", h.require("A08", editRole))
	g.DELETE("/roles/:id", h.require("A09", deleteRole))
	g.GET("/admins", h.require("A10", listAccounts))
	g.POST("/admins", h.require("A11", createAccount))
	g.PUT("/admins/:id", h.require("A12", editAccount))
	g.GET("/products", h.require("A13", listProducts))
	g.POST("/products", h.require("A14", createProduct))
	g.GET("/products/:id", h.require("A15", product.Reader{Files: files}.Admin))
	g.PUT("/products/:id", h.require("A16", editProduct))
	g.PATCH("/products/:id/status", h.require("A17", setProductStatus))
	g.DELETE("/products/:id", h.require("A18", deleteProduct))
	g.GET("/products/:id/spec-groups", h.require("A19", variant.ListGroups))
	g.POST("/products/:id/spec-groups", h.require("A20", variant.CreateGroup))
	g.PUT("/spec-groups/:id", h.require("A21", variant.UpdateGroup))
	g.DELETE("/spec-groups/:id", h.require("A22", variant.DeleteGroup))
	g.POST("/spec-groups/:id/values", h.require("A23", variant.CreateValue))
	g.PUT("/spec-values/:id", h.require("A24", variant.UpdateValue))
	g.DELETE("/spec-values/:id", h.require("A25", variant.DeleteValue))
	g.GET("/products/:id/skus", h.require("A26", variant.ListSKUs))
	g.PUT("/skus/:id", h.require("A27", variant.UpdateSKU))
	g.POST("/uploads", h.require("A28", files.Upload))
	g.DELETE("/uploads/:id", h.require("A29", files.Delete))
	g.PUT("/products/:id/media", h.require("A30", files.Replace))
	d := directory.Service{Files: files}
	g.GET("/categories", h.require("A39", d.ListCategories))
	g.POST("/categories", h.require("A40", d.CreateCategory))
	g.PUT("/categories/:id", h.require("A41", d.UpdateCategory))
	g.DELETE("/categories/:id", h.require("A42", d.DeleteCategory))
	g.GET("/tags", h.require("A43", d.ListTags))
	g.POST("/tags", h.require("A44", d.CreateTag))
	g.PUT("/tags/:id", h.require("A45", d.UpdateTag))
	g.DELETE("/tags/:id", h.require("A46", d.DeleteTag))
	g.GET("/zones", h.require("A47", d.ListZones))
	g.POST("/zones", h.require("A48", d.CreateZone))
	g.PUT("/zones/:id", h.require("A49", d.UpdateZone))
	g.DELETE("/zones/:id", h.require("A50", d.DeleteZone))
	g.GET("/users", h.require("A67", listUsers))
	g.GET("/users/:id", h.require("A68", getUser))
	g.PUT("/users/:id", h.require("A69", setLeader))
	page := home.Service{Files: files}
	g.GET("/banners", h.require("A76", page.ListBanners))
	g.POST("/banners", h.require("A77", page.CreateBanner))
	g.PUT("/banners/:id", h.require("A78", page.UpdateBanner))
	g.DELETE("/banners/:id", h.require("A79", page.DeleteBanner))
	g.GET("/notices", h.require("A80", page.ListNotices))
	g.POST("/notices", h.require("A81", page.CreateNotice))
	g.PUT("/notices/:id", h.require("A82", page.UpdateNotice))
	g.DELETE("/notices/:id", h.require("A83", page.DeleteNotice))
	g.GET("/pickup-points", h.require("A84", pickup.List))
	g.POST("/pickup-points", h.require("A85", pickup.Create))
	g.PUT("/pickup-points/:id", h.require("A86", pickup.Update))
	g.DELETE("/pickup-points/:id", h.require("A87", pickup.Delete))
}

func fail(c *gin.Context, err error) {
	switch {
	case errors.Is(err, errInvalid):
		response.JSON(c, http.StatusUnauthorized, 40101, "账号密码错误或登录已失效", nil)
	case errors.Is(err, errDisabled):
		response.JSON(c, http.StatusForbidden, 40301, "账号已禁用", nil)
	case errors.Is(err, errInput), errors.Is(err, catalog.ErrInvalid):
		response.JSON(c, http.StatusBadRequest, 40001, "参数错误", nil)
	case errors.Is(err, errForbidden):
		response.JSON(c, http.StatusForbidden, 40301, "无操作权限", nil)
	case errors.Is(err, gorm.ErrRecordNotFound):
		response.JSON(c, http.StatusNotFound, 40401, "资源不存在", nil)
	case errors.Is(err, errConflict), errors.Is(err, catalog.ErrConflict), duplicate(err):
		response.JSON(c, http.StatusConflict, 40901, "记录重复或状态冲突", nil)
	default:
		response.JSON(c, http.StatusInternalServerError, 50001, "内部异常", nil)
	}
}

func (h *handler) bearer(c *gin.Context) (account, error) {
	parts := strings.Fields(c.GetHeader("Authorization"))
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return account{}, errInvalid
	}
	return h.session(c.Request.Context(), parts[1], accessToken)
}

func (h *handler) issue(c *gin.Context, a account, action string) {
	pair, err := h.rotate(c.Request.Context(), a, action, c.Writer.Header().Get(response.TraceHeader))
	if err != nil {
		fail(c, err)
		return
	}
	c.Set("admin_id", a.ID)
	c.Header("Cache-Control", "no-store")
	response.JSON(c, http.StatusOK, 0, "ok", pair)
}

// login godoc
// @Summary A01 后台登录
// @Tags 后台会话
// @Accept json
// @Produce json
// @Param body body LoginRequest true "后台账号密码"
// @Success 200 {object} AuthResponse{data=TokenPair}
// @Failure 400,401,403,500 {object} AuthResponse
// @Router /admin/v1/auth/login [post]
func (h *handler) login(c *gin.Context) {
	var req LoginRequest
	if c.ShouldBindJSON(&req) != nil || strings.TrimSpace(req.Username) == "" || len(req.Password) > 72 {
		response.JSON(c, http.StatusBadRequest, 40001, "参数错误", nil)
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	a, err := h.authenticate(c.Request.Context(), req)
	if err != nil {
		fail(c, err)
		return
	}
	h.issue(c, a, "admin.login")
}

// logout godoc
// @Summary A02 注销当前会话
// @Tags 后台会话
// @Produce json
// @Security AdminBearer
// @Success 200 {object} AuthResponse "注销成功，data 为 null"
// @Failure 401,403,500 {object} AuthResponse
// @Router /admin/v1/auth/logout [post]
func (h *handler) logout(c *gin.Context) {
	a, err := h.bearer(c)
	if err != nil {
		fail(c, err)
		return
	}
	if err := h.advance(c.Request.Context(), a, "admin.logout", c.Writer.Header().Get(response.TraceHeader)); err != nil {
		fail(c, err)
		return
	}
	c.Set("admin_id", a.ID)
	response.JSON(c, http.StatusOK, 0, "ok", nil)
}

// me godoc
// @Summary A03 当前账号、角色与点位范围
// @Tags 后台会话
// @Produce json
// @Security AdminBearer
// @Success 200 {object} AuthResponse{data=Identity}
// @Failure 401,403,500 {object} AuthResponse
// @Router /admin/v1/auth/me [get]
func (h *handler) me(c *gin.Context) {
	a, err := h.bearer(c)
	if err != nil {
		fail(c, err)
		return
	}
	var r role
	db := h.db.WithContext(c.Request.Context())
	if err := db.Take(&r, a.RoleID).Error; err != nil {
		fail(c, err)
		return
	}
	codes, err := permissionCodes(db, a.RoleID)
	if err != nil {
		fail(c, err)
		return
	}
	point, err := pickup.ActiveID(db, a.assignedPoint())
	if err != nil {
		fail(c, err)
		return
	}
	c.Set("admin_id", a.ID)
	response.JSON(c, http.StatusOK, 0, "ok", Identity{
		ID: a.ID, Username: a.Username, PickupPointID: point,
		RoleID: r.ID, RoleCode: r.Code, RoleName: r.Name, Permissions: codes,
	})
}

// refresh godoc
// @Summary A04 轮换访问令牌和刷新令牌
// @Tags 后台会话
// @Accept json
// @Produce json
// @Param body body RefreshRequest true "当前刷新令牌"
// @Success 200 {object} AuthResponse{data=TokenPair}
// @Failure 400,401,403,500 {object} AuthResponse
// @Router /admin/v1/auth/refresh [post]
func (h *handler) refresh(c *gin.Context) {
	var req RefreshRequest
	if c.ShouldBindJSON(&req) != nil {
		response.JSON(c, http.StatusBadRequest, 40001, "参数错误", nil)
		return
	}
	a, err := h.session(c.Request.Context(), req.RefreshToken, refreshToken)
	if err != nil {
		fail(c, err)
		return
	}
	h.issue(c, a, "admin.refresh")
}
