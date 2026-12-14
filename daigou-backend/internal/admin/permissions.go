package admin

import (
	"context"
	"errors"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
)

type Permission struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	Code      string    `gorm:"size:16;not null;uniqueIndex" json:"code"`
	Name      string    `gorm:"size:64;not null" json:"name"`
	AdminOnly bool      `gorm:"not null" json:"admin_only"`
	CreatedAt time.Time `json:"-"`
	UpdatedAt time.Time `json:"-"`
}

func (Permission) TableName() string { return "t_permission" }

type rolePermission struct {
	ID           uint64 `gorm:"primaryKey"`
	RoleID       uint64 `gorm:"not null;uniqueIndex:uk_role_permission"`
	PermissionID uint64 `gorm:"not null;uniqueIndex:uk_role_permission"`
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

func (rolePermission) TableName() string { return "t_role_permission" }

func operationsPermissions() []Permission {
	return []Permission{
		{Code: "A13", Name: "商品列表"},
		{Code: "A14", Name: "新建商品"},
		{Code: "A15", Name: "商品详情"},
		{Code: "A16", Name: "编辑商品"},
		{Code: "A17", Name: "商品上下架"},
		{Code: "A18", Name: "软删除商品"},
		{Code: "A19", Name: "查看规格组"},
		{Code: "A20", Name: "新增规格组"},
		{Code: "A21", Name: "修改规格组"},
		{Code: "A22", Name: "删除规格组"},
		{Code: "A23", Name: "新增规格值"},
		{Code: "A24", Name: "修改规格值"},
		{Code: "A25", Name: "删除规格值"},
		{Code: "A26", Name: "查看 SKU"},
		{Code: "A27", Name: "调整价格和可订量"},
		{Code: "A28", Name: "上传商品媒体"},
		{Code: "A29", Name: "删除未引用媒体"},
		{Code: "A30", Name: "编排商品媒体"},
		{Code: "A39", Name: "分类列表"},
		{Code: "A40", Name: "新增分类"},
		{Code: "A41", Name: "编辑分类"},
		{Code: "A42", Name: "删除分类"},
		{Code: "A43", Name: "标签列表"},
		{Code: "A44", Name: "新增标签"},
		{Code: "A45", Name: "编辑标签"},
		{Code: "A46", Name: "删除标签"},
		{Code: "A47", Name: "专区列表"},
		{Code: "A48", Name: "新增专区"},
		{Code: "A49", Name: "编辑专区"},
		{Code: "A50", Name: "删除专区"},
		{Code: "A67", Name: "用户列表"},
		{Code: "A68", Name: "用户详情"},
		{Code: "A69", Name: "调整团长身份"},
		{Code: "A76", Name: "轮播列表"},
		{Code: "A77", Name: "新增轮播"},
		{Code: "A78", Name: "编辑轮播"},
		{Code: "A79", Name: "撤下轮播"},
		{Code: "A80", Name: "公告列表"},
		{Code: "A81", Name: "新增公告"},
		{Code: "A82", Name: "编辑公告"},
		{Code: "A83", Name: "撤下公告"},
		{Code: "A84", Name: "自提点列表"},
		{Code: "A85", Name: "新建自提点"},
		{Code: "A86", Name: "编辑自提点"},
		{Code: "A87", Name: "删除自提点"},
		{Code: "A31", Name: "查询代购团"},
		{Code: "A32", Name: "后台开团"},
		{Code: "A33", Name: "查询团详情"},
		{Code: "A34", Name: "编辑代购团"},
		{Code: "A35", Name: "后台截单"},
		{Code: "A36", Name: "查询意向"},
		{Code: "A37", Name: "意向汇总"},
		{Code: "A38", Name: "处理意向"},
		{Code: "A51", Name: "查询订单"},
		{Code: "A52", Name: "订单详情"},
		{Code: "A53", Name: "订单备注"},
		{Code: "A54", Name: "导出订单"},
		{Code: "A56", Name: "退款列表"},
		{Code: "A57", Name: "平台退款"},
		{Code: "A61", Name: "主管核销"},
		{Code: "A62", Name: "核销异常"},
		{Code: "A63", Name: "到货批次"},
		{Code: "A64", Name: "登记到货"},
		{Code: "A65", Name: "到货明细"},
		{Code: "A66", Name: "履约核对"},
		{Code: "A75", Name: "经营看板"},
		{Code: "A115", Name: "采购清单"},
		{Code: "A116", Name: "采购版本"},
		{Code: "A117", Name: "缺货调整"},
		{Code: "A118", Name: "库存异常"},
		{Code: "A119", Name: "处理库存异常"},
		{Code: "A120", Name: "审核退款"},
		{Code: "A125", Name: "取消团"},
		{Code: "A70", Name: "模板列表"},
		{Code: "A71", Name: "登记模板"},
		{Code: "A72", Name: "修改模板"},
		{Code: "A73", Name: "发起推送"},
		{Code: "A74", Name: "推送明细"},
		{Code: "A88", Name: "查看系统参数"},
		{Code: "A89", Name: "发布系统参数"},
		{Code: "A90", Name: "满件规则列表"},
		{Code: "A91", Name: "新增满件规则"},
		{Code: "A92", Name: "修改满件规则"},
		{Code: "A93", Name: "停用满件规则"},
		{Code: "A94", Name: "券模板列表"},
		{Code: "A95", Name: "新增券"},
		{Code: "A96", Name: "修改券"},
		{Code: "A97", Name: "停止发券"},
		{Code: "A98", Name: "活动列表"},
		{Code: "A99", Name: "新增活动"},
		{Code: "A100", Name: "修改活动"},
		{Code: "A101", Name: "结束活动"},
		{Code: "A102", Name: "兑换品列表"},
		{Code: "A103", Name: "新增兑换品"},
		{Code: "A104", Name: "修改兑换品"},
		{Code: "A105", Name: "下架兑换品"},
		{Code: "A106", Name: "兑换记录"},
		{Code: "A107", Name: "FAQ 列表"},
		{Code: "A108", Name: "新增 FAQ"},
		{Code: "A109", Name: "编辑 FAQ"},
		{Code: "A110", Name: "删除 FAQ"},
		{Code: "A111", Name: "查看反馈"},
		{Code: "A112", Name: "处理反馈"},
		{Code: "A113", Name: "查看客服配置"},
		{Code: "A114", Name: "发布客服入口"},
		{Code: "A123", Name: "查询团长授权"},
		{Code: "A124", Name: "设置团长授权"},
	}
}

// SeedPermissions runs only during setup. Existing installations already
// have an admin role; never replace a custom role's grants during an upgrade.
func SeedPermissions(ctx context.Context, db *gorm.DB) error {
	catalog := []Permission{
		{Code: "A05", Name: "权限目录"},
		{Code: "A06", Name: "角色列表"},
		{Code: "A07", Name: "创建角色", AdminOnly: true},
		{Code: "A08", Name: "调整角色", AdminOnly: true},
		{Code: "A09", Name: "删除角色", AdminOnly: true},
		{Code: "A10", Name: "账号列表"},
		{Code: "A11", Name: "创建账号", AdminOnly: true},
		{Code: "A12", Name: "调整账号", AdminOnly: true},
		// Reserved for the finance and verification workstations in later stages.
		{Code: "A55", Name: "支付记录"},
		{Code: "A58", Name: "日结汇总"},
		{Code: "A121", Name: "对账差异"},
		{Code: "A122", Name: "复核差异"},
		{Code: "A59", Name: "核销记录"},
		{Code: "A60", Name: "扫码核销"},
		{Code: "A126", Name: "核销预览"},
	}
	catalog = append(catalog, operationsPermissions()...)
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "code"}},
			DoUpdates: clause.AssignmentColumns([]string{"name", "admin_only"}),
		}).Create(&catalog).Error; err != nil {
			return err
		}
		var root role
		if err := tx.Where(role{Code: "admin"}).Attrs(role{Name: "管理员"}).FirstOrCreate(&root).Error; err != nil {
			return err
		}
		var ids []uint64
		if err := tx.Model(&Permission{}).Pluck("id", &ids).Error; err != nil {
			return err
		}
		return grant(tx, root.ID, ids)
	})
}

