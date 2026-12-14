// Package pickup manages selectable pickup points and account assignments.
package pickup

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type Point struct {
	ID            uint64    `gorm:"primaryKey" json:"id"`
	Name          string    `gorm:"size:64;not null" json:"name"`
	Address       string    `gorm:"size:256;not null" json:"address"`
	Phone         string    `gorm:"size:32;not null" json:"phone"`
	BusinessHours string    `gorm:"size:128;not null" json:"business_hours"`
	Enabled       bool      `gorm:"not null" json:"enabled"`
	CreatedAt     time.Time `json:"-"`
	UpdatedAt     time.Time `json:"-"`
}

func (Point) TableName() string { return "t_pickup_point" }

type PointRequest struct {
	Name          string `json:"name" binding:"required" maxLength:"64"`
	Address       string `json:"address" binding:"required" maxLength:"256"`
	Phone         string `json:"phone" binding:"required" maxLength:"32"`
	BusinessHours string `json:"business_hours" binding:"required" maxLength:"128"`
	Enabled       *bool  `json:"enabled" binding:"required"`
}

var phoneFormat = regexp.MustCompile(`^\+?[0-9][0-9 ()-]*[0-9]$`)

func (r PointRequest) point() (Point, error) {
	p := Point{Name: strings.TrimSpace(r.Name), Address: strings.TrimSpace(r.Address),
		Phone: strings.TrimSpace(r.Phone), BusinessHours: strings.TrimSpace(r.BusinessHours)}
	if r.Enabled == nil || p.Name == "" || utf8.RuneCountInString(p.Name) > 64 ||
		p.Address == "" || utf8.RuneCountInString(p.Address) > 256 ||
		p.BusinessHours == "" || utf8.RuneCountInString(p.BusinessHours) > 128 ||
		len(p.Phone) > 32 || !phoneFormat.MatchString(p.Phone) {
		return Point{}, catalog.ErrInvalid
	}
	digits := 0
	for _, r := range p.Phone {
		if r >= '0' && r <= '9' {
			digits++
		}
	}
	if digits < 7 || digits > 20 {
		return Point{}, catalog.ErrInvalid
	}
	p.Enabled = *r.Enabled
	return p, nil
}

// LockEnabled serializes new assignments against removal and deactivation.
func LockEnabled(tx *gorm.DB, id uint64) error {
	var p Point
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Take(&p, id).Error; err != nil {
		return err
	}
	if !p.Enabled {
		return catalog.ErrConflict
	}
	return nil
}

