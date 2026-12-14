// Package product assembles a consistent detail view for both storefronts.
package product

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

type Detail struct {
	catalog.Product
	TagIDs     []uint64            `json:"tag_ids"`
	SpecGroups []variant.GroupView `json:"spec_groups"`
	SKUs       []variant.SKUView   `json:"skus"`
	Media      []media.Item        `json:"media"`
}

type Reader struct {
	Files *media.Service
}

func (r Reader) load(db *gorm.DB, id uint64, public bool) (Detail, error) {
	var d Detail
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		if public {
			d.Product, err = catalog.Visible(tx, id)
		} else {
			err = tx.Take(&d.Product, id).Error
		}
		if err != nil {
			return err
		}
		if d.TagIDs, err = catalog.TagIDs(tx, id); err != nil {
			return err
		}
		if d.SpecGroups, err = variant.Groups(tx, id); err != nil {
			return err
		}
		if d.SKUs, err = variant.SKUs(tx, id); err != nil {
			return err
		}
		d.Media, err = r.Files.List(tx, id)
		return err
	})
	return d, err
}

// @Summary A15 商品详情（含下架商品）
// @Tags 后台商品
// @Security AdminBearer
// @Produce json
// @Param id path int true "商品 ID"
// @Success 200 {object} catalog.Response{data=Detail}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/products/{id} [get]
func (r Reader) Admin(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	return r.load(db, id, false)
}

// @Summary C15 上架商品图文、媒体、规格和价格
// @Tags 小程序商品
// @Produce json
// @Param id path int true "商品 ID"
// @Success 200 {object} catalog.Response{data=Detail}
// @Failure 400,404,500 {object} catalog.Response
// @Router /api/v1/products/{id} [get]
func (r Reader) Public(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := catalog.PathID(c)
		if err != nil {
			response.JSON(c, http.StatusBadRequest, 40001, "参数错误", nil)
			return
		}
		d, err := r.load(db.WithContext(c.Request.Context()), id, true)
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			response.JSON(c, http.StatusNotFound, 40401, "商品不存在或未上架", nil)
		case err != nil:
			response.JSON(c, http.StatusInternalServerError, 50001, "内部异常", nil)
		default:
			response.JSON(c, http.StatusOK, 0, "ok", d)
		}
	}
}
