package catalog

import (
	"context"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Visible excludes soft-deleted products and disabled zones. Future checkout
// callers must repeat this check inside the order transaction.
func Visible(db *gorm.DB, id uint64) (Product, error) {
	var p Product
	err := db.Where("published = ? AND zone_id IN (?)", true,
		db.Model(&Zone{}).Select("id").Where("enabled = ?", true)).Take(&p, id).Error
	return p, err
}

// ValidateScope checks the complete replacement set, not only the added tags.
func ValidateScope(tx *gorm.DB, p Product, tagIDs []uint64) error {
	lock := clause.Locking{Strength: "SHARE"}
	var z Zone
	if err := tx.Clauses(lock).Take(&z, p.ZoneID).Error; err != nil {
		return err
	}
	if p.Published && !z.Enabled {
		return ErrConflict
	}
	if err := tx.Clauses(lock).Take(&Category{}, p.CategoryID).Error; err != nil {
		return err
	}
	if len(tagIDs) != 0 {
		var tags []Tag
		if err := tx.Clauses(lock).Where("id IN ?", tagIDs).Order("id").Find(&tags).Error; err != nil {
			return err
		}
		if len(tags) != len(tagIDs) {
			return ErrInvalid
		}
	}
	return nil
}

func TagIDs(db *gorm.DB, id uint64) ([]uint64, error) {
	ids := []uint64{}
	err := db.Model(&ProductTag{}).Where("product_id = ?", id).Order("tag_id").Pluck("tag_id", &ids).Error
	return ids, err
}

type Fixture struct {
	CategoryID uint64 `json:"category_id"`
	ZoneID     uint64 `json:"zone_id"`
	TagID      uint64 `json:"tag_id"`
}

// SeedFixture is explicit: schema migrations never create business records.
func SeedFixture(ctx context.Context, db *gorm.DB) (Fixture, error) {
	if db.Dialector.Name() != "sqlite" {
		return Fixture{}, ErrInvalid
	}
	var zone Zone
	var category Category
	var tag Tag
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where(Zone{Name: "联调专区"}).Attrs(Zone{Enabled: true}).FirstOrCreate(&zone).Error; err != nil {
			return err
		}
		if err := tx.Where(Category{Name: "联调分类"}).FirstOrCreate(&category).Error; err != nil {
			return err
		}
		return tx.Where(Tag{Name: "联调标签"}).FirstOrCreate(&tag).Error
	})
	return Fixture{CategoryID: category.ID, ZoneID: zone.ID, TagID: tag.ID}, err
}
