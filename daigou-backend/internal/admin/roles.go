package admin

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type RoleRequest struct {
	Code        string   `json:"code" example:"support"`
	Name        string   `json:"name" binding:"required"`
	Permissions []string `json:"permissions" binding:"required" example:"A67,A68"`
}

type RoleView struct {
	ID uint64 `json:"id"`
	RoleRequest
}

var roleCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// @Summary A05 权限目录
// @Tags 后台权限
// @Security AdminBearer
// @Produce json
// @Success 200 {object} AuthResponse{data=[]Permission}
// @Failure 401,403,500 {object} AuthResponse
// @Router /admin/v1/permissions [get]
func listPermissions(_ *gin.Context, db *gorm.DB) (any, error) {
	var list []Permission
	err := db.Order("code").Find(&list).Error
	return list, err
}

// @Summary A06 角色列表及操作权限
// @Tags 后台权限
// @Security AdminBearer
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} AuthResponse{data=Page{list=[]RoleView}}
// @Failure 400,401,403,500 {object} AuthResponse
// @Router /admin/v1/roles [get]
func listRoles(c *gin.Context, db *gorm.DB) (any, error) {
	var rows []role
	page, err := paginate(c, db.Model(&role{}), &rows)
	if err != nil {
		return nil, err
	}
	list := make([]RoleView, len(rows))
	ids := make([]uint64, len(rows))
	byID := make(map[uint64]*RoleView, len(rows))
	for i, r := range rows {
		list[i] = RoleView{r.ID, RoleRequest{r.Code, r.Name, []string{}}}
		ids[i], byID[r.ID] = r.ID, &list[i]
	}
	var grants []struct {
		RoleID uint64
		Code   string
	}
	if err := db.Model(&rolePermission{}).Select("role_id, p.code").
		Joins("JOIN t_permission p ON p.id = t_role_permission.permission_id").
		Where("role_id IN ?", ids).Order("p.code").Scan(&grants).Error; err != nil {
		return nil, err
	}
	for _, g := range grants {
		r := byID[g.RoleID]
		r.Permissions = append(r.Permissions, g.Code)
	}
	page.List = list
	return page, nil
}

// @Summary A07 新建角色并分配权限
// @Tags 后台权限
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param body body RoleRequest true "code 必填，权限用接口编号，不能授予 admin_only 权限"
// @Success 200 {object} AuthResponse{data=RoleView}
// @Failure 400,401,403,409,500 {object} AuthResponse
// @Router /admin/v1/roles [post]
func createRole(c *gin.Context, db *gorm.DB) (any, error) {
	return saveRole(c, db, 0)
}

// @Summary A08 调整角色和权限
// @Tags 后台权限
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "角色 ID"
// @Param body body RoleRequest true "code 不可变，permissions 全量替换，空数组清空授权"
// @Success 200 {object} AuthResponse{data=RoleView}
// @Failure 400,401,403,404,409,500 {object} AuthResponse
// @Router /admin/v1/roles/{id} [put]
func editRole(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := pathID(c)
	if err != nil {
		return nil, err
	}
	return saveRole(c, db, id)
}

func saveRole(c *gin.Context, db *gorm.DB, id uint64) (any, error) {
	var req RoleRequest
	if !request.Decode(c, &req) {
		return nil, errInput
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || utf8.RuneCountInString(req.Name) > 64 ||
		(id == 0 && (!roleCode.MatchString(req.Code) || req.Code == "admin")) {
		return nil, errInput
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		ids, err := assignableIDs(tx, req.Permissions)
		if err != nil {
			return err
		}
		action, before := "role.create", ""
		if id == 0 {
			r := role{Code: req.Code, Name: req.Name}
			if err := tx.Create(&r).Error; err != nil {
				return err
			}
			id = r.ID
		} else {
			r, err := mutableRole(tx, id)
			if err != nil {
				return err
			}
			if req.Code != "" && req.Code != r.Code {
				return errInput
			}
			req.Code = r.Code
			old, err := permissionCodes(tx, id)
			if err != nil {
				return err
			}
			action, before = "role.update", r.Name+":"+strings.Join(old, ",")
			if err := tx.Model(&r).Update("name", req.Name).Error; err != nil {
				return err
			}
			if err := tx.Where("role_id = ?", id).Delete(&rolePermission{}).Error; err != nil {
				return err
			}
		}
		if err := grant(tx, id, ids); err != nil {
			return err
		}
		return audit(c, tx, "role", id, action, before, req.Name+":"+strings.Join(req.Permissions, ","))
	})
	return RoleView{id, req}, err
}

// @Summary A09 删除未用角色
// @Tags 后台权限
// @Security AdminBearer
// @Produce json
// @Param id path int true "角色 ID"
// @Success 200 {object} AuthResponse
// @Failure 400,401,403,404,409,500 {object} AuthResponse
// @Router /admin/v1/roles/{id} [delete]
func deleteRole(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := pathID(c)
	if err != nil {
		return nil, err
	}
	return nil, db.Transaction(func(tx *gorm.DB) error {
		r, err := mutableRole(tx, id)
		if err != nil {
			return err
		}
		var n int64
		if err := tx.Model(&account{}).Where("role_id = ?", id).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return errConflict
		}
		if err := tx.Where("role_id = ?", id).Delete(&rolePermission{}).Error; err != nil {
			return err
		}
		if err := tx.Delete(&r).Error; err != nil {
			return err
		}
		return audit(c, tx, "role", id, "role.delete", r.Code, "")
	})
}
