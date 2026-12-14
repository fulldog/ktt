package intent

import (
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/member"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
)

type SubmitInput struct {
	GroupID uint64      `json:"group_id"`
	Items   []ItemInput `json:"items" binding:"required"`
}

type ProgressInput struct {
	Version uint64 `json:"version" binding:"required"`
	Status  string `json:"status" enums:"pending,processing,completed,rejected"`
	Reason  string `json:"reason" maxLength:"512"`
}

type AdminProgressInput struct {
	ProgressInput
	AssigneeID *uint64 `json:"assignee_id"`
}

func cleanKey(key *foundation.Key, limit int) bool {
	s := strings.TrimSpace(string(*key))
	*key = foundation.Key(s)
	return s != "" && utf8.RuneCountInString(s) <= limit
}

func (in SubmitInput) prepare(userID uint64) (Request, error) {
	if in.GroupID > math.MaxInt64 || len(in.Items) < 1 || len(in.Items) > 50 {
		return Request{}, catalog.ErrInvalid
	}
	r := Request{UserID: userID, GroupID: in.GroupID, Status: pending, Version: 1}
	for _, item := range in.Items {
		item.Remark = strings.TrimSpace(item.Remark)
		if !cleanKey(&item.Name, 128) || !cleanKey(&item.Spec, 128) || !cleanKey(&item.Unit, 32) ||
			item.Quantity < 1 || item.Quantity > 1000000 || utf8.RuneCountInString(item.Remark) > 512 {
			return Request{}, catalog.ErrInvalid
		}
		r.Items = append(r.Items, Item{ItemInput: item})
	}
	return r, nil
}

func (r Request) snapshot() string {
	return fmt.Sprintf("group=%d assignee=%d status=%s version=%d", r.GroupID, r.AssigneeID, r.Status, r.Version)
}

func (r Request) audit(c *gin.Context, tx *gorm.DB, before string) error {
	log := foundation.AuditLog{
		ObjectType: "purchase_request", ObjectID: r.ID, ActorType: r.HandlerType, ActorID: r.HandlerID,
		Action: "purchase_request.progress", BeforeSummary: before, AfterSummary: r.snapshot(),
		Reason: r.Reason, TraceID: c.Writer.Header().Get(response.TraceHeader),
	}
	if before == "" {
		log.ActorType, log.ActorID, log.Action = "user", r.UserID, "purchase_request.submit"
	}
	return tx.Create(&log).Error
}

// @Summary C23 提交意向及明细（不占库存）
// @Tags 小程序意向
// @Security UserBearer
// @Accept json
// @Produce json
// @Param body body SubmitInput true "1–50 行；无团时由运营分配"
// @Success 200 {object} catalog.Response{data=Request}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /api/v1/purchase-requests [post]
func submit(c *gin.Context, db *gorm.DB) (any, error) {
	uid := c.GetUint64("user_id")
	if uid == 0 {
		return nil, endpoint.ErrForbidden
	}
	var in SubmitInput
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	r, err := in.prepare(uid)
	if err != nil {
		return nil, err
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		var u member.User
		if err := tx.Clauses(readLock).Select("id", "blacklisted").Take(&u, uid).Error; err != nil {
			return err
		}
		if u.Blacklisted {
			return endpoint.ErrForbidden
		}
		if r.GroupID != 0 {
			var g group.Group
			if err := tx.Clauses(readLock).Select("id", "leader_id").Take(&g, r.GroupID).Error; err != nil {
				return err
			}
			if err := checkAssignee(tx, g.LeaderID, g.ID); err != nil {
				return err
			}
			r.AssigneeID = g.LeaderID
		}
		if err := tx.Omit("Items").Create(&r).Error; err != nil {
			return err
		}
		for i := range r.Items {
			r.Items[i].RequestID = r.ID
		}
		if err := tx.Create(&r.Items).Error; err != nil {
			return err
		}
		return r.audit(c, tx, "")
	})
	if err != nil {
		return nil, err
	}
	r.displayTimes()
	return r, nil
}

// @Summary C28 团长更新已分配意向的进度
// @Tags 小程序意向
// @Security UserBearer
// @Accept json
// @Produce json
// @Param id path int true "意向 ID"
// @Param body body ProgressInput true "需当前版本和目标状态；拒绝必填原因"
// @Success 200 {object} catalog.Response{data=Request}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /api/v1/purchase-requests/{id}/progress [patch]
func leaderProgress(c *gin.Context, db *gorm.DB) (any, error) {
	var in ProgressInput
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	return progress(c, db, "leader", c.GetUint64("user_id"), in, nil)
}

// @Summary A38 分配受理团长或更新意向进度
// @Tags 后台意向
// @Security AdminBearer
// @Accept json
// @Produce json
// @Param id path int true "意向 ID"
// @Param body body AdminProgressInput true "需当前版本；assignee_id 为 0 收回，省略不变；拒绝必填原因"
// @Success 200 {object} catalog.Response{data=Request}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/purchase-requests/{id}/progress [patch]
func adminProgress(c *gin.Context, db *gorm.DB) (any, error) {
	var in AdminProgressInput
	if !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	return progress(c, db, "admin", c.GetUint64("admin_id"), in.ProgressInput, in.AssigneeID)
}

func progress(c *gin.Context, db *gorm.DB, role string, actorID uint64, in ProgressInput, assignee *uint64) (any, error) {
	if actorID == 0 {
		return nil, endpoint.ErrForbidden
	}
	id, err := catalog.PathID(c)
	in.Reason = strings.TrimSpace(in.Reason)
	if err != nil || in.Version == 0 || in.Version >= math.MaxInt64 || utf8.RuneCountInString(in.Reason) > 512 ||
		(assignee != nil && *assignee > math.MaxInt64) || (assignee == nil && in.Status == "") ||
		(in.Status != "" && !validStatus(in.Status)) || (in.Status == rejected && in.Reason == "") {
		return nil, catalog.ErrInvalid
	}
	var r Request
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(writeLock).Take(&r, id).Error; err != nil {
			return err
		}
		if role == "leader" {
			if err := r.checkLeader(tx, actorID); err != nil {
				return err
			}
		}
		before := r.snapshot()
		if r.Version != in.Version || r.Status == completed || r.Status == rejected {
			return catalog.ErrConflict
		}
		if in.Status == "" {
			in.Status = r.Status
		}
		reassign := assignee != nil && *assignee != r.AssigneeID
		if (in.Status == r.Status && !reassign) || (in.Status == pending && r.Status != pending) {
			return catalog.ErrConflict
		}
		if assignee != nil {
			if *assignee != 0 {
				if err := checkAssignee(tx, *assignee, r.GroupID); err != nil {
					return err
				}
			}
			r.AssigneeID = *assignee
		}
		result := tx.Model(&Request{}).Where("id = ? AND version = ?", id, in.Version).
			Updates(map[string]any{
				"version": in.Version + 1, "status": in.Status, "assignee_id": r.AssigneeID,
				"handler_type": role, "handler_id": actorID, "handled_at": tx.NowFunc().UTC(), "reason": in.Reason,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return catalog.ErrConflict
		}
		if err := withItems(tx).Take(&r, id).Error; err != nil {
			return err
		}
		return r.audit(c, tx, before)
	})
	if err != nil {
		return nil, err
	}
	r.displayTimes()
	return r, nil
}
