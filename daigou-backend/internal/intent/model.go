// Package intent collects non-binding demand. It has no order or stock lifecycle.
package intent

import (
	"time"

	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
)

const (
	pending    = "pending"
	processing = "processing"
	completed  = "completed"
	rejected   = "rejected"
)

var beijing = time.FixedZone("CST", 8*60*60)

type Request struct {
	ID          uint64     `gorm:"primaryKey" json:"id"`
	UserID      uint64     `gorm:"not null;index" json:"user_id"`
	GroupID     uint64     `gorm:"not null;index" json:"group_id"`
	AssigneeID  uint64     `gorm:"not null;index:idx_intent_queue" json:"assignee_id"`
	Status      string     `gorm:"size:16;not null;index:idx_intent_queue" json:"status" enums:"pending,processing,completed,rejected"`
	Version     uint64     `gorm:"not null" json:"version"`
	HandlerType string     `gorm:"size:16;not null" json:"handler_type"`
	HandlerID   uint64     `gorm:"not null" json:"handler_id"`
	HandledAt   *time.Time `json:"handled_at"`
	Reason      string     `gorm:"size:512;not null" json:"reason"`
	CreatedAt   time.Time  `gorm:"not null" json:"created_at"`
	UpdatedAt   time.Time  `gorm:"not null" json:"updated_at"`
	Items       []Item     `gorm:"foreignKey:RequestID;-:migration" json:"items"`
}

func (Request) TableName() string { return "t_purchase_request" }

func (r *Request) displayTimes() {
	r.CreatedAt = r.CreatedAt.In(beijing)
	r.UpdatedAt = r.UpdatedAt.In(beijing)
	if r.HandledAt != nil {
		at := r.HandledAt.In(beijing)
		r.HandledAt = &at
	}
}

// Binary keys prevent MySQL's default collation from merging distinct free text
// (e.g. mL and ML). Sizes allow four UTF-8 bytes per input character.
type ItemInput struct {
	Name     foundation.Key `gorm:"size:512;not null" json:"name" swaggertype:"string" binding:"required" maxLength:"128"`
	Spec     foundation.Key `gorm:"size:512;not null" json:"spec" swaggertype:"string" binding:"required" maxLength:"128"`
	Unit     foundation.Key `gorm:"size:128;not null" json:"unit" swaggertype:"string" binding:"required" maxLength:"32"`
	Quantity int64          `gorm:"not null" json:"quantity" binding:"required" minimum:"1" maximum:"1000000"`
	Remark   string         `gorm:"size:512;not null" json:"remark" maxLength:"512"`
}

type Item struct {
	ID        uint64 `gorm:"primaryKey" json:"id"`
	RequestID uint64 `gorm:"not null;index" json:"-"`
	ItemInput `gorm:"embedded"`
	CreatedAt time.Time `gorm:"not null" json:"-"`
	UpdatedAt time.Time `gorm:"not null" json:"-"`
}

func (Item) TableName() string { return "t_purchase_request_item" }

type Summary struct {
	GroupID      uint64 `json:"group_id"`
	AssigneeID   uint64 `json:"assignee_id"`
	Name         string `json:"name"`
	Spec         string `json:"spec"`
	Unit         string `json:"unit"`
	Quantity     int64  `json:"quantity"`
	RequestCount int64  `json:"request_count"`
}

func Models() []any { return []any{&Request{}, &Item{}} }