// EnsurePermissions adds operations introduced by a later module and grants
// them only to the administrator role. Existing custom roles stay unchanged.
func EnsurePermissions(ctx context.Context, db *gorm.DB, extra []Permission) error {
	if len(extra) == 0 {
		return nil
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "code"}},
			DoUpdates: clause.AssignmentColumns([]string{"name", "admin_only"}),
		}).Create(&extra).Error; err != nil {
			return err
		}
		var root role
		if err := tx.Where(role{Code: "admin"}).Take(&root).Error; err != nil {
			return err
		}
		codes := make([]string, len(extra))
		for i, item := range extra {
			codes[i] = item.Code
		}
		var ids []uint64
		if err := tx.Model(&Permission{}).Where("code IN ?", codes).Pluck("id", &ids).Error; err != nil {
			return err
		}
		return grant(tx, root.ID, ids)
	})
}

func grant(tx *gorm.DB, roleID uint64, ids []uint64) error {
	if len(ids) == 0 {
		return nil
	}
	links := make([]rolePermission, len(ids))
	for i, id := range ids {
		links[i] = rolePermission{RoleID: roleID, PermissionID: id}
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&links).Error
}

func permissionsFor(db *gorm.DB, roleID uint64) *gorm.DB {
	return db.Model(&Permission{}).
		Joins("JOIN t_role_permission rp ON rp.permission_id = t_permission.id").
		Where("rp.role_id = ?", roleID)
}

