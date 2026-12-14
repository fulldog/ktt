// Package home manages storefront banners, announcements and shopping guides.
package home

import (
	"time"

	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/media"
)

type Service struct {
	Files *media.Service
}

func Models() []any { return []any{&Banner{}, &Notice{}} }

const (
	targetNone    = "none"
	targetZone    = "zone"
	targetProduct = "product"
	targetNotice  = "notice"

	kindNotice = "notice"
	kindGuide  = "guide"
)

type BannerRequest struct {
	FileID     uint64     `gorm:"not null;index" json:"file_id" binding:"required" minimum:"1"`
	TargetType string     `gorm:"size:16;not null" json:"target_type" binding:"required" enums:"zone,product,notice,none"`
	TargetID   uint64     `gorm:"not null" json:"target_id"`
	Sort       int        `gorm:"not null" json:"sort" minimum:"0"`
	Published  bool       `gorm:"not null" json:"published"`
	StartsAt   *time.Time `gorm:"precision:6" json:"starts_at" example:"2026-12-01T00:00:00+08:00"`
	EndsAt     *time.Time `gorm:"precision:6" json:"ends_at" example:"2027-01-01T00:00:00+08:00"`
}

type Banner struct {
	ID uint64 `gorm:"primaryKey" json:"id"`
	BannerRequest
	ImageURL  string         `gorm:"-" json:"image_url"`
	CreatedAt time.Time      `json:"-"`
	UpdatedAt time.Time      `json:"-"`
	DeletedAt gorm.DeletedAt `gorm:"index" json:"-"`
}

func (Banner) TableName() string { return "t_home_banner" }

type NoticeRequest struct {
	Kind      string `gorm:"size:16;not null" json:"kind" binding:"required" enums:"notice,guide"`
	Title     string `gorm:"size:128;not null" json:"title" binding:"required" maxLength:"128"`
	Content   string `gorm:"type:text;not null" json:"content" binding:"required" maxLength:"8000"`
	Sort      int    `gorm:"not null" json:"sort" minimum:"0"`
	Published bool   `gorm:"not null" json:"published"`
}

type Notice struct {
	ID uint64 `gorm:"primaryKey" json:"id"`
	NoticeRequest
	CreatedAt time.Time      `json:"-"`
	UpdatedAt time.Time      `json:"-"`
	DeletedAt gorm.DeletedAt `gorm:"index" json:"-"`
}

func (Notice) TableName() string { return "t_notice" }
