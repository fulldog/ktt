// Package variant owns product specifications, SKU combinations and stock adjustments.
package variant

import (
	"time"

	"gorm.io/gorm"
)

type SpecGroup struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	ProductID uint64    `gorm:"not null;uniqueIndex:uk_spec_group_name" json:"product_id"`
	Name      string    `gorm:"size:64;not null;uniqueIndex:uk_spec_group_name" json:"name"`
	CreatedAt time.Time `json:"-"`
	UpdatedAt time.Time `json:"-"`
}

func (SpecGroup) TableName() string { return "t_spec_group" }

type SpecValue struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	SpecGroupID uint64    `gorm:"not null;uniqueIndex:uk_spec_value" json:"spec_group_id"`
	Value       string    `gorm:"size:64;not null;uniqueIndex:uk_spec_value" json:"value"`
	CreatedAt   time.Time `json:"-"`
	UpdatedAt   time.Time `json:"-"`
}

func (SpecValue) TableName() string { return "t_spec_value" }

type GroupView struct {
	SpecGroup
	Values []SpecValue `json:"values"`
}

type SKUView struct {
	ID         uint64 `gorm:"primaryKey" json:"id"`
	ProductID  uint64 `gorm:"not null;uniqueIndex:uk_sku_spec" json:"product_id"`
	SpecKey    string `gorm:"size:176;not null;uniqueIndex:uk_sku_spec" json:"spec_key" example:"|1:2|3:4|"`
	PriceCents int64  `gorm:"not null" json:"price_cents"`
	Available  int64  `gorm:"not null" json:"available"`
	Version    uint64 `gorm:"not null" json:"version"`
}

type SKU struct {
	SKUView   `gorm:"embedded"`
	Frozen    int64 `gorm:"not null"`
	Active    bool  `gorm:"not null"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (SKU) TableName() string { return "t_sku" }

type StockLedger struct {
	ID              uint64 `gorm:"primaryKey"`
	SKUID           uint64 `gorm:"column:sku_id;not null;uniqueIndex:uk_stock_event"`
	EventNo         string `gorm:"size:128;not null;uniqueIndex:uk_stock_event"`
	Kind            string `gorm:"size:32;not null"`
	Source          string `gorm:"size:32;not null"`
	SourceID        uint64 `gorm:"not null"`
	DeltaAvailable  int64  `gorm:"not null"`
	DeltaFrozen     int64  `gorm:"not null"`
	AvailableAfter  int64  `gorm:"not null"`
	FrozenAfter     int64  `gorm:"not null"`
	PriceCentsAfter int64  `gorm:"not null"`
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

func (StockLedger) TableName() string { return "t_stock_ledger" }

func Models() []any {
	return []any{&SpecGroup{}, &SpecValue{}, &SKU{}, &StockLedger{}}
}

// Groups returns groups and values in stable ID order, including empty groups.
func Groups(db *gorm.DB, productID uint64) ([]GroupView, error) {
	var groups []SpecGroup
	if err := db.Where("product_id = ?", productID).Order("id").Find(&groups).Error; err != nil {
		return nil, err
	}
	views := make([]GroupView, len(groups))
	if len(groups) == 0 {
		return views, nil
	}
	ids := make([]uint64, len(groups))
	byID := make(map[uint64]*GroupView, len(groups))
	for i, g := range groups {
		views[i] = GroupView{SpecGroup: g, Values: []SpecValue{}}
		ids[i], byID[g.ID] = g.ID, &views[i]
	}
	var values []SpecValue
	if err := db.Where("spec_group_id IN ?", ids).Order("id").Find(&values).Error; err != nil {
		return nil, err
	}
	for _, v := range values {
		g := byID[v.SpecGroupID]
		g.Values = append(g.Values, v)
	}
	return views, nil
}

// SKUs reads only complete, current combinations. No generation on GET.
func SKUs(db *gorm.DB, productID uint64) ([]SKUView, error) {
	var rows []SKUView
	err := db.Model(&SKU{}).Where("product_id = ? AND active = ?", productID, true).
		Order("id").Find(&rows).Error
	return rows, err
}
