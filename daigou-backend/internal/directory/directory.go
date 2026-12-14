// Package directory manages catalog entries and public product discovery.
package directory

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type Service struct {
	Files *media.Service
}

type CategoryRequest struct {
	Name string `json:"name" binding:"required" maxLength:"64"`
	Sort int    `json:"sort"`
}

type TagRequest struct {
	Name string `json:"name" binding:"required" maxLength:"64"`
}

func validName(name string) bool {
	return name != "" && utf8.RuneCountInString(name) <= 64
}

func lock(tx *gorm.DB, row any, id uint64) error {
	return tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(row, id).Error
}

// @Summary A39 分类列表
// @Tags 后台商品目录
// @Security AdminBearer
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]catalog.Category}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/categories [get]
func (Service) ListCategories(c *gin.Context, db *gorm.DB) (any, error) {
	var rows []catalog.Category
	return catalog.Paginate(c, db.Model(&catalog.Category{}).Order("sort"), &rows)
}

// @Summary C11 分类列表
// @Tags 小程序商品
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]catalog.Category}}
// @Failure 400,500 {object} catalog.Response
// @Router /api/v1/categories [get]
func (s Service) PublicCategories(c *gin.Context, db *gorm.DB) (any, error) {
	return s.ListCategories(c, db)
}

// @Summary A40 新增分类
// @Tags 后台商品目录
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param body body CategoryRequest true "分类名称和排序"
// @Success 200 {object} catalog.Response{data=catalog.Category}
// @Failure 400,401,403,409,500 {object} catalog.Response
// @Router /admin/v1/categories [post]
func (Service) CreateCategory(c *gin.Context, db *gorm.DB) (any, error) {
	return saveCategory(c, db, 0)
}

// @Summary A41 编辑分类
// @Tags 后台商品目录
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "分类 ID"
// @Param body body CategoryRequest true "分类名称和排序"
// @Success 200 {object} catalog.Response{data=catalog.Category}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/categories/{id} [put]
func (Service) UpdateCategory(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	return saveCategory(c, db, id)
}

func categorySummary(row catalog.Category) string {
	return fmt.Sprintf("name=%q sort=%d", row.Name, row.Sort)
}

func saveCategory(c *gin.Context, db *gorm.DB, id uint64) (any, error) {
	var req CategoryRequest
	if !request.Decode(c, &req) {
		return nil, catalog.ErrInvalid
	}
	req.Name = strings.TrimSpace(req.Name)
	if !validName(req.Name) {
		return nil, catalog.ErrInvalid
	}
	row := catalog.Category{Name: req.Name, Sort: req.Sort}
	err := db.Transaction(func(tx *gorm.DB) error {
		action, before := "category.create", ""
		if id == 0 {
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		} else {
			if err := lock(tx, &row, id); err != nil {
				return err
			}
			action, before = "category.update", categorySummary(row)
			row.Name, row.Sort = req.Name, req.Sort
			if err := tx.Select("Name", "Sort").Updates(&row).Error; err != nil {
				return err
			}
		}
		return catalog.Audit(c, tx, "category", row.ID, action, before, categorySummary(row))
	})
	return row, err
}

// @Summary A42 删除未被商品引用的分类
// @Tags 后台商品目录
// @Security AdminBearer
// @Produce json
// @Param id path int true "分类 ID"
// @Success 200 {object} catalog.Response
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/categories/{id} [delete]
func (Service) DeleteCategory(c *gin.Context, db *gorm.DB) (any, error) {
	return deleteEntry(c, db, &catalog.Category{})
}

// @Summary A43 标签列表
// @Tags 后台商品目录
// @Security AdminBearer
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]catalog.Tag}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/tags [get]
func (Service) ListTags(c *gin.Context, db *gorm.DB) (any, error) {
	var rows []catalog.Tag
	return catalog.Paginate(c, db.Model(&catalog.Tag{}), &rows)
}

// @Summary C12 标签列表
// @Tags 小程序商品
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]catalog.Tag}}
// @Failure 400,500 {object} catalog.Response
// @Router /api/v1/tags [get]
func (s Service) PublicTags(c *gin.Context, db *gorm.DB) (any, error) {
	return s.ListTags(c, db)
}

// @Summary A44 新增标签
// @Tags 后台商品目录
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param body body TagRequest true "唯一标签名称"
// @Success 200 {object} catalog.Response{data=catalog.Tag}
// @Failure 400,401,403,409,500 {object} catalog.Response
// @Router /admin/v1/tags [post]
func (Service) CreateTag(c *gin.Context, db *gorm.DB) (any, error) {
	return saveTag(c, db, 0)
}

// @Summary A45 编辑标签
// @Tags 后台商品目录
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "标签 ID"
// @Param body body TagRequest true "唯一标签名称"
// @Success 200 {object} catalog.Response{data=catalog.Tag}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/tags/{id} [put]
func (Service) UpdateTag(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	return saveTag(c, db, id)
}

func saveTag(c *gin.Context, db *gorm.DB, id uint64) (any, error) {
	var req TagRequest
	if !request.Decode(c, &req) {
		return nil, catalog.ErrInvalid
	}
	req.Name = strings.TrimSpace(req.Name)
	if !validName(req.Name) {
		return nil, catalog.ErrInvalid
	}
	row := catalog.Tag{Name: req.Name}
	err := db.Transaction(func(tx *gorm.DB) error {
		action, before := "tag.create", ""
		if id == 0 {
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		} else {
			if err := lock(tx, &row, id); err != nil {
				return err
			}
			action, before = "tag.update", row.Name
			row.Name = req.Name
			if err := tx.Select("Name").Updates(&row).Error; err != nil {
				return err
			}
		}
		return catalog.Audit(c, tx, "tag", row.ID, action, before, row.Name)
	})
	return row, err
}

// @Summary A46 删除未被商品引用的标签
// @Tags 后台商品目录
// @Security AdminBearer
// @Produce json
// @Param id path int true "标签 ID"
// @Success 200 {object} catalog.Response
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/tags/{id} [delete]
func (Service) DeleteTag(c *gin.Context, db *gorm.DB) (any, error) {
	return deleteEntry(c, db, &catalog.Tag{})
}

func deleteEntry(c *gin.Context, db *gorm.DB, row any) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	return nil, db.Transaction(func(tx *gorm.DB) error {
		// ValidateScope takes a shared lock before attaching products. Take the
		// exclusive lock before checking references, including deleted products.
		if err := lock(tx, row, id); err != nil {
			return err
		}
		var object, before string
		var refs *gorm.DB
		var fileID uint64
		switch v := row.(type) {
		case *catalog.Category:
			object, before = "category", categorySummary(*v)
			refs = tx.Unscoped().Model(&catalog.Product{}).Where("category_id = ?", id)
		case *catalog.Tag:
			object, before = "tag", v.Name
			refs = tx.Model(&catalog.ProductTag{}).Where("tag_id = ?", id)
		case *catalog.Zone:
			object, before, fileID = "zone", zoneSummary(*v), v.ImageFileID
			refs = tx.Unscoped().Model(&catalog.Product{}).Where("zone_id = ?", id)
		default:
			return catalog.ErrInvalid
		}
		var used []uint64
		if err := refs.Limit(1).Pluck("id", &used).Error; err != nil {
			return err
		}
		if len(used) != 0 {
			return catalog.ErrConflict
		}
		if err := media.ChangeImage(tx, fileID, 0); err != nil {
			return err
		}
		if err := tx.Delete(row).Error; err != nil {
			return err
		}
		return catalog.Audit(c, tx, object, id, object+".delete", before, "")
	})
}
