package fulfillment

import (
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
)

type actorScope struct {
	AdminID   uint64
	AllPoints bool
	PointID   uint64
}

// adminScope mirrors trade's access rule: root admin and roles ending with
// "finance" may span all points; every other account must have an explicit
// assigned pickup point.
func adminScope(c *gin.Context, db *gorm.DB) (actorScope, error) {
	aid := c.GetUint64("admin_id")
	if !validID(aid) {
		return actorScope{}, endpoint.ErrForbidden
	}
	var a struct {
		RoleCode      string
		PointAssigned bool
		PickupPointID uint64
	}
	err := db.Table("t_admin a").
		Select("r.code AS role_code, a.point_assigned, a.pickup_point_id").
		Joins("JOIN t_role r ON a.role_id = r.id").
		Where("a.id = ? AND a.enabled = ?", aid, true).
		Take(&a).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return actorScope{}, endpoint.ErrForbidden
		}
		return actorScope{}, err
	}
	if a.RoleCode == "admin" || strings.HasSuffix(a.RoleCode, "finance") {
		return actorScope{AdminID: aid, AllPoints: true}, nil
	}
	if !a.PointAssigned || a.PickupPointID == 0 {
		return actorScope{}, endpoint.ErrForbidden
	}
	return actorScope{AdminID: aid, AllPoints: false, PointID: a.PickupPointID}, nil
}

func (s actorScope) allowPoint(pointID uint64) error {
	if s.AllPoints {
		return nil
	}
	if pointID == 0 || pointID != s.PointID {
		return endpoint.ErrForbidden
	}
	return nil
}

func (s actorScope) apply(q *gorm.DB) *gorm.DB {
	if s.AllPoints {
		return q
	}
	return q.Where("pickup_point_id = ?", s.PointID)
}

func filterIDs(c *gin.Context, q *gorm.DB, names ...string) (*gorm.DB, error) {
	for _, name := range names {
		if raw, ok := c.GetQuery(name); ok {
			id, err := strconv.ParseUint(raw, 10, 63)
			if err != nil || id == 0 {
				return nil, catalog.ErrInvalid
			}
			q = q.Where(map[string]any{name: id})
		}
	}
	return q, nil
}

func window(c *gin.Context, q *gorm.DB, column string) (*gorm.DB, error) {
	var from time.Time
	for _, key := range []string{"from", "to"} {
		if raw, ok := c.GetQuery(key); ok {
			t, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return nil, catalog.ErrInvalid
			}
			if key == "from" {
				from = t
				q = q.Where(column+" >= ?", t.UTC())
			} else {
				if !from.Before(t) {
					return nil, catalog.ErrInvalid
				}
				q = q.Where(column+" < ?", t.UTC())
			}
		}
	}
	return q, nil
}

func auditLeader(c *gin.Context, tx *gorm.DB, object string, id uint64, action, before, after, reason string) error {
	return tx.Create(&foundation.AuditLog{
		ActorType:     "leader",
		ActorID:       c.GetUint64("user_id"),
		ObjectType:    object,
		ObjectID:      id,
		Action:        action,
		BeforeSummary: before,
		AfterSummary:  after,
		Reason:        reason,
		TraceID:       c.Writer.Header().Get(response.TraceHeader),
	}).Error
}

func idempotencyKey(c *gin.Context) (string, error) {
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if key == "" {
		return "", nil
	}
	if len(key) > 128 {
		return "", catalog.ErrInvalid
	}
	return key, nil
}
