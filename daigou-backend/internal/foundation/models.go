// Package foundation provides the V3 shared tables, transactional idempotency and demo outbox.
package foundation

import (
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func Models() []any {
	return []any{&AuditLog{}, &Idempotency{}, &LocalMessage{}, &SystemConfig{}}
}

// Key preserves byte-for-byte identity regardless of the MySQL default collation.
type Key string

func (Key) GormDBDataType(db *gorm.DB, field *schema.Field) string {
	if db.Dialector.Name() == "mysql" {
		return fmt.Sprintf("varbinary(%d)", field.Size)
	}
	return "text"
}

type AuditLog struct {
	ID            uint64    `gorm:"primaryKey"`
	ActorType     string    `gorm:"size:32;not null"`
	ActorID       uint64    `gorm:"not null"`
	ObjectType    string    `gorm:"size:64;not null;index:idx_audit_object"`
	ObjectID      uint64    `gorm:"not null;index:idx_audit_object"`
	Action        string    `gorm:"size:64;not null"`
	BeforeSummary string    `gorm:"type:text"`
	AfterSummary  string    `gorm:"type:text"`
	Reason        string    `gorm:"size:512"`
	TraceID       string    `gorm:"size:64;not null"`
	CreatedAt     time.Time `gorm:"not null;index:idx_audit_object"`
	UpdatedAt     time.Time `gorm:"not null"`
}

func (AuditLog) TableName() string { return "t_audit_log" }

type Idempotency struct {
	ID         uint64 `gorm:"primaryKey"`
	ActorType  Key    `gorm:"size:32;not null;uniqueIndex:uk_idempotency_request"`
	ActorID    uint64 `gorm:"not null;uniqueIndex:uk_idempotency_request"`
	Operation  Key    `gorm:"size:64;not null;uniqueIndex:uk_idempotency_request"`
	RequestKey Key    `gorm:"size:128;not null;uniqueIndex:uk_idempotency_request"`
	Digest     string `gorm:"size:64;not null"`
	Status     string `gorm:"size:16;not null"`
	ResultRef  string `gorm:"size:255"`
	ExpiresAt  *time.Time
	CreatedAt  time.Time `gorm:"not null"`
	UpdatedAt  time.Time `gorm:"not null"`
}

func (Idempotency) TableName() string { return "t_idempotency" }

type LocalMessage struct {
	ID          uint64 `gorm:"primaryKey"`
	EventKey    Key    `gorm:"size:128;not null;uniqueIndex:uk_message_event"`
	EventType   Key    `gorm:"size:32;not null"`
	RecipientID uint64
	Template    string `gorm:"size:128"`
	BusinessRef string `gorm:"size:255"`
	Payload     []byte
	Attempts    uint      `gorm:"not null"`
	Status      string    `gorm:"size:16;not null;index:idx_message_due"`
	NextRunAt   time.Time `gorm:"not null;index:idx_message_due"`
	LastError   string    `gorm:"type:text"`
	CreatedAt   time.Time `gorm:"not null"`
	UpdatedAt   time.Time `gorm:"not null"`
}

func (LocalMessage) TableName() string { return "t_local_message" }

type SystemConfig struct {
	ID           uint64    `gorm:"primaryKey"`
	ConfigKey    Key       `gorm:"size:128;not null;uniqueIndex:uk_config_version"`
	Version      uint64    `gorm:"not null;uniqueIndex:uk_config_version"`
	EffectiveAt  time.Time `gorm:"not null"`
	Parameters   string    `gorm:"type:json;not null"`
	ServiceEntry string    `gorm:"size:512"`
	ApproverID   uint64    `gorm:"not null"`
	CreatedAt    time.Time `gorm:"not null"`
	UpdatedAt    time.Time `gorm:"not null"`
}

func (SystemConfig) TableName() string { return "t_system_config" }
