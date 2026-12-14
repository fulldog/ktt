package admin

import (
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/pickup"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type AccountView struct {
	ID            uint64 `json:"id"`
	Username      string `json:"username"`
	RoleID        uint64 `json:"role_id"`
	PickupPointID uint64 `json:"pickup_point_id"`
	Enabled       bool   `json:"enabled"`
}

type Assignment struct {
	RoleID        uint64 `json:"role_id" binding:"required"`
	PickupPointID uint64 `json:"pickup_point_id" binding:"required"`
	Enabled       *bool  `json:"enabled"`
}

type AccountRequest struct {
	Username string `json:"username" binding:"required"`
	Password string `json:"password" binding:"required" format:"password"`
	Assignment
}

func (a account) view() AccountView {
	return AccountView{a.ID, a.Username, a.RoleID, a.assignedPoint(), a.Enabled}
}

func (a account) assignedPoint() uint64 {
	if !a.PointAssigned {
		return 0
	}
	return a.PickupPointID
}

func (a account) summary() string {
	return fmt.Sprintf("role=%d,point=%d,enabled=%t", a.RoleID, a.assignedPoint(), a.Enabled)
}

func (a Assignment) valid() bool {
	return a.RoleID > 0 && a.RoleID <= math.MaxInt64 && a.PickupPointID > 0 && a.PickupPointID <= math.MaxInt64
}

// @Summary A10 后台账号列表
// @Tags 后台权限
// @Security AdminBearer
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页条数，最多 100" default(20)
// @Success 200 {object} AuthResponse{data=Page{list=[]AccountView}}
// @Failure 400,401,403,500 {object} AuthResponse
// @Router /admin/v1/admins [get]
func listAccounts(c *gin.Context, db *gorm.DB) (any, error) {
	var rows []account
	page, err := paginate(c, db.Model(&account{}).Omit("PasswordHash", "SessionVersion"), &rows)
	if err != nil {
		return nil, err
	}
	list := make([]AccountView, len(rows))
	for i, row := range rows {
		list[i] = row.view()
	}
	page.List = list
	return page, nil
}

// @Summary A11 新建后台账号
// @Tags 后台权限
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param body body AccountRequest true "非管理员角色，须绑定启用中的自提点，enabled 默认 true"
// @Success 200 {object} AuthResponse{data=AccountView}
// @Failure 400,401,403,404,409,500 {object} AuthResponse
// @Router /admin/v1/admins [post]
func createAccount(c *gin.Context, db *gorm.DB) (any, error) {
	var req AccountRequest
	if !request.Decode(c, &req) || !req.valid() {
		return nil, errInput
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || utf8.RuneCountInString(req.Username) > 64 ||
		strings.TrimSpace(req.Password) == "" || len(req.Password) > 72 {
		return nil, errInput
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	a := account{
		Username: req.Username, PasswordHash: string(hash), RoleID: req.RoleID,
		PickupPointID: req.PickupPointID, PointAssigned: true, Enabled: req.Enabled == nil || *req.Enabled,
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		if _, err := mutableRole(tx, a.RoleID); err != nil {
			return err
		}
		if err := pickup.LockEnabled(tx, a.PickupPointID); err != nil {
			return err
		}
		if err := tx.Create(&a).Error; err != nil {
			return err
		}
		return audit(c, tx, "admin", a.ID, "admin.create", "", a.summary())
	})
	return a.view(), err
}

// @Summary A12 修改账号角色、点位与启停
// @Tags 后台权限
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "账号 ID"
// @Param body body Assignment true "三项必填，发生变更时原会话失效"
// @Success 200 {object} AuthResponse{data=AccountView}
// @Failure 400,401,403,404,409,500 {object} AuthResponse
// @Router /admin/v1/admins/{id} [put]
func editAccount(c *gin.Context, db *gorm.DB) (any, error) {
	var req Assignment
	id, err := pathID(c)
	if err != nil || !request.Decode(c, &req) || !req.valid() || req.Enabled == nil {
		return nil, errInput
	}
	if id == c.GetUint64("admin_id") {
		return nil, errConflict
	}
	var a account
	err = db.Transaction(func(tx *gorm.DB) error {
		if _, err := mutableRole(tx, req.RoleID); err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Omit("PasswordHash").Take(&a, id).Error; err != nil {
			return err
		}
		// Disabling an existing account must still work after its point closes.
		if *req.Enabled || a.assignedPoint() != req.PickupPointID {
			if err := pickup.LockEnabled(tx, req.PickupPointID); err != nil {
				return err
			}
		}
		if a.RoleID == req.RoleID && a.assignedPoint() == req.PickupPointID && a.Enabled == *req.Enabled {
			return nil
		}
		before := a.summary()
		a.RoleID, a.PickupPointID, a.Enabled = req.RoleID, req.PickupPointID, *req.Enabled
		a.PointAssigned = true
		a.SessionVersion++
		if err := tx.Model(&a).Select("RoleID", "PickupPointID", "PointAssigned", "Enabled", "SessionVersion").Updates(&a).Error; err != nil {
			return err
		}
		return audit(c, tx, "admin", id, "admin.update", before, a.summary())
	})
	return a.view(), err
}
