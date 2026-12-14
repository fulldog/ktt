package variant

import (
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type GroupRequest struct {
	Name string `json:"name" binding:"required" maxLength:"64" example:"颜色"`
}

type ValueRequest struct {
	Value string `json:"value" binding:"required" maxLength:"64" example:"红色"`
}

func decodeLabel(c *gin.Context, body any, label *string) bool {
	if !request.Decode(c, body) {
		return false
	}
	*label = strings.TrimSpace(*label)
	return *label != "" && utf8.RuneCountInString(*label) <= 64
}

func productID(c *gin.Context, db *gorm.DB) (uint64, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return 0, err
	}
	return id, db.Select("id").Take(&catalog.Product{}, id).Error
}

func editStructure(db *gorm.DB, id uint64, edit func(*gorm.DB) error) error {
	return db.Transaction(func(tx *gorm.DB) error {
		p, err := catalog.LockProduct(tx, id)
		if err != nil {
			return err
		}
		if p.Published {
			return catalog.ErrConflict
		}
		return edit(tx)
	})
}

// Resolve ownership outside the transaction so LockProduct is the first read
// inside it, including at MySQL REPEATABLE READ. Recheck the child afterwards.
func editGroup(db *gorm.DB, id uint64, edit func(*gorm.DB, SpecGroup) error) error {
	var owner SpecGroup
	if err := db.Select("product_id").Take(&owner, id).Error; err != nil {
		return err
	}
	return editStructure(db, owner.ProductID, func(tx *gorm.DB) error {
		var g SpecGroup
		if err := tx.Where("product_id = ?", owner.ProductID).Take(&g, id).Error; err != nil {
			return err
		}
		return edit(tx, g)
	})
}

func editValue(db *gorm.DB, id uint64, edit func(*gorm.DB, SpecGroup, SpecValue) error) error {
	var owner SpecValue
	if err := db.Select("spec_group_id").Take(&owner, id).Error; err != nil {
		return err
	}
	return editGroup(db, owner.SpecGroupID, func(tx *gorm.DB, g SpecGroup) error {
		var v SpecValue
		if err := tx.Where("spec_group_id = ?", g.ID).Take(&v, id).Error; err != nil {
			return err
		}
		return edit(tx, g, v)
	})
}

// @Summary A19 规格组及值
// @Tags 后台商品规格
// @Security AdminBearer
// @Produce json
// @Param id path int true "商品 ID"
// @Success 200 {object} catalog.Response{data=[]GroupView}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/products/{id}/spec-groups [get]
func ListGroups(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := productID(c, db)
	if err != nil {
		return nil, err
	}
	return Groups(db, id)
}

// @Summary A20 新增规格组
// @Tags 后台商品规格
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "商品 ID"
// @Param body body GroupRequest true "限下架商品，最多 4 组；新增维度前需清空可订和冻结量"
// @Success 200 {object} catalog.Response{data=SpecGroup}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/products/{id}/spec-groups [post]
func CreateGroup(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var req GroupRequest
	if !decodeLabel(c, &req, &req.Name) {
		return nil, catalog.ErrInvalid
	}
	g := SpecGroup{ProductID: id, Name: req.Name}
	err = editStructure(db, id, func(tx *gorm.DB) error {
		if err := tx.Create(&g).Error; err != nil {
			return err
		}
		if err := syncSKUs(tx, id); err != nil {
			return err
		}
		return catalog.Audit(c, tx, "spec_group", g.ID, "spec_group.create", "", g.Name)
	})
	return g, err
}

// @Summary A21 修改规格组
// @Tags 后台商品规格
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "规格组 ID"
// @Param body body GroupRequest true "规格组名称"
// @Success 200 {object} catalog.Response{data=SpecGroup}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/spec-groups/{id} [put]
func UpdateGroup(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var req GroupRequest
	if !decodeLabel(c, &req, &req.Name) {
		return nil, catalog.ErrInvalid
	}
	var result SpecGroup
	err = editGroup(db, id, func(tx *gorm.DB, g SpecGroup) error {
		before := g.Name
		if err := tx.Model(&g).Update("name", req.Name).Error; err != nil {
			return err
		}
		result = g
		return catalog.Audit(c, tx, "spec_group", id, "spec_group.update", before, g.Name)
	})
	return result, err
}

// @Summary A22 删除未引用的空规格组
// @Tags 后台商品规格
// @Security AdminBearer
// @Produce json
// @Param id path int true "规格组 ID"
// @Success 200 {object} catalog.Response{data=SpecGroup}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/spec-groups/{id} [delete]
func DeleteGroup(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var result SpecGroup
	err = editGroup(db, id, func(tx *gorm.DB, g SpecGroup) error {
		var count int64
		if err := tx.Model(&SpecValue{}).Where("spec_group_id = ?", id).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return catalog.ErrConflict
		}
		if err := tx.Delete(&g).Error; err != nil {
			return err
		}
		if err := syncSKUs(tx, g.ProductID); err != nil {
			return err
		}
		result = g
		return catalog.Audit(c, tx, "spec_group", id, "spec_group.delete", g.Name, "")
	})
	return result, err
}

// @Summary A23 新增规格值并生成完整组合
// @Tags 后台商品规格
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "规格组 ID"
// @Param body body ValueRequest true "每组最多 32 个值，非空组组合数最多 256"
// @Success 200 {object} catalog.Response{data=SpecValue}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/spec-groups/{id}/values [post]
func CreateValue(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var req ValueRequest
	if !decodeLabel(c, &req, &req.Value) {
		return nil, catalog.ErrInvalid
	}
	v := SpecValue{SpecGroupID: id, Value: req.Value}
	err = editGroup(db, id, func(tx *gorm.DB, g SpecGroup) error {
		if err := tx.Create(&v).Error; err != nil {
			return err
		}
		if err := syncSKUs(tx, g.ProductID); err != nil {
			return err
		}
		return catalog.Audit(c, tx, "spec_value", v.ID, "spec_value.create", "", v.Value)
	})
	return v, err
}

// @Summary A24 修改规格值
// @Tags 后台商品规格
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "规格值 ID"
// @Param body body ValueRequest true "规格值"
// @Success 200 {object} catalog.Response{data=SpecValue}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/spec-values/{id} [put]
func UpdateValue(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var req ValueRequest
	if !decodeLabel(c, &req, &req.Value) {
		return nil, catalog.ErrInvalid
	}
	var result SpecValue
	err = editValue(db, id, func(tx *gorm.DB, _ SpecGroup, v SpecValue) error {
		before := v.Value
		if err := tx.Model(&v).Update("value", req.Value).Error; err != nil {
			return err
		}
		result = v
		return catalog.Audit(c, tx, "spec_value", id, "spec_value.update", before, v.Value)
	})
	return result, err
}

// @Summary A25 删除未被当前或历史 SKU 引用的规格值
// @Tags 后台商品规格
// @Security AdminBearer
// @Produce json
// @Param id path int true "规格值 ID"
// @Success 200 {object} catalog.Response{data=SpecValue}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/spec-values/{id} [delete]
func DeleteValue(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var result SpecValue
	err = editValue(db, id, func(tx *gorm.DB, g SpecGroup, v SpecValue) error {
		var count int64
		if err := tx.Model(&SKU{}).Where("product_id = ? AND spec_key LIKE ?", g.ProductID,
			"%|"+keyPart(v)+"%").Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return catalog.ErrConflict
		}
		if err := tx.Delete(&v).Error; err != nil {
			return err
		}
		result = v
		return catalog.Audit(c, tx, "spec_value", id, "spec_value.delete", v.Value, "")
	})
	return result, err
}
