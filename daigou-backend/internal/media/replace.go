package media

import (
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

const maxItems = 100

type Binding struct {
	FileID uint64 `json:"file_id" binding:"required"`
	Usage  string `json:"usage" binding:"required" enums:"cover,detail"`
}

type ReplaceRequest struct {
	Items []Binding `json:"items" binding:"required" maxItems:"100"`
}

func (r ReplaceRequest) valid() bool {
	if r.Items == nil || len(r.Items) > maxItems {
		return false
	}
	seen := make(map[uint64]bool, len(r.Items))
	hasCover := false
	for _, item := range r.Items {
		if item.FileID == 0 || item.FileID > math.MaxInt64 || seen[item.FileID] {
			return false
		}
		seen[item.FileID] = true
		switch item.Usage {
		case cover:
			if hasCover {
				return false
			}
			hasCover = true
		case detail:
		default:
			return false
		}
	}
	return true
}

// @Summary A30 按数组顺序替换商品媒体
// @Description 最多 100 个不同文件，最多一张图片封面；详情支持图片和视频。传空数组清空。
// @Tags 后台商品媒体
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "商品 ID"
// @Param body body ReplaceRequest true "媒体编排"
// @Success 200 {object} catalog.Response{data=[]Item}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/products/{id}/media [put]
func (s *Service) Replace(c *gin.Context, db *gorm.DB) (any, error) {
	productID, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var req ReplaceRequest
	if !request.Decode(c, &req) || !req.valid() {
		return nil, catalog.ErrInvalid
	}
	items := make([]Item, len(req.Items))
	err = db.Transaction(func(tx *gorm.DB) error {
		if _, err := catalog.LockProduct(tx, productID); err != nil {
			return err
		}
		var old []Binding
		if err := tx.Model(&ProductMedia{}).Where("product_id = ?", productID).Order("sort").Find(&old).Error; err != nil {
			return err
		}
		files, err := lockFiles(tx, old, req.Items)
		if err != nil {
			return err
		}
		links := make([]ProductMedia, len(req.Items))
		for i, b := range req.Items {
			file := files[b.FileID]
			if b.Usage == cover && file.Type != "image" {
				return catalog.ErrInvalid
			}
			links[i] = ProductMedia{ProductID: productID, FileID: b.FileID, Usage: b.Usage, Sort: i + 1}
			items[i] = Item{FileInfo: s.info(file), Usage: b.Usage, Sort: i + 1}
		}
		if err := tx.Where("product_id = ?", productID).Delete(&ProductMedia{}).Error; err != nil {
			return err
		}
		if len(links) > 0 {
			if err := tx.Create(&links).Error; err != nil {
				return err
			}
		}
		if err := updateStatus(tx, files, req.Items); err != nil {
			return err
		}
		return catalog.Audit(c, tx, "product", productID, "product.media.replace", fmt.Sprint(old), fmt.Sprint(req.Items))
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// Always lock the union in primary-key order, including files being detached.
func lockFiles(tx *gorm.DB, before, after []Binding) (map[uint64]UploadFile, error) {
	ids := make([]uint64, 0, len(before)+len(after))
	for _, list := range [][]Binding{before, after} {
		for _, b := range list {
			ids = append(ids, b.FileID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	var rows []UploadFile
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id IN ?", ids).Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) != len(ids) {
		return nil, gorm.ErrRecordNotFound
	}
	files := make(map[uint64]UploadFile, len(rows))
	for _, f := range rows {
		if f.Status != temporary && f.Status != bound {
			return nil, catalog.ErrConflict
		}
		files[f.ID] = f
	}
	return files, nil
}

func updateStatus(tx *gorm.DB, files map[uint64]UploadFile, after []Binding) error {
	attached := make([]uint64, 0, len(after))
	for _, b := range after {
		attached = append(attached, b.FileID)
		delete(files, b.FileID)
	}
	if len(attached) > 0 {
		if err := tx.Model(&UploadFile{}).Where("id IN ?", attached).Update("status", bound).Error; err != nil {
			return err
		}
	}
	if len(files) == 0 {
		return nil
	}
	// A current read is needed under MySQL REPEATABLE READ: another product
	// may have bound a file while this transaction was waiting for its lock.
	detached := slices.Sorted(maps.Keys(files))
	var referenced []uint64
	if err := tx.Model(&ProductMedia{}).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("file_id IN ?", detached).Pluck("file_id", &referenced).Error; err != nil {
		return err
	}
	for _, id := range referenced {
		delete(files, id)
	}
	if len(files) == 0 {
		return nil
	}
	unused := slices.Sorted(maps.Keys(files))
	return tx.Model(&UploadFile{}).Where("id IN ? AND content_refs = 0", unused).Update("status", temporary).Error
}
