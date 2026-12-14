package intent

import (
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
)

var readLock = clause.Locking{Strength: "SHARE"}
var writeLock = clause.Locking{Strength: "UPDATE"}

// A free-text request without a group has no SKU or pickup point. The admin's
// explicit assignment grants access only while the leader still has a live grant.
func activeLeader(tx *gorm.DB, userID uint64) error {
	var scope group.LeaderScope
	err := tx.Where("user_id = ? AND enabled = ?", userID, true).
		Where("expires_at IS NULL OR expires_at > ?", tx.NowFunc().UTC()).
		Order("product_id, pickup_point_id").Take(&scope).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return endpoint.ErrForbidden
	}
	if err != nil {
		return err
	}
	return group.CheckLeader(tx, userID, scope.ProductID, scope.PickupPointID)
}

func checkAssignee(tx *gorm.DB, userID, groupID uint64) error {
	if groupID == 0 {
		return activeLeader(tx, userID)
	}
	return group.CheckLeaderGroup(tx, userID, groupID, 0)
}

func (r Request) checkLeader(tx *gorm.DB, userID uint64) error {
	if userID == 0 || userID != r.AssigneeID {
		return endpoint.ErrForbidden
	}
	return checkAssignee(tx, userID, r.GroupID)
}

// Authorize distinct candidate groups before counting, paging or aggregating.
// A transfer or partial revocation must not hide other still-authorized groups.
func leaderQuery(tx, q *gorm.DB, userID uint64) (*gorm.DB, error) {
	if err := activeLeader(tx, userID); err != nil {
		return nil, err
	}
	q = q.Where("assignee_id = ?", userID)
	var ids []uint64
	if err := q.Session(&gorm.Session{}).Distinct("group_id").Order("group_id").Pluck("group_id", &ids).Error; err != nil {
		return nil, err
	}
	allowed := make([]uint64, 0, len(ids))
	for _, id := range ids {
		if id != 0 {
			err := group.CheckLeaderGroup(tx, userID, id, 0)
			if errors.Is(err, endpoint.ErrForbidden) || errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
		}
		allowed = append(allowed, id)
	}
	return q.Where("group_id IN ?", allowed), nil
}
