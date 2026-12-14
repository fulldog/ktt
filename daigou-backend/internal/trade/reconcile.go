package trade

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/marketing"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

func cancelLocked(tx *gorm.DB, o Order, items []Item, uid uint64, trace string) error {
	if err := one(tx.Model(&o).Where("status = ?", Pending).Updates(map[string]any{
		"status": Cancelled, "cancelled_at": tx.NowFunc().UTC(),
	})); err != nil {
		return err
	}
	if err := moveStock(tx, o, items, release, ""); err != nil {
		return err
	}
	if o.MarketingEnabled {
		if err := marketing.Release(tx, o.ID); err != nil {
			return err
		}
	}
	kind := "system"
	if uid != 0 {
		kind = "user"
	}
	return audit(tx, kind, uid, o.ID, "order.cancel", Pending, Cancelled, trace)
}

// @Summary C33 取消本人未支付订单，渠道不明时保留冻结
// @Tags 小程序订单
// @Security UserBearer
// @Produce json
// @Param id path int true "订单 ID"
// @Success 200 {object} catalog.Response{data=Order}
// @Failure 400,401,403,404,409,500,503 {object} catalog.Response
// @Router /api/v1/orders/{id}/cancel [post]
func (s service) cancel(c *gin.Context, db *gorm.DB) (any, error) {
	o, err := owned(c, db)
	if err != nil {
		return nil, err
	}
	if err := reconcile(db, s.pay, o.ID, o.UserID, c.Writer.Header().Get(response.TraceHeader)); err != nil {
		return nil, err
	}
	var result Order
	if err := db.Take(&result, o.ID).Error; err != nil {
		return nil, err
	}
	if result.Status != Cancelled || result.PaidCents != 0 {
		return nil, catalog.ErrConflict
	}
	return present(result), nil
}

// reconcile persists the closing intent before contacting WeChat. A concurrent
// success wins over any subsequent release. Expired worker leases retry only
// a query of the existing trade number.
func reconcile(db *gorm.DB, pay wxpay.Payments, id, uid uint64, trace string) error {
	var attempt Payment
	err := db.Transaction(func(tx *gorm.DB) error {
		g, o, items, err := LockOrder(tx, id)
		if err != nil {
			return err
		}
		if uid != 0 && uid != o.UserID {
			return endpoint.ErrForbidden
		}
		if o.Status != Pending {
			return nil
		}
		now := tx.NowFunc().UTC()
		closing := uid != 0 || !now.Before(o.ExpiresAt) || !now.Before(g.CutoffAt) || g.Status != "open"
		var p Payment
		if err := tx.Clauses(writeLock).Where("order_id = ?", id).Limit(1).Find(&p).Error; err != nil {
			return err
		}
		if p.ID == 0 {
			if closing {
				return cancelLocked(tx, o, items, uid, trace)
			}
			return nil
		}
		if p.Status != PaymentPending {
			return catalog.ErrConflict
		}
		if uid == 0 && now.Before(p.NextQueryAt) && (!closing || p.Closing) {
			return nil
		}
		if uid != 0 && !p.Closing {
			if err := audit(tx, "user", uid, id, "payment.close_request", PaymentPending, "closing", trace); err != nil {
				return err
			}
		}
		p.Closing = closing || p.Closing
		p.NextQueryAt = now.Add(90 * time.Second).Truncate(time.Millisecond)
		if err := tx.Model(&p).Updates(map[string]any{"closing": p.Closing, "next_query_at": p.NextQueryAt}).Error; err != nil {
			return err
		}
		attempt = p
		return nil
	})
	if err != nil || attempt.ID == 0 {
		return err
	}
	err = checkChannel(db, pay, attempt, uid, trace)
	// Do not overwrite a newer claim or a concurrently settled payment.
	next := map[string]any{"next_query_at": db.NowFunc().UTC().Add(time.Minute), "query_failures": 0}
	if err != nil {
		next["query_failures"] = gorm.Expr("query_failures + 1")
	}
	update := db.Model(&Payment{}).Where("id = ? AND status = ? AND next_query_at = ?", attempt.ID, PaymentPending, attempt.NextQueryAt).Updates(next)
	return errors.Join(err, update.Error)
}

func checkChannel(db *gorm.DB, pay wxpay.Payments, p Payment, uid uint64, trace string) error {
	if !available(pay) {
		return endpoint.ErrUnavailable
	}
	ctx := db.Statement.Context
	r, err := pay.QueryOrder(ctx, p.channelOrder())
	if err != nil || !matches(p, r) {
		return endpoint.ErrUnavailable
	}
	switch r.State {
	case "SUCCESS":
		return settle(db, r, trace)
	case "NOTPAY":
		if !p.Closing {
			return nil
		}
		if err := pay.CloseOrder(ctx, p.OutTradeNo); err != nil {
			return endpoint.ErrUnavailable
		}
	case "CLOSED", "REVOKED", "PAYERROR":
		// Verified terminal non-payment states.
	case "USERPAYING":
		if !p.Closing {
			return nil
		}
		return endpoint.ErrUnavailable
	default: // Includes REFUND: not evidence of non-payment.
		return endpoint.ErrUnavailable
	}
	return db.Transaction(func(tx *gorm.DB) error {
		_, o, items, err := LockOrder(tx, p.OrderID)
		if err != nil {
			return err
		}
		if o.Status != Pending {
			return nil
		}
		if err := one(tx.Model(&Payment{}).Where("id = ? AND order_id = ? AND status = ?", p.ID, o.ID, PaymentPending).
			Updates(map[string]any{"status": PaymentClosed, "closing": false})); err != nil {
			return err
		}
		return cancelLocked(tx, o, items, uid, trace)
	})
}

// walkIDs uses a keyset so a continuously disputed trade cannot starve later
// groups. Continue independent work, returning the first error to the scheduler.
func walkIDs(q *gorm.DB, visit func(uint64) error) error {
	var cursor uint64
	var first error
	for {
		var ids []uint64
		if err := q.Session(&gorm.Session{}).Where("id > ?", cursor).Order("id").Limit(100).Pluck("id", &ids).Error; err != nil {
			return errors.Join(first, err)
		}
		for _, id := range ids {
			if err := q.Statement.Context.Err(); err != nil {
				return errors.Join(first, err)
			}
			if err := visit(id); err != nil && first == nil {
				first = fmt.Errorf("trade task %d: %w", id, err)
			}
			cursor = id
		}
		if len(ids) < 100 {
			return first
		}
	}
}

// Tick first closes the group gate, then resolves individual trades, and
// finally decides only groups whose outstanding money has been accounted for.
func Tick(ctx context.Context, db *gorm.DB, pay wxpay.Payments) error {
	db = db.WithContext(ctx)
	gateErr := group.CloseDue(ctx, db)
	now := db.NowFunc().UTC()
	pending := db.Model(&Order{}).Where("status = ?", Pending).Where(`(expires_at <= ? OR
		group_id IN (SELECT id FROM t_group WHERE status <> 'open' OR cutoff_at <= ?) OR
		id IN (SELECT order_id FROM t_payment WHERE status = 'pending' AND next_query_at <= ?))`, now, now, now)
	payErr := walkIDs(pending, func(id uint64) error { return reconcile(db, pay, id, 0, "trade.tick") })
	closed := db.Model(&group.Group{}).Where("status = ? AND decision = ?", "closed", "pending")
	decisionErr := walkIDs(closed, func(id uint64) error {
		return db.Transaction(func(tx *gorm.DB) error {
			_, err := Reevaluate(tx, id)
			return err
		})
	})
	return errors.Join(gateErr, payErr, decisionErr)
}
