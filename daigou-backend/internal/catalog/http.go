package catalog

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/response"
)

type Page struct {
	List     any   `json:"list"`
	Total    int64 `json:"total"`
	Page     int   `json:"page"`
	PageSize int   `json:"page_size"`
}

// Paginate appends a stable tie-breaker to any existing sort criteria.
func Paginate(c *gin.Context, query *gorm.DB, list any) (Page, error) {
	page, err := strconv.Atoi(c.DefaultQuery("page", "1"))
	if err != nil || page < 1 || page > 1000000 {
		return Page{}, ErrInvalid
	}
	size, err := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if err != nil || size < 1 || size > 100 {
		return Page{}, ErrInvalid
	}
	p := Page{Page: page, PageSize: size, List: list}
	if err := query.Session(&gorm.Session{}).Count(&p.Total).Error; err != nil {
		return Page{}, err
	}
	err = query.Order("id").Limit(size).Offset((page - 1) * size).Find(list).Error
	return p, err
}

// Public wraps a read-only catalog operation, without the admin role guard.
func Public(db *gorm.DB, op func(*gin.Context, *gorm.DB) (any, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		data, err := op(c, db.WithContext(c.Request.Context()))
		switch {
		case err == nil:
			response.JSON(c, http.StatusOK, 0, "ok", data)
		case errors.Is(err, ErrInvalid):
			response.JSON(c, http.StatusBadRequest, 40001, "参数错误", nil)
		case errors.Is(err, gorm.ErrRecordNotFound):
			response.JSON(c, http.StatusNotFound, 40401, "资源不存在或未发布", nil)
		default:
			response.JSON(c, http.StatusInternalServerError, 50001, "内部异常", nil)
		}
	}
}
