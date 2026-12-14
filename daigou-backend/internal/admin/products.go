package admin

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/variant"
)

type ProductRequest struct {
	Name       string   `json:"name" binding:"required" maxLength:"128"`
	CategoryID uint64   `json:"category_id" binding:"required"`
	ZoneID     uint64   `json:"zone_id" binding:"required"`
	Content    string   `json:"content" maxLength:"8000"`
	TagIDs     []uint64 `json:"tag_ids" maxItems:"32"`
}

type ProductStatus struct {
	Published *bool `json:"published" binding:"required"`
}

func (r ProductRequest) valid() bool {
	if r.Name == "" || utf8.RuneCountInString(r.Name) > 128 || utf8.RuneCountInString(r.Content) > 8000 ||
		r.ZoneID == 0 || r.ZoneID > math.MaxInt64 || r.CategoryID == 0 || r.CategoryID > math.MaxInt64 || len(r.TagIDs) > 32 {
		return false
	}
	for _, id := range r.TagIDs {
		if id == 0 || id > math.MaxInt64 {
			return false
		}
	}
	return true
}

// @Summary A13 分页查询后台商品
// @Tags 后台商品
// @Security AdminBearer
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Param published query bool false "是否上架"
// @Success 200 {object} AuthResponse{data=Page{list=[]catalog.Product}}
// @Failure 400,401,403,500 {object} AuthResponse
// @Router /admin/v1/products [get]
func listProducts(c *gin.Context, db *gorm.DB) (any, error) {
	query := db.Model(&catalog.Product{})
	if raw, ok := c.GetQuery("published"); ok {
		enabled, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, errInput
		}
		query = query.Where("published = ?", enabled)
	}
	var rows []catalog.Product
	return paginate(c, query, &rows)
}

// @Summary A14 新建下架商品
// @Tags 后台商品
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param body body ProductRequest true "分类、专区、商品名称、正文和标签"
// @Success 200 {object} AuthResponse{data=catalog.Product}
// @Failure 400,401,403,404,409,500 {object} AuthResponse
// @Router /admin/v1/products [post]
func createProduct(c *gin.Context, db *gorm.DB) (any, error) {
	return saveProduct(c, db, 0)
}

// @Summary A16 编辑商品和归属
// @Tags 后台商品
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "商品 ID"
// @Param body body ProductRequest true "全量替换基础资料和标签，不改变上下架状态"
// @Success 200 {object} AuthResponse{data=catalog.Product}
// @Failure 400,401,403,404,409,500 {object} AuthResponse
// @Router /admin/v1/products/{id} [put]
func editProduct(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := pathID(c)
	if err != nil {
		return nil, err
	}
	return saveProduct(c, db, id)
}

func productSummary(p catalog.Product, tags []uint64) string {
	return fmt.Sprintf("name=%q zone=%d category=%d tags=%v", p.Name, p.ZoneID, p.CategoryID, tags)
}

func saveProduct(c *gin.Context, db *gorm.DB, id uint64) (any, error) {
	var req ProductRequest
	if !request.Decode(c, &req) {
		return nil, errInput
	}
	req.Name = strings.TrimSpace(req.Name)
	if !req.valid() {
		return nil, errInput
	}
	slices.Sort(req.TagIDs)
	var p catalog.Product
	err := db.Transaction(func(tx *gorm.DB) error {
		action, before := "product.create", ""
		if id != 0 {
			var err error
			p, err = catalog.LockProduct(tx, id)
			if err != nil {
				return err
			}
			old, err := catalog.TagIDs(tx, p.ID)
			if err != nil {
				return err
			}
			action, before = "product.update", productSummary(p, old)
		}
		p.Name, p.Content = req.Name, req.Content
		p.CategoryID, p.ZoneID = req.CategoryID, req.ZoneID
		if err := catalog.ValidateScope(tx, p, req.TagIDs); err != nil {
			return err
		}
		if id == 0 {
			if err := tx.Create(&p).Error; err != nil {
				return err
			}
		} else {
			if err := tx.Model(&p).Select("Name", "Content", "CategoryID", "ZoneID").Updates(&p).Error; err != nil {
				return err
			}
			if err := tx.Where("product_id = ?", id).Delete(&catalog.ProductTag{}).Error; err != nil {
				return err
			}
		}
		if len(req.TagIDs) > 0 {
			links := make([]catalog.ProductTag, len(req.TagIDs))
			for i, tag := range req.TagIDs {
				links[i] = catalog.ProductTag{ProductID: p.ID, TagID: tag}
			}
			if err := tx.Create(&links).Error; err != nil {
				return err
			}
		}
		return audit(c, tx, "product", p.ID, action, before, productSummary(p, req.TagIDs))
	})
	return p, err
}

// @Summary A17 上架或下架商品
// @Tags 后台商品
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "商品 ID"
// @Param body body ProductStatus true "上架要求启用专区且所有当前 SKU 已定价"
// @Success 200 {object} AuthResponse{data=catalog.Product}
// @Failure 400,401,403,404,409,500 {object} AuthResponse
// @Router /admin/v1/products/{id}/status [patch]
func setProductStatus(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := pathID(c)
	var req ProductStatus
	if err != nil || !request.Decode(c, &req) || req.Published == nil {
		return nil, errInput
	}
	var p catalog.Product
	err = db.Transaction(func(tx *gorm.DB) error {
		var err error
		p, err = catalog.LockProduct(tx, id)
		if err != nil || p.Published == *req.Published {
			return err
		}
		before := strconv.FormatBool(p.Published)
		p.Published = *req.Published
		if p.Published {
			if err := catalog.ValidateScope(tx, p, nil); err != nil {
				return err
			}
			rows, err := variant.SKUs(tx, id)
			if err != nil {
				return err
			}
			if len(rows) == 0 || slices.ContainsFunc(rows, func(s variant.SKUView) bool { return s.PriceCents <= 0 }) {
				return errConflict
			}
		}
		if err := tx.Model(&p).Update("published", p.Published).Error; err != nil {
			return err
		}
		return audit(c, tx, "product", id, "product.status", before, strconv.FormatBool(p.Published))
	})
	return p, err
}

// @Summary A18 软删除商品，保留历史引用
// @Tags 后台商品
// @Security AdminBearer
// @Produce json
// @Param id path int true "商品 ID"
// @Success 200 {object} AuthResponse
// @Failure 400,401,403,404,500 {object} AuthResponse
// @Router /admin/v1/products/{id} [delete]
func deleteProduct(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := pathID(c)
	if err != nil {
		return nil, err
	}
	return nil, db.Transaction(func(tx *gorm.DB) error {
		p, err := catalog.LockProduct(tx, id)
		if err != nil {
			return err
		}
		if p.Published {
			if err := tx.Model(&p).Update("published", false).Error; err != nil {
				return err
			}
		}
		if err := tx.Delete(&p).Error; err != nil {
			return err
		}
		return audit(c, tx, "product", id, "product.delete", p.Name, "")
	})
}
