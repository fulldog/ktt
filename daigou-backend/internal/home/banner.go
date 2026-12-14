package home

import (
	"fmt"
	"math"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

var beijing = time.FixedZone("CST", 8*60*60)

// @Summary A76 后台轮播列表（含未发布和已过期）
// @Tags 后台首页
// @Security AdminBearer
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Banner}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/banners [get]
func (s Service) ListBanners(c *gin.Context, db *gorm.DB) (any, error) {
	return s.banners(c, db, db.Model(&Banner{}))
}

// @Summary C06 已发布且跳转目标可见的有效轮播
// @Description 北京时间，包含开始时刻，不含结束时刻。按 sort、id 升序。
// @Tags 小程序首页
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Banner}}
// @Failure 400,500 {object} catalog.Response
// @Router /api/v1/home/banners [get]
func (s Service) PublicBanners(c *gin.Context, db *gorm.DB) (any, error) {
	// Apply target visibility before counting and paging. Product visibility
	// includes its parent zone, as in catalog.Visible.
	zones := db.Model(&catalog.Zone{}).Select("id").Where("enabled = ?", true)
	products := db.Model(&catalog.Product{}).Select("id").Where("published = ? AND zone_id IN (?)", true, zones)
	notices := db.Model(&Notice{}).Select("id").Where("published = ?", true)
	now := db.NowFunc().UTC()
	query := db.Model(&Banner{}).Where("published = ?", true).
		Where("(starts_at IS NULL OR starts_at <= ?) AND (ends_at IS NULL OR ends_at > ?)", now, now).
		Where(`((target_type = ? AND target_id = 0)
			OR (target_type = ? AND target_id IN (?))
			OR (target_type = ? AND target_id IN (?))
			OR (target_type = ? AND target_id IN (?)))`,
			targetNone, targetZone, zones, targetProduct, products, targetNotice, notices)
	return s.banners(c, db, query)
}

func (s Service) banners(c *gin.Context, db, query *gorm.DB) (any, error) {
	var rows []*Banner
	page, err := catalog.Paginate(c, query.Order("sort"), &rows)
	if err != nil {
		return nil, err
	}
	return page, s.presentBanners(db, rows...)
}

// Storage and comparisons use UTC, while every HTTP response uses UTC+8.
func (s Service) presentBanners(db *gorm.DB, rows ...*Banner) error {
	ids := make([]uint64, len(rows))
	for i, b := range rows {
		ids[i] = b.FileID
	}
	urls, err := s.Files.ImageURLs(db, ids)
	if err != nil {
		return err
	}
	for _, b := range rows {
		b.ImageURL = urls[b.FileID]
		for _, moment := range []*time.Time{b.StartsAt, b.EndsAt} {
			if moment != nil {
				*moment = moment.In(beijing)
			}
		}
	}
	return nil
}

// @Summary A77 新增轮播
// @Description 仅支持内部目标；none 时 target_id 为 0，否则为正整数。时间可省略，采用 RFC3339，按北京时间左闭右开。
// @Tags 后台首页
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param body body BannerRequest true "轮播配置"
// @Success 200 {object} catalog.Response{data=Banner}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/banners [post]
func (s Service) CreateBanner(c *gin.Context, db *gorm.DB) (any, error) {
	return s.saveBanner(c, db, 0)
}

// @Summary A78 全量编辑轮播
// @Tags 后台首页
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "轮播 ID"
// @Param body body BannerRequest true "轮播配置；省略时间清除对应限制"
// @Success 200 {object} catalog.Response{data=Banner}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/banners/{id} [put]
func (s Service) UpdateBanner(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	return s.saveBanner(c, db, id)
}

func (r *BannerRequest) normalizeAndValidate() bool {
	if r.FileID == 0 || r.FileID > math.MaxInt64 || r.Sort < 0 || r.TargetID > math.MaxInt64 {
		return false
	}
	for _, moment := range []*time.Time{r.StartsAt, r.EndsAt} {
		if moment != nil {
			*moment = moment.UTC()
			if moment.Year() < 1000 || moment.In(beijing).Year() > 9999 {
				return false
			}
		}
	}
	if r.StartsAt != nil && r.EndsAt != nil && !r.StartsAt.Before(*r.EndsAt) {
		return false
	}
	switch r.TargetType {
	case targetNone:
		return r.TargetID == 0
	case targetZone, targetProduct, targetNotice:
		return r.TargetID != 0
	default:
		return false
	}
}

// A target can be scheduled before publication, but it must exist.
func (r BannerRequest) checkTarget(tx *gorm.DB) error {
	query := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("id")
	switch r.TargetType {
	case targetZone:
		return query.Take(&catalog.Zone{}, r.TargetID).Error
	case targetProduct:
		return query.Take(&catalog.Product{}, r.TargetID).Error
	case targetNotice:
		return query.Take(&Notice{}, r.TargetID).Error
	default:
		return nil
	}
}

func (b Banner) summary() string {
	return fmt.Sprintf("file=%d target=%s:%d sort=%d published=%t starts=%v ends=%v",
		b.FileID, b.TargetType, b.TargetID, b.Sort, b.Published, b.StartsAt, b.EndsAt)
}

func (s Service) saveBanner(c *gin.Context, db *gorm.DB, id uint64) (any, error) {
	var req BannerRequest
	if !request.Decode(c, &req) || !req.normalizeAndValidate() {
		return nil, catalog.ErrInvalid
	}
	var b Banner
	err := db.Transaction(func(tx *gorm.DB) error {
		action, before := "banner.create", ""
		if id != 0 {
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&b, id).Error; err != nil {
				return err
			}
			action, before = "banner.update", b.summary()
		}
		// An operator can still unpublish a banner after its target was deleted.
		if req.Published || req.TargetType != b.TargetType || req.TargetID != b.TargetID {
			if err := req.checkTarget(tx); err != nil {
				return err
			}
		}
		if err := media.ChangeImage(tx, b.FileID, req.FileID); err != nil {
			return err
		}
		b.BannerRequest = req
		if id == 0 {
			if err := tx.Create(&b).Error; err != nil {
				return err
			}
		} else if err := tx.Model(&b).Select("FileID", "TargetType", "TargetID", "Sort", "Published", "StartsAt", "EndsAt").
			Updates(&b).Error; err != nil {
			return err
		}
		if err := catalog.Audit(c, tx, "banner", b.ID, action, before, b.summary()); err != nil {
			return err
		}
		return s.presentBanners(tx, &b)
	})
	return b, err
}

// @Summary A79 撤下轮播并解除图片引用
// @Tags 后台首页
// @Security AdminBearer
// @Produce json
// @Param id path int true "轮播 ID"
// @Success 200 {object} catalog.Response
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/banners/{id} [delete]
func (s Service) DeleteBanner(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	return nil, db.Transaction(func(tx *gorm.DB) error {
		var b Banner
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&b, id).Error; err != nil {
			return err
		}
		if err := media.ChangeImage(tx, b.FileID, 0); err != nil {
			return err
		}
		if err := tx.Delete(&b).Error; err != nil {
			return err
		}
		return catalog.Audit(c, tx, "banner", id, "banner.delete", b.summary(), "")
	})
}
