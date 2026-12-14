package group

import (
	"encoding/json"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
)

type ScopeInput struct {
	ProductID     uint64     `json:"product_id" binding:"required"`
	PickupPointID uint64     `json:"pickup_point_id" binding:"required"`
	ExpiresAt     *time.Time `json:"expires_at"`
}

type ScopeRequest struct {
	Scopes []ScopeInput `json:"scopes" binding:"required"`
}

type ScopeResult struct {
	UserID   uint64        `json:"user_id"`
	IsLeader bool          `json:"is_leader"`
	Scopes   []LeaderScope `json:"scopes"`
}

type pair struct{ product, point uint64 }

var readLock = clause.Locking{Strength: "SHARE"}
var writeLock = clause.Locking{Strength: "UPDATE"}

// Lock the parent even for an empty set: a concurrent replacement must never
// interleave with a second grant, a role change or a leader operation.
func scopeSet(tx *gorm.DB, id uint64, lock clause.Locking) (ScopeResult, error) {
	var u member.User
	if err := tx.Clauses(lock).Select("id", "is_leader").Take(&u, id).Error; err != nil {
		return ScopeResult{}, err
	}
	out := ScopeResult{UserID: id, IsLeader: u.IsLeader}
	err := tx.Clauses(lock).Where("user_id = ? AND enabled = ?", id, true).
		Order("product_id, pickup_point_id").Find(&out.Scopes).Error
	for i := range out.Scopes {
		if until := out.Scopes[i].ExpiresAt; until != nil {
			t := until.In(beijing)
			out.Scopes[i].ExpiresAt = &t
		}
	}
	return out, err
}

func (r ScopeResult) grants(now time.Time) map[pair]bool {
	active := make(map[pair]bool, len(r.Scopes))
	if r.IsLeader {
		for _, s := range r.Scopes {
			if s.ExpiresAt == nil || now.Before(*s.ExpiresAt) {
				active[pair{s.ProductID, s.PickupPointID}] = true
			}
		}
	}
	return active
}

// @Summary A123 查询团长身份和未撤销的商品点位授权（含过期）
// @Tags 后台代购团
// @Security AdminBearer
// @Produce json
// @Param id path int true "用户 ID"
// @Success 200 {object} catalog.Response{data=ScopeResult}
// @Failure 400,401,403,404,500 {object} catalog.Response
// @Router /admin/v1/users/{id}/leader-scope [get]
func getScope(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var out ScopeResult
	err = db.Transaction(func(tx *gorm.DB) error {
		var e error
		out, e = scopeSet(tx, id, readLock)
		return e
	})
	return out, err
}

// @Summary A124 全量替换精确商品和点位授权，空数组撤销全部
// @Tags 后台代购团
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "用户 ID"
// @Param body body ScopeRequest true "至多 200 对，可指定不含终点的 RFC3339 到期时间"
// @Success 200 {object} catalog.Response{data=ScopeResult}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/users/{id}/leader-scope [put]
func putScope(c *gin.Context, db *gorm.DB) (any, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	var req ScopeRequest
	if !request.Decode(c, &req) || req.Scopes == nil || len(req.Scopes) > 200 {
		return nil, catalog.ErrInvalid
	}
	adminID := c.GetUint64("admin_id")
	if adminID == 0 {
		return nil, endpoint.ErrForbidden
	}
	products, points := map[uint64]bool{}, map[uint64]bool{}
	seen := make(map[pair]bool)
	rows := make([]LeaderScope, 0, len(req.Scopes))
	for _, input := range req.Scopes {
		k := pair{input.ProductID, input.PickupPointID}
		if !validID(k.product) || !validID(k.point) || seen[k] {
			return nil, catalog.ErrInvalid
		}
		seen[k], products[k.product], points[k.point] = true, true, true
		if input.ExpiresAt != nil {
			t := input.ExpiresAt.UTC().Truncate(time.Millisecond)
			if !t.After(db.NowFunc()) || t.In(beijing).Year() > 9999 {
				return nil, catalog.ErrInvalid
			}
			input.ExpiresAt = &t
		}
		rows = append(rows, LeaderScope{UserID: id, ProductID: k.product, PickupPointID: k.point,
			GrantedBy: adminID, Enabled: true, ExpiresAt: input.ExpiresAt})
	}
	var after ScopeResult
	err = db.Transaction(func(tx *gorm.DB) error {
		before, err := scopeSet(tx, id, writeLock)
		if err != nil {
			return err
		}
		if len(rows) != 0 {
			if !before.IsLeader {
				return catalog.ErrConflict
			}
			if err := lockReferences(tx, keys(products), keys(points), 0); err != nil {
				return err
			}
		}
		if err := tx.Model(&LeaderScope{}).Where("user_id = ? AND enabled = ?", id, true).
			Update("enabled", false).Error; err != nil {
			return err
		}
		if len(rows) != 0 {
			upsert := clause.OnConflict{
				Columns:   []clause.Column{{Name: "user_id"}, {Name: "product_id"}, {Name: "pickup_point_id"}},
				DoUpdates: clause.AssignmentColumns([]string{"enabled", "granted_by", "expires_at", "updated_at"}),
			}
			if err := tx.Clauses(upsert).CreateInBatches(&rows, 100).Error; err != nil {
				return err
			}
		}
		after, err = scopeSet(tx, id, readLock)
		if err != nil {
			return err
		}
		oldJSON, err := json.Marshal(before)
		if err != nil {
			return err
		}
		newJSON, err := json.Marshal(after)
		if err != nil {
			return err
		}
		return catalog.Audit(c, tx, "leader_scope", id, "leader_scope.replace", string(oldJSON), string(newJSON))
	})
	return after, err
}
