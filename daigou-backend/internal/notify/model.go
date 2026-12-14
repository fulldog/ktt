// Package notify owns shop subscriptions, one-use WeChat grants and the
// transactional subscription-message outbox. It does not start a scheduler.
package notify

import (
	"time"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

func Models() []any {
	return []any{&ShopSubscription{}, &MessageGrant{}, &MessageTemplate{}, &PushRecord{}}
}

type ShopSubscription struct {
	ID         uint64    `gorm:"primaryKey" json:"-"`
	UserID     uint64    `gorm:"uniqueIndex;not null" json:"-"`
	Subscribed bool      `gorm:"not null;index" json:"subscribed"`
	CreatedAt  time.Time `json:"-"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func (ShopSubscription) TableName() string { return "t_shop_subscription" }

type MessageGrant struct {
	ID           uint64         `gorm:"primaryKey" json:"id"`
	UserID       uint64         `gorm:"not null;uniqueIndex:uk_grant_event" json:"-"`
	TemplateCode string         `gorm:"size:48;not null;uniqueIndex:uk_grant_event" json:"template_code"`
	TemplateID   string         `gorm:"size:128;not null" json:"template_id"`
	GrantEvent   foundation.Key `gorm:"size:96;not null;uniqueIndex:uk_grant_event" json:"grant_event"`
	Result       string         `gorm:"size:16;not null" json:"result"`
	Available    bool           `gorm:"not null" json:"available"`
	ReservedBy   uint64         `gorm:"not null;default:0" json:"-"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"-"`
}

func (MessageGrant) TableName() string { return "t_message_grant" }

type MessageTemplate struct {
	ID         uint64            `gorm:"primaryKey" json:"id"`
	Code       string            `gorm:"size:48;not null;uniqueIndex" json:"code"`
	TemplateID string            `gorm:"type:varbinary(128);not null;uniqueIndex" json:"template_id"`
	EventType  string            `gorm:"size:32;not null;index" json:"event_type"`
	FieldMap   map[string]string `gorm:"serializer:json;type:text" json:"field_map,omitempty"`
	Enabled    bool              `gorm:"not null" json:"enabled"`
	CreatedAt  time.Time         `json:"created_at"`
	UpdatedAt  time.Time         `json:"updated_at"`
}

func (MessageTemplate) TableName() string { return "t_message_template" }

const (
	Processing = "processing"
	Skipped    = "skipped"
	Accepted   = "accepted"
	Failed     = "failed"
)

// PushRecord is the admin-facing projection. Never expose OpenIDs or payloads.
type PushRecord struct {
	ID           uint64         `gorm:"primaryKey" json:"id"`
	BatchNo      foundation.Key `gorm:"size:128;index;not null" json:"batch_no"`
	EventType    string         `gorm:"size:32;not null" json:"event_type"`
	BusinessID   uint64         `gorm:"not null" json:"business_id"`
	UserID       uint64         `gorm:"index;not null" json:"user_id"`
	TemplateCode string         `gorm:"size:48;not null" json:"template_code"`
	TemplateID   string         `gorm:"size:128;not null" json:"template_id"`
	MessageID    *uint64        `gorm:"uniqueIndex" json:"message_id,omitempty"`
	GrantID      uint64         `gorm:"not null" json:"-"`
	Status       string         `gorm:"size:16;index;not null" json:"status"`
	Reason       string         `gorm:"size:96;not null" json:"reason"`
	Attempts     uint           `gorm:"not null" json:"attempts"`
	NextRunAt    *time.Time     `json:"next_run_at,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
}

func (PushRecord) TableName() string { return "t_push_record" }
