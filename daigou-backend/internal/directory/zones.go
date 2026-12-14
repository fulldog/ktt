package directory

import (
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type ZoneRequest struct {
	Name        string `json:"name" binding:"required" maxLength:"64"`
	Sort        int    `json:"sort"`
	Enabled     *bool  `json:"enabled" binding:"required"`
	ImageFileID uint64 `json:"image_file_id"`
}

// @Summary A47 专区列表（含停用）
// @Tags 后台商品目录
// @Security AdminBearer
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]catalog.Zone}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/zones [get]
func (s Service) ListZones(c *gin.Context, db *gorm.DB) (any, error) {
	return s.zones(c, db, false)
}

// @Summary C09 已启用专区列表
// @Tags 小程序商品
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]catalog.Zone}}
// @Failure 400,500 {object} catalog.Response
// @Router /api/v1/zones [get]
func (s Service) PublicZones(c *gin.Context, db *gorm.DB) (any, error) {
	return s.zones(c, db, true)
}

func (s Service) zones(c *gin.Context, db *gorm.DB, public bool) (any, error) {
	query := db.Model(&catalog.Zone{}).Order("sort")
	if public {
		query = query.Where("enabled = ?", true)
	}
	var rows []catalog.Zone
	page, err := catalog.Paginate(c, query, &rows)
	if err != nil {
		return nil, err
	}
	return page, s.fillImages(db, rows)
}

func (s Service) fillImages(db *gorm.DB, rows []catalog.Zone) error {
	ids := make([]uint64, 0, len(rows))
	for _, row := range rows {
		if row.ImageFileID != 0 {
			ids = append(ids, row.ImageFileID)
		}
	}
	urls, err := s.Files.ImageURLs(db, ids)
	if err != nil {
		return err
	}
	for i := range rows {
		rows[i].ImageURL = urls[rows[i].ImageFileID]
	}
	return nil
}

// @Summary C10 已启用专区详情
// @Tags 小程序商品
// @Produce json
// @Param id path int true "专区 ID"
// @Success 200 {object} catalog.Response{data=catalog.Zone}
// @Failure 400,404,500 {object} catalog.Response
// @Router /api/v1/zones/{id} [get]
func (s Service) PublicZone(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var row catalog.Zone
	if err := db.Where("enabled = ?", true).Take(&row, id).Error; err != nil {
		return nil, err
	}
	return s.withImage(db, row)
}

func (s Service) withImage(db *gorm.DB, row catalog.Zone) (catalog.Zone, error) {
	rows := []catalog.Zone{row}
	err := s.fillImages(db, rows)
	return rows[0], err
}

// @Summary A48 新增专区
// @Tags 后台商品目录
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param body body ZoneRequest true "专区名称、排序、启用状态和可选图片文件 ID"
// @Success 200 {object} catalog.Response{data=catalog.Zone}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/zones [post]
func (s Service) CreateZone(c *gin.Context, db *gorm.DB) (any, error) {
	return s.saveZone(c, db, 0)
}

// @Summary A49 编辑专区
// @Tags 后台商品目录
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "专区 ID"
// @Param body body ZoneRequest true "全量替换，图片文件 ID 为 0 或省略时清空图片"
// @Success 200 {object} catalog.Response{data=catalog.Zone}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/zones/{id} [put]
func (s Service) UpdateZone(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	return s.saveZone(c, db, id)
}

func zoneSummary(z catalog.Zone) string {
	return fmt.Sprintf("name=%q sort=%d enabled=%t image_file_id=%d", z.Name, z.Sort, z.Enabled, z.ImageFileID)
}

func (s Service) saveZone(c *gin.Context, db *gorm.DB, id uint64) (any, error) {
	var req ZoneRequest
	if !request.Decode(c, &req) || req.Enabled == nil {
		return nil, catalog.ErrInvalid
	}
	req.Name = strings.TrimSpace(req.Name)
	if !validName(req.Name) {
		return nil, catalog.ErrInvalid
	}
	var row catalog.Zone
	err := db.Transaction(func(tx *gorm.DB) error {
		action, before := "zone.create", ""
		if id != 0 {
			if err := lock(tx, &row, id); err != nil {
				return err
			}
			action, before = "zone.update", zoneSummary(row)
		}
		if err := media.ChangeImage(tx, row.ImageFileID, req.ImageFileID); err != nil {
			return err
		}
		row.Name, row.Sort, row.Enabled = req.Name, req.Sort, *req.Enabled
		row.ImageFileID, row.ImageURL = req.ImageFileID, ""
		if id == 0 {
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		} else if err := tx.Select("Name", "Sort", "Enabled", "ImageFileID", "ImageURL").Updates(&row).Error; err != nil {
			return err
		}
		if err := catalog.Audit(c, tx, "zone", row.ID, action, before, zoneSummary(row)); err != nil {
			return err
		}
		var err error
		row, err = s.withImage(tx, row)
		return err
	})
	return row, err
}

// @Summary A50 删除未被商品引用的专区
// @Tags 后台商品目录
// @Security AdminBearer
// @Produce json
// @Param id path int true "专区 ID"
// @Success 200 {object} catalog.Response
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/zones/{id} [delete]
func (Service) DeleteZone(c *gin.Context, db *gorm.DB) (any, error) {
	return deleteEntry(c, db, &catalog.Zone{})
}
