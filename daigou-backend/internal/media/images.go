package media

import (
	"math"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
)

// ChangeImage adjusts one zone or banner reference within the owning
// transaction. Zero denotes no image. Lock the owner before calling this.
func ChangeImage(tx *gorm.DB, oldID, newID uint64) error {
	if oldID == newID {
		return nil
	}
	if newID > math.MaxInt64 {
		return catalog.ErrInvalid
	}
	var before, after []Binding
	if oldID != 0 {
		before = []Binding{{FileID: oldID}}
	}
	if newID != 0 {
		after = []Binding{{FileID: newID}}
	}
	files, err := lockFiles(tx, before, after)
	if err != nil {
		return err
	}
	if newID != 0 {
		if files[newID].Type != "image" {
			return catalog.ErrInvalid
		}
		if err := tx.Model(&UploadFile{}).Where("id = ?", newID).
			Update("content_refs", gorm.Expr("content_refs + 1")).Error; err != nil {
			return err
		}
	}
	if oldID != 0 {
		if files[oldID].ContentRefs <= 0 {
			return catalog.ErrConflict
		}
		if err := tx.Model(&UploadFile{}).Where("id = ?", oldID).
			Update("content_refs", gorm.Expr("content_refs - 1")).Error; err != nil {
			return err
		}
	}
	return updateStatus(tx, files, after)
}

// ImageURLs resolves current CDN URLs in one query; do not persist them.
func (s *Service) ImageURLs(db *gorm.DB, ids []uint64) (map[uint64]string, error) {
	urls := make(map[uint64]string, len(ids))
	if len(ids) == 0 {
		return urls, nil
	}
	var files []UploadFile
	if err := db.Select("id", "storage_key").Where("id IN ? AND type = ? AND status = ?", ids, "image", bound).
		Find(&files).Error; err != nil {
		return nil, err
	}
	for _, f := range files {
		urls[f.ID] = s.info(f).URL
	}
	return urls, nil
}
