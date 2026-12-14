// Package group owns leader grants, group configuration and the cutoff gate.
package group

import (
	"math"
	"time"
)

var beijing = time.FixedZone("CST", 8*60*60)

func validID(id uint64) bool { return id > 0 && id <= math.MaxInt64 }

type LeaderScope struct {
	ID            uint64     `gorm:"primaryKey" json:"id"`
	UserID        uint64     `gorm:"not null;uniqueIndex:uk_leader_pair" json:"user_id"`
	ProductID     uint64     `gorm:"not null;uniqueIndex:uk_leader_pair" json:"product_id"`
	PickupPointID uint64     `gorm:"not null;uniqueIndex:uk_leader_pair" json:"pickup_point_id"`
	GrantedBy     uint64     `gorm:"not null" json:"granted_by"`
	ExpiresAt     *time.Time `json:"expires_at"`
	Enabled       bool       `gorm:"not null" json:"enabled"`
	CreatedAt     time.Time  `json:"-"`
	UpdatedAt     time.Time  `json:"-"`
}

func (LeaderScope) TableName() string { return "t_leader_scope" }

type Group struct {
	ID                    uint64     `gorm:"primaryKey" json:"id"`
	LeaderID              uint64     `gorm:"not null;index" json:"leader_id"`
	ZoneID                uint64     `gorm:"not null;index" json:"zone_id"`
	Title                 string     `gorm:"size:128;not null" json:"title"`
	Status                string     `gorm:"size:16;not null;index:idx_group_due" json:"status" enums:"open,closed,ready,completed,cancelled"`
	Decision              string     `gorm:"size:16;not null" json:"decision" enums:"pending,success,review"`
	Version               uint64     `gorm:"not null" json:"version"`
	CutoffAt              time.Time  `gorm:"not null;index:idx_group_due" json:"cutoff_at"`
	CutoffReminderMinutes int        `gorm:"not null;default:0" json:"-"`
	ClosedAt              *time.Time `json:"closed_at"`
	MinQuantity           int64      `gorm:"not null" json:"min_quantity"`
	PickupStart           time.Time  `gorm:"not null" json:"pickup_start"`
	PickupEnd             time.Time  `gorm:"not null" json:"pickup_end"`
	PickupPointIDs        []uint64   `gorm:"column:pickup_point_ids;serializer:json;type:text;not null" json:"pickup_point_ids"`
	PickupNote            string     `gorm:"size:512;not null" json:"pickup_note"`
	TradeLocked           bool       `gorm:"not null;default:false" json:"-"`
	CreatedAt             time.Time  `gorm:"index;not null" json:"created_at"`
	UpdatedAt             time.Time  `json:"-"`
}

func (Group) TableName() string { return "t_group" }

func (g Group) present(now time.Time) Group {
	// The scheduler may lag. The effective state never reopens the gate.
	if g.Status == "open" && !now.Before(g.CutoffAt) {
		g.Status = "closed"
	}
	g.CutoffAt = g.CutoffAt.In(beijing)
	g.PickupStart = g.PickupStart.In(beijing)
	g.PickupEnd = g.PickupEnd.In(beijing)
	g.CreatedAt = g.CreatedAt.In(beijing)
	if g.ClosedAt != nil {
		t := g.ClosedAt.In(beijing)
		g.ClosedAt = &t
	}
	return g
}

type Item struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	GroupID     uint64    `gorm:"not null;uniqueIndex:uk_group_sku" json:"group_id"`
	ProductID   uint64    `gorm:"not null;index" json:"product_id"`
	SKUID       uint64    `gorm:"column:sku_id;not null;uniqueIndex:uk_group_sku" json:"sku_id"`
	PriceCents  int64     `gorm:"not null" json:"price_cents"`
	LimitQty    int64     `gorm:"not null" json:"limit_qty"`
	ReservedQty int64     `gorm:"not null;default:0" json:"reserved_qty"`
	SoldQty     int64     `gorm:"not null;default:0" json:"sold_qty"`
	CreatedAt   time.Time `json:"-"`
	UpdatedAt   time.Time `json:"-"`
}

func (Item) TableName() string { return "t_group_item" }

func Models() []any { return []any{&LeaderScope{}, &Group{}, &Item{}} }
