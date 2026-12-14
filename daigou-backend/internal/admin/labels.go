package admin

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

type UserLabel struct {
	ID        uint64         `gorm:"primaryKey"`
	Name      foundation.Key `gorm:"size:256;not null;uniqueIndex"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (UserLabel) TableName() string { return "t_user_label" }

type UserLabelRel struct {
	ID        uint64 `gorm:"primaryKey"`
	UserID    uint64 `gorm:"not null;uniqueIndex:uk_user_label_rel"`
	LabelID   uint64 `gorm:"not null;uniqueIndex:uk_user_label_rel;index"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (UserLabelRel) TableName() string { return "t_user_label_rel" }

// LabelModels returns the label definitions and memberships for setup.
func LabelModels() []any { return []any{&UserLabel{}, &UserLabelRel{}} }

func labelMemberships(db *gorm.DB) *gorm.DB {
	return db.Model(&UserLabelRel{}).Joins("JOIN t_user_label l ON l.id = t_user_label_rel.label_id")
}

// The caller holds the user row lock. Resolve shared definitions in sorted
// order, using a current read even if another user just created a label.
func replaceLabels(tx *gorm.DB, userID uint64, names []string) error {
	if err := tx.Where("user_id = ?", userID).Delete(&UserLabelRel{}).Error; err != nil || len(names) == 0 {
		return err
	}
	labels := make([]UserLabel, len(names))
	for i, name := range names {
		labels[i].Name = foundation.Key(name)
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&labels).Error; err != nil {
		return err
	}
	var ids []uint64
	if err := tx.Model(&UserLabel{}).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("name IN ?", names).Order("name").Pluck("id", &ids).Error; err != nil {
		return err
	}
	if len(ids) != len(names) {
		return errConflict
	}
	links := make([]UserLabelRel, len(ids))
	for i, id := range ids {
		links[i] = UserLabelRel{UserID: userID, LabelID: id}
	}
	return tx.Create(&links).Error
}