func permissionCodes(db *gorm.DB, roleID uint64) ([]string, error) {
	codes := []string{}
	err := permissionsFor(db, roleID).Order("t_permission.code").Pluck("t_permission.code", &codes).Error
	return codes, err
}

func assignableIDs(tx *gorm.DB, codes []string) ([]uint64, error) {
	if codes == nil {
		return nil, errInput
	}
	var permissions []Permission
	if err := tx.Where("code IN ?", codes).Find(&permissions).Error; err != nil {
		return nil, err
	}
	if len(permissions) != len(codes) {
		return nil, errInput
	}
	ids := make([]uint64, len(permissions))
	for i, p := range permissions {
		if p.AdminOnly {
			return nil, errForbidden
		}
		ids[i] = p.ID
	}
	return ids, nil
}

// SeedTestAccounts is opt-in and only for a local SQLite installation.
// Never overwrite existing accounts or re-grant permissions on a second run.
func SeedTestAccounts(ctx context.Context, db *gorm.DB, password string) error {
	if db.Dialector.Name() != "sqlite" || strings.TrimSpace(password) == "" || len(password) > 72 {
		return errors.New("local test accounts require SQLite and a test password of 1–72 bytes")
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var root account
		if err := tx.Joins("JOIN t_role ON t_role.id = t_admin.role_id").
			Where("t_role.code = ? AND t_admin.enabled = ?", "admin", true).Take(&root).Error; err != nil {
			return errors.New("bootstrap an administrator before creating test accounts")
		}
		points, err := pickup.SeedLocalPoints(tx)
		if err != nil {
			return err
		}
		var operations []string
		for _, p := range operationsPermissions() {
			operations = append(operations, p.Code)
		}
		for _, spec := range []struct {
			code, name string
			codes      []string
		}{
			{"operations", "运营", operations},
			{"verifier", "核销员", []string{"A59", "A60", "A126"}},
			{"finance", "财务", []string{"A55", "A56", "A58", "A120", "A121", "A122"}},
		} {
			var existing account
			result := tx.Where("username = ?", "test_"+spec.code).Limit(1).Find(&existing)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 0 {
				continue
			}
			r := role{Code: "test_" + spec.code, Name: spec.name}
			if err := tx.Create(&r).Error; err != nil {
				return err
			}
			ids, err := assignableIDs(tx, spec.codes)
			if err != nil {
				return err
			}
			if err := grant(tx, r.ID, ids); err != nil {
				return err
			}
			hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
			if err != nil {
				return err
			}
			a := account{Username: r.Code, PasswordHash: string(hash), RoleID: r.ID, Enabled: true}
			if spec.code == "verifier" {
				if err := pickup.LockEnabled(tx, points[0].ID); err != nil {
					return err
				}
				a.PickupPointID, a.PointAssigned = points[0].ID, true
			}
			if err := tx.Create(&a).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
