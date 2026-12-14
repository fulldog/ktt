package variant

import (
	"fmt"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type SKURequest struct {
	Version    uint64 `json:"version" binding:"required" minimum:"1" example:"1"`
	PriceCents *int64 `json:"price_cents" minimum:"1" example:"1290"`
	Available  *int64 `json:"available" minimum:"0" example:"10"`
}

// @Summary A26 当前完整规格组合的 SKU
// @Tags 后台商品规格
// @Security AdminBearer
// @Produce json
// @Param id path int true "商品 ID"
// @Success 200 {object} catalog.Response{data=[]SKUView}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/products/{id}/skus [get]
func ListSKUs(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := productID(c, db)
	if err != nil {
		return nil, err
	}
	return SKUs(db, id)
}

// @Summary A27 调价或调整可订量并记流水
// @Tags 后台商品规格
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "SKU ID"
// @Param body body SKURequest true "必传当前 version；单价（整数分）与可订量（绝对值）至少传一项，允许上架后调整"
// @Success 200 {object} catalog.Response{data=SKUView}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/skus/{id} [put]
func UpdateSKU(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var req SKURequest
	if !request.Decode(c, &req) || req.Version == 0 ||
		(req.PriceCents == nil && req.Available == nil) ||
		(req.PriceCents != nil && *req.PriceCents <= 0) ||
		(req.Available != nil && *req.Available < 0) {
		return nil, catalog.ErrInvalid
	}
	var owner SKU
	if err := db.Select("product_id").Take(&owner, id).Error; err != nil {
		return nil, err
	}
	var result SKUView
	err = db.Transaction(func(tx *gorm.DB) error {
		if _, err := catalog.LockProduct(tx, owner.ProductID); err != nil {
			return err
		}
		var row SKU
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("product_id = ?", owner.ProductID).Take(&row, id).Error; err != nil {
			return err
		}
		if !row.Active || row.Version != req.Version {
			return catalog.ErrConflict
		}
		result = row.SKUView
		result.Version++
		if req.PriceCents != nil {
			result.PriceCents = *req.PriceCents
		}
		if req.Available != nil {
			result.Available = *req.Available
		}
		update := tx.Model(&SKU{}).Where("id = ? AND version = ? AND active = ?", id, req.Version, true).
			Updates(map[string]any{
				"price_cents": result.PriceCents, "available": result.Available, "version": result.Version,
			})
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected != 1 {
			return catalog.ErrConflict
		}
		event := StockLedger{
			SKUID: id, EventNo: fmt.Sprintf("sku-adjust:%d:%d", id, result.Version),
			Kind: "adjust", Source: "admin", SourceID: c.GetUint64("admin_id"),
			DeltaAvailable: result.Available - row.Available, AvailableAfter: result.Available,
			FrozenAfter: row.Frozen, PriceCentsAfter: result.PriceCents,
		}
		if err := tx.Create(&event).Error; err != nil {
			return err
		}
		return catalog.Audit(c, tx, "sku", id, "sku.update", summary(row.SKUView), summary(result))
	})
	return result, err
}

func summary(s SKUView) string {
	return fmt.Sprintf("version=%d price_cents=%d available=%d", s.Version, s.PriceCents, s.Available)
}
