// Package admin provides the back-office account and session endpoints.
package admin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type account struct {
	ID            uint64 `gorm:"primaryKey"`
	Username      string `gorm:"size:64;not null;uniqueIndex"`
	PasswordHash  string `gorm:"size:60;not null" json:"-"`
	RoleID        uint64 `gorm:"not null;index"`
	PickupPointID uint64 `gorm:"not null;index"`
	// W01–W03 point numbers were placeholders, not real assignments.
	PointAssigned  bool   `gorm:"not null;default:false"`
	Enabled        bool   `gorm:"not null"`
	SessionVersion uint64 `gorm:"not null;default:0" json:"-"`
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (account) TableName() string { return "t_admin" }

type role struct {
	ID        uint64 `gorm:"primaryKey"`
	Code      string `gorm:"size:64;not null;uniqueIndex"`
	Name      string `gorm:"size:64;not null"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (role) TableName() string { return "t_role" }

// Models returns the models for the application's migration runner.
func Models() []any { return []any{&account{}, &role{}, &Permission{}, &rolePermission{}} }

// Bootstrap initializes an empty installation without changing existing accounts.
func Bootstrap(ctx context.Context, db *gorm.DB, username, password string) error {
	db = db.WithContext(ctx)
	existing := db.Select("id").Limit(1).Find(&account{})
	if existing.Error != nil || existing.RowsAffected > 0 {
		return existing.Error
	}

	username = strings.TrimSpace(username)
	if username == "" || utf8.RuneCountInString(username) > 64 || strings.TrimSpace(password) == "" {
		return errors.New("admin: valid initial username and password required")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("admin: hash initial password: %w", err)
	}

	return db.Transaction(func(tx *gorm.DB) error {
		// Serialize initializers on the unique role, then recheck after hashing.
		lock := clause.Locking{Strength: "UPDATE"}
		var r role
		if err := tx.Clauses(lock).Where(role{Code: "admin"}).
			Attrs(role{Name: "管理员"}).FirstOrCreate(&r).Error; err != nil {
			return fmt.Errorf("admin: initialize role: %w", err)
		}
		found := tx.Clauses(lock).Select("id").Limit(1).Find(&account{})
		if found.Error != nil || found.RowsAffected > 0 {
			return found.Error
		}
		return tx.Create(&account{
			Username: username, PasswordHash: string(hash), RoleID: r.ID,
			Enabled: true,
		}).Error
	})
}
