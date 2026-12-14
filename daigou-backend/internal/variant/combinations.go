package variant

import (
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
)

const (
	maxGroups = 4 // key length <= 1 + 4*(20 + 1 + 20 + 1) bytes
	maxValues = 32
	maxSKUs   = 256
)

// IDs never move between groups. Delimit both ends so reference checks cannot
// confuse e.g. value 1 with 11, and renaming a label never changes a SKU.
func keyPart(v SpecValue) string {
	return fmt.Sprintf("%d:%d|", v.SpecGroupID, v.ID)
}

func combinations(groups []GroupView) ([]string, error) {
	if len(groups) > maxGroups {
		return nil, catalog.ErrConflict
	}
	complete := len(groups) > 0
	count := 1
	for _, g := range groups {
		n := len(g.Values)
		if n == 0 {
			complete = false
			continue
		}
		if n > maxValues || count*n > maxSKUs {
			return nil, catalog.ErrConflict
		}
		count *= n
	}
	if !complete {
		return nil, nil
	}
	keys := []string{"|"}
	for _, g := range groups {
		next := make([]string, 0, len(keys)*len(g.Values))
		for _, prefix := range keys {
			for _, v := range g.Values {
				next = append(next, prefix+keyPart(v))
			}
		}
		keys = next
	}
	return keys, nil
}

// syncSKUs runs under the product lock. Retired SKUs keep their identity,
// price and ledger; removing an empty dimension may make them current again.
func syncSKUs(tx *gorm.DB, productID uint64) error {
	groups, err := Groups(tx, productID)
	if err != nil {
		return err
	}
	keys, err := combinations(groups)
	if err != nil {
		return err
	}
	var rows []SKU
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("product_id = ?", productID).
		Order("id").Find(&rows).Error; err != nil {
		return err
	}
	existing := make(map[string]SKU, len(rows))
	for _, row := range rows {
		existing[row.SpecKey] = row
	}
	var create []SKU
	var restore, retire []uint64
	for _, key := range keys {
		row, ok := existing[key]
		if !ok {
			create = append(create, SKU{
				SKUView: SKUView{ProductID: productID, SpecKey: key, Version: 1}, Active: true,
			})
		} else if !row.Active {
			restore = append(restore, row.ID)
		}
		delete(existing, key)
	}
	for _, row := range existing {
		if row.Active {
			if row.Available != 0 || row.Frozen != 0 {
				return catalog.ErrConflict
			}
			retire = append(retire, row.ID)
		}
	}
	if len(retire) > 0 {
		if err := tx.Model(&SKU{}).Where("id IN ?", retire).Update("active", false).Error; err != nil {
			return err
		}
	}
	if len(restore) > 0 {
		if err := tx.Model(&SKU{}).Where("id IN ?", restore).Update("active", true).Error; err != nil {
			return err
		}
	}
	if len(create) > 0 {
		return tx.CreateInBatches(&create, 50).Error
	}
	return nil
}
