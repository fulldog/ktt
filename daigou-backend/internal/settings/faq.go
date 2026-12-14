package settings

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type FAQFields struct {
	Category  string `gorm:"size:64;not null;index" json:"category" binding:"required" maxLength:"64"`
	Question  string `gorm:"size:256;not null" json:"question" binding:"required" maxLength:"256"`
	Answer    string `gorm:"type:text;not null" json:"answer" binding:"required" maxLength:"8000"`
	Published bool   `gorm:"not null;index:idx_faq_public" json:"published"`
	Sort      int    `gorm:"not null;index:idx_faq_public" json:"sort" minimum:"0"`
}

type FAQUpdate struct {
	FAQFields
	Version uint64 `gorm:"not null" json:"version" binding:"required" minimum:"1"`
}

type FAQ struct {
	ID uint64 `gorm:"primaryKey" json:"id"`
	FAQUpdate
	CreatedAt time.Time      `json:"-"`
	UpdatedAt time.Time      `json:"-"`
	DeletedAt gorm.DeletedAt `gorm:"index" json:"-"`
}

func (FAQ) TableName() string { return "t_faq" }

func (f *FAQFields) normalize() bool {
	f.Category = strings.TrimSpace(f.Category)
	f.Question = strings.TrimSpace(f.Question)
	f.Answer = strings.TrimSpace(f.Answer)
	return validText(f.Category, 64) && validText(f.Question, 256) &&
		validText(f.Answer, 8000) && f.Sort >= 0 && f.Sort <= 2147483647
}

func (f FAQ) summary() string {
	return fmt.Sprintf("version=%d published=%t sort=%d content_sha256=%x",
		f.Version, f.Published, f.Sort, sha256.Sum256([]byte(f.Category+"\x00"+f.Question+"\x00"+f.Answer)))
}

// @Summary A107 后台常见问题列表（含未发布）
// @Tags 后台客服
// @Security AdminBearer
// @Produce json
// @Param category query string false "分类"
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]FAQ}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/faqs [get]
func listFAQs(c *gin.Context, db *gorm.DB) (any, error) {
	q := db.Model(&FAQ{})
	if category, ok := c.GetQuery("category"); ok {
		category = strings.TrimSpace(category)
		if !validText(category, 64) {
			return nil, catalog.ErrInvalid
		}
		q = q.Where("category = ?", category)
	}
	var rows []FAQ
	return catalog.Paginate(c, q.Order("sort"), &rows)
}

// @Summary C57 已发布常见问题列表
// @Tags 小程序客服
// @Produce json
// @Param category query string false "分类"
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]FAQ}}
// @Failure 400,500 {object} catalog.Response
// @Router /api/v1/faqs [get]
func publicFAQs(c *gin.Context, db *gorm.DB) (any, error) {
	return listFAQs(c, db.Where("published = ?", true))
}

// @Summary C58 已发布常见问题详情
// @Tags 小程序客服
// @Produce json
// @Param id path int true "问题 ID"
// @Success 200 {object} catalog.Response{data=FAQ}
// @Failure 400,404,500 {object} catalog.Response
// @Router /api/v1/faqs/{id} [get]
func publicFAQ(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var f FAQ
	err = db.Where("published = ?", true).Take(&f, id).Error
	return f, err
}

// @Summary A108 新增常见问题
// @Tags 后台客服
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param body body FAQFields true "问题内容、排序和发布状态"
// @Success 200 {object} catalog.Response{data=FAQ}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/faqs [post]
func createFAQ(c *gin.Context, db *gorm.DB) (any, error) {
	var f FAQ
	if !request.Decode(c, &f.FAQFields) || !f.normalize() {
		return nil, catalog.ErrInvalid
	}
	f.Version = 1
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&f).Error; err != nil {
			return err
		}
		return catalog.Audit(c, tx, "faq", f.ID, "faq.create", "", f.summary())
	})
	return f, err
}

// @Summary A109 全量修改常见问题
// @Tags 后台客服
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "问题 ID"
// @Param body body FAQUpdate true "当前版本与新内容"
// @Success 200 {object} catalog.Response{data=FAQ}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/faqs/{id} [put]
func updateFAQ(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var req FAQUpdate
	if !request.Decode(c, &req) || req.Version == 0 || !req.normalize() {
		return nil, catalog.ErrInvalid
	}
	var f FAQ
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Take(&f, id).Error; err != nil {
			return err
		}
		if req.Version != f.Version {
			return catalog.ErrConflict
		}
		before := f.summary()
		f.FAQUpdate = req
		f.Version++
		res := tx.Model(&f).Where("version = ?", req.Version).
			Select("Category", "Question", "Answer", "Sort", "Published", "Version").Updates(&f)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return catalog.ErrConflict
		}
		return catalog.Audit(c, tx, "faq", id, "faq.update", before, f.summary())
	})
	return f, err
}

// @Summary A110 按版本软删除常见问题
// @Tags 后台客服
// @Security AdminBearer
// @Produce json
// @Param id path int true "问题 ID"
// @Param version query int true "当前问题版本"
// @Success 200 {object} catalog.Response
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/faqs/{id} [delete]
func deleteFAQ(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	v, err := queryVersion(c)
	if err != nil || v == nil || *v == 0 {
		return nil, catalog.ErrInvalid
	}
	return nil, db.Transaction(func(tx *gorm.DB) error {
		var f FAQ
		if err := tx.Take(&f, id).Error; err != nil {
			return err
		}
		res := tx.Where("version = ?", *v).Delete(&f)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return catalog.ErrConflict
		}
		return catalog.Audit(c, tx, "faq", id, "faq.delete", f.summary(), "")
	})
}
