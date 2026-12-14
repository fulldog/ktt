package home

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

// @Summary A80 后台公告和代购说明列表（含未发布）
// @Tags 后台首页
// @Security AdminBearer
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Param kind query string false "类型" Enums(notice,guide)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Notice}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/notices [get]
func (s Service) ListNotices(c *gin.Context, db *gorm.DB) (any, error) {
	return notices(c, db.Model(&Notice{}))
}

// @Summary C07 已发布的公告和代购说明
// @Tags 小程序首页
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Param kind query string false "类型" Enums(notice,guide)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Notice}}
// @Failure 400,500 {object} catalog.Response
// @Router /api/v1/home/notices [get]
func (s Service) PublicNotices(c *gin.Context, db *gorm.DB) (any, error) {
	return notices(c, db.Model(&Notice{}).Where("published = ?", true))
}

func validKind(kind string) bool { return kind == kindNotice || kind == kindGuide }

func notices(c *gin.Context, query *gorm.DB) (any, error) {
	if kind, ok := c.GetQuery("kind"); ok {
		if !validKind(kind) {
			return nil, catalog.ErrInvalid
		}
		query = query.Where("kind = ?", kind)
	}
	var rows []Notice
	return catalog.Paginate(c, query.Order("sort"), &rows)
}

// @Summary C08 已发布的公告或代购说明详情
// @Tags 小程序首页
// @Produce json
// @Param id path int true "公告 ID"
// @Success 200 {object} catalog.Response{data=Notice}
// @Failure 400,404,500 {object} catalog.Response
// @Router /api/v1/home/notices/{id} [get]
func (s Service) PublicNotice(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var n Notice
	err = db.Where("published = ?", true).Take(&n, id).Error
	return n, err
}

// @Summary A81 新增公告或代购说明
// @Tags 后台首页
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param body body NoticeRequest true "标题、正文、类型、排序和发布状态"
// @Success 200 {object} catalog.Response{data=Notice}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/notices [post]
func (s Service) CreateNotice(c *gin.Context, db *gorm.DB) (any, error) {
	return saveNotice(c, db, 0)
}

// @Summary A82 全量编辑公告或代购说明
// @Tags 后台首页
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "公告 ID"
// @Param body body NoticeRequest true "标题、正文、类型、排序和发布状态"
// @Success 200 {object} catalog.Response{data=Notice}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/notices/{id} [put]
func (s Service) UpdateNotice(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	return saveNotice(c, db, id)
}

func (n Notice) summary() string {
	return fmt.Sprintf("kind=%s title=%q sort=%d published=%t content_sha256=%x",
		n.Kind, n.Title, n.Sort, n.Published, sha256.Sum256([]byte(n.Content)))
}

func saveNotice(c *gin.Context, db *gorm.DB, id uint64) (any, error) {
	var req NoticeRequest
	if !request.Decode(c, &req) {
		return nil, catalog.ErrInvalid
	}
	req.Title = strings.TrimSpace(req.Title)
	req.Content = strings.TrimSpace(req.Content)
	if !validKind(req.Kind) || req.Sort < 0 || req.Title == "" || req.Content == "" ||
		utf8.RuneCountInString(req.Title) > 128 || utf8.RuneCountInString(req.Content) > 8000 {
		return nil, catalog.ErrInvalid
	}
	var n Notice
	err := db.Transaction(func(tx *gorm.DB) error {
		action, before := "notice.create", ""
		if id == 0 {
			n.NoticeRequest = req
			if err := tx.Create(&n).Error; err != nil {
				return err
			}
		} else {
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&n, id).Error; err != nil {
				return err
			}
			action, before = "notice.update", n.summary()
			n.NoticeRequest = req
			if err := tx.Model(&n).Select("Kind", "Title", "Content", "Sort", "Published").Updates(&n).Error; err != nil {
				return err
			}
		}
		return catalog.Audit(c, tx, "notice", n.ID, action, before, n.summary())
	})
	return n, err
}

// @Summary A83 撤下公告或代购说明
// @Tags 后台首页
// @Security AdminBearer
// @Produce json
// @Param id path int true "公告 ID"
// @Success 200 {object} catalog.Response
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/notices/{id} [delete]
func (s Service) DeleteNotice(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	return nil, db.Transaction(func(tx *gorm.DB) error {
		var n Notice
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&n, id).Error; err != nil {
			return err
		}
		if err := tx.Delete(&n).Error; err != nil {
			return err
		}
		return catalog.Audit(c, tx, "notice", id, "notice.delete", n.summary(), "")
	})
}
