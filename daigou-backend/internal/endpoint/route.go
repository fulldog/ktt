// Package endpoint defines the registration contract for business modules.
// Authentication is applied centrally; handlers get a request-scoped DB.
package endpoint

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
)

type Handler func(*gin.Context, *gorm.DB) (any, error)

// Route.Path is relative to /api/v1 or /admin/v1. Public is only valid for
// explicitly anonymous GET endpoints. All A operations require an RBAC grant.
type Route struct {
	Code string
	Method string
	Path string
	Name string
	Handler Handler
	Public bool
}

var (
	ErrForbidden = errors.New("operation not permitted")
	ErrUnavailable = errors.New("external service unavailable")
)

func Serve(c *gin.Context, db *gorm.DB, op Handler) {
	data, err := op(c, db.WithContext(c.Request.Context()))
	if c.Writer.Written() {
		return
	}
	c.Header("Cache-Control", "no-store")
	switch {
	case err == nil:
		response.JSON(c,http.StatusOK,0,"ok",data)
	case errors.Is(err,catalog.ErrInvalid),errors.Is(err,gorm.ErrInvalidData):
		response.JSON(c,http.StatusBadRequest,40001,"参数错误",nil)
	case errors.Is(err,ErrForbidden):
		response.JSON(c,http.StatusForbidden,40301,"无操作权限",nil)
	case errors.Is(err,gorm.ErrRecordNotFound):
		response.JSON(c,http.StatusNotFound,40401,"资源不存在",nil)
	case errors.Is(err,catalog.ErrConflict),errors.Is(err,foundation.ErrConflict),errors.Is(err,gorm.ErrDuplicatedKey):
		response.JSON(c,http.StatusConflict,40901,"状态冲突，请重新确认",nil)
	case errors.Is(err,ErrUnavailable):
		response.JSON(c,http.StatusServiceUnavailable,50301,"依赖未就绪，请稍后重试",nil)
	default:
		response.JSON(c,http.StatusInternalServerError,50001,"内部异常",nil)
	}
}
