package refund

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/trade"
)

type CancelGroupRequest struct {
	Version uint64 `json:"version"`
	Reason  string `json:"reason"`
}

type PendingRefundOrder struct {
	OrderID        uint64 `json:"order_id"`
	OrderNo        string `json:"order_no"`
	UserID         uint64 `json:"user_id"`
	PickupPointID  uint64 `json:"pickup_point_id"`
	Status         string `json:"status"`
	RefundStatus   string `json:"refund_status"`
	PaidCents      int64  `json:"paid_cents"`
	RefundedCents  int64  `json:"refunded_cents"`
	RefundingCents int64  `json:"refunding_cents"`
	RemainingCents int64  `json:"remaining_cents"`
}

type CancelGroupResult struct {
	Group               group.Group          `json:"group"`
	PendingRefundOrders []PendingRefundOrder `json:"pending_refund_orders"`
}

// @Summary A125 主管确认取消团，冻结履约并列出待退订单（不批量自动退款）
// @Tags 后台退款
// @Security AdminBearer
// @Accept json
// @Param id path int true "团 ID"
// @Param body body CancelGroupRequest false "可选版本与取消原因"
// @Success 200 {object} catalog.Response{data=CancelGroupResult}
// @Failure 400,401,403,404,409,500 {object} catalog.Response
// @Router /admin/v1/groups/{id}/cancel [post]
func cancelGroup(c *gin.Context, db *gorm.DB) (any, error) {
	groupID, err := catalog.PathID(c)
	if err != nil {
		return nil, err
	}
	adm, err := loadAdmin(c, db)
	if err != nil {
		return nil, err
	}
	var in CancelGroupRequest
	if c.Request.ContentLength != 0 && !request.Decode(c, &in) {
		return nil, catalog.ErrInvalid
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if utf8.RuneCountInString(in.Reason) > 256 {
		return nil, catalog.ErrInvalid
	}

	var result CancelGroupResult
	tr := traceID(c)
	err = db.Transaction(func(tx *gorm.DB) error {
		var g group.Group
		if err := tx.Clauses(writeLock).Take(&g, groupID).Error; err != nil {
			return err
		}
		if !adm.crossPoint() {
			if len(g.PickupPointIDs) != 1 || g.PickupPointIDs[0] != adm.PickupPointID {
				return endpoint.ErrForbidden
			}
		}
		if in.Version != 0 && g.Version != in.Version {
			return catalog.ErrConflict
		}
		if g.Status == "completed" {
			return catalog.ErrConflict
		}

		// Lock all orders of this group in ascending ID order.
		var orders []trade.Order
		if err := tx.Clauses(writeLock).Where("group_id = ?", g.ID).Order("id").Find(&orders).Error; err != nil {
			return err
		}

		if g.Status != "cancelled" {
			for _, o := range orders {
				if o.Status == trade.Pending || o.Status == trade.Completed {
					return catalog.ErrConflict
				}
			}
			var deliveredCount int64
			if err := tx.Clauses(readLock).Table("t_order_item AS i").
				Joins("JOIN t_order o ON o.id = i.order_id").
				Where("o.group_id = ? AND i.delivered_qty > 0", g.ID).
				Count(&deliveredCount).Error; err != nil {
				return err
			}
			if deliveredCount > 0 {
				return catalog.ErrConflict
			}

			now := tx.NowFunc().UTC().Truncate(time.Millisecond)
			before := fmt.Sprintf("status=%s decision=%s version=%d", g.Status, g.Decision, g.Version)
			updates := map[string]any{
				"status":  "cancelled",
				"version": gorm.Expr("version + 1"),
			}
			if g.ClosedAt == nil {
				updates["closed_at"] = now
				g.ClosedAt = &now
			}
			if err := one(tx.Model(&group.Group{}).Where("id = ? AND version = ?", g.ID, g.Version).Updates(updates)); err != nil {
				return err
			}
			g.Status = "cancelled"
			g.Version++
			if err := writeAudit(tx, "admin", adm.ID, "group", g.ID, "group.cancel",
				before, fmt.Sprintf("status=cancelled version=%d", g.Version), in.Reason, tr); err != nil {
				return err
			}
		}

		// List orders requiring manual refund; never auto-create or auto-submit refunds.
		pending := make([]PendingRefundOrder, 0)
		for _, o := range orders {
			if o.PaidCents > o.RefundedCents {
				pending = append(pending, PendingRefundOrder{
					OrderID:        o.ID,
					OrderNo:        o.OrderNo,
					UserID:         o.UserID,
					PickupPointID:  o.PickupPointID,
					Status:         o.Status,
					RefundStatus:   o.RefundStatus,
					PaidCents:      o.PaidCents,
					RefundedCents:  o.RefundedCents,
					RefundingCents: o.RefundingCents,
					RemainingCents: o.PaidCents - o.RefundedCents,
				})
			}
		}
		g.CutoffAt = g.CutoffAt.In(beijing)
		g.PickupStart = g.PickupStart.In(beijing)
		g.PickupEnd = g.PickupEnd.In(beijing)
		g.CreatedAt = g.CreatedAt.In(beijing)
		g.ClosedAt = local(g.ClosedAt)
		result = CancelGroupResult{
			Group:               g,
			PendingRefundOrders: pending,
		}
		return nil
	})
	return result, err
}