// ActiveID resolves a current assignment without granting access to a
// disabled or removed point. An unassigned account has no point scope.
func ActiveID(db *gorm.DB, id uint64) (uint64, error) {
	if id == 0 {
		return 0, nil
	}
	var p Point
	err := db.Select("id").Where("enabled = ?", true).Take(&p, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	return p.ID, err
}

// @Summary A84 自提点列表（含停用）
// @Tags 后台自提点
// @Security AdminBearer
// @Produce json
// @Param page query int false "页码" default(1)
// @Param page_size query int false "每页最多 100 条" default(20)
// @Success 200 {object} catalog.Response{data=catalog.Page{list=[]Point}}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/pickup-points [get]
func List(c *gin.Context, db *gorm.DB) (any, error) {
	var rows []Point
	return catalog.Paginate(c, db.Model(&Point{}), &rows)
}

// PublicList is the unrestricted C38 directory. Group filtering belongs to
// group.PublicPoints; never broaden a group-specific request by accident.
func PublicList(c *gin.Context, db *gorm.DB) (any, error) {
	if _, supplied := c.GetQuery("group_id"); supplied {
		return nil, catalog.ErrInvalid
	}
	var rows []Point
	return catalog.Paginate(c, db.Model(&Point{}).Where("enabled = ?", true), &rows)
}

// @Summary C39 自提点地址、电话和营业时间
// @Tags 小程序自提点
// @Produce json
// @Param id path int true "自提点 ID"
// @Success 200 {object} catalog.Response{data=Point}
// @Failure 400,404,500 {object} catalog.Response
// @Router /api/v1/pickup-points/{id} [get]
func Detail(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var p Point
	err = db.Where("enabled = ?", true).Take(&p, id).Error
	return p, err
}

// @Summary A85 创建自提点
// @Tags 后台自提点
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param body body PointRequest true "点位资料和启用状态"
// @Success 200 {object} catalog.Response{data=Point}
// @Failure 400,401,403,500 {object} catalog.Response
// @Router /admin/v1/pickup-points [post]
func Create(c *gin.Context, db *gorm.DB) (any, error) {
	return save(c, db, 0)
}

// @Summary A86 编辑自提点及启停
// @Tags 后台自提点
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "自提点 ID"
// @Param body body PointRequest true "全量替换点位资料和启用状态"
// @Success 200 {object} catalog.Response{data=Point}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/pickup-points/{id} [put]
func Update(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	return save(c, db, id)
}

func (p Point) summary() string {
	if p.Enabled {
		return p.Name + ":enabled"
	}
	return p.Name + ":disabled"
}

func save(c *gin.Context, db *gorm.DB, id uint64) (any, error) {
	var req PointRequest
	if !request.Decode(c, &req) {
		return nil, catalog.ErrInvalid
	}
	p, err := req.point()
	if err != nil {
		return nil, err
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		action, before := "pickup.create", ""
		if id == 0 {
			if err := tx.Create(&p).Error; err != nil {
				return err
			}
		} else {
			var old Point
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&old, id).Error; err != nil {
				return err
			}
			action, before = "pickup.update", old.summary()
			p.ID = id
			if err := tx.Model(&old).Select("Name", "Address", "Phone", "BusinessHours", "Enabled").Updates(&p).Error; err != nil {
				return err
			}
		}
		return catalog.Audit(c, tx, "pickup_point", p.ID, action, before, p.summary())
	})
	return p, err
}

// @Summary A87 删除未使用的自提点
// @Description 账号绑定、团长授权、团配置或历史订单仍引用的点位只能停用，不可删除。
// @Tags 后台自提点
// @Security AdminBearer
// @Produce json
// @Param id path int true "自提点 ID"
// @Success 200 {object} catalog.Response
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/pickup-points/{id} [delete]
func Delete(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	return nil, db.Transaction(func(tx *gorm.DB) error {
		var p Point
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&p, id).Error; err != nil {
			return err
		}
		if err := requireUnused(tx, id); err != nil {
			return err
		}
		if err := tx.Delete(&p).Error; err != nil {
			return err
		}
		return catalog.Audit(c, tx, "pickup_point", id, "pickup.delete", p.summary(), "")
	})
}

// Acquire the point's write lock first: new assignments, grants and trades
// hold its shared lock. Historical references count regardless of status.
func requireUnused(tx *gorm.DB, id uint64) error {
	groups := tx.Table("t_group")
	if tx.Dialector.Name() == "sqlite" {
		groups = groups.Where("EXISTS (SELECT 1 FROM json_each(t_group.pickup_point_ids) WHERE value = ?)", id)
	} else {
		// JSON_CONTAINS expects a JSON number, not a quoted string or a
		// substring match (point 2 must not match point 12).
		groups = groups.Where("JSON_CONTAINS(pickup_point_ids, ?)", strconv.FormatUint(id, 10))
	}
	for _, q := range []*gorm.DB{
		tx.Table("t_admin").Where("point_assigned = ? AND pickup_point_id = ?", true, id),
		tx.Table("t_leader_scope").Where("pickup_point_id = ?", id),
		tx.Table("t_order").Where("pickup_point_id = ?", id),
		groups,
	} {
		var found int
		if err := q.Select("1").Limit(1).Scan(&found).Error; err != nil {
			return err
		}
		if found != 0 {
			return catalog.ErrConflict
		}
	}
	return nil
}
