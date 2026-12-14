package trade

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/fulldog/ktt/daigou-backend/internal/catalog"
	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/foundation"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/marketing"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
	"github.com/fulldog/ktt/daigou-backend/internal/request"
	"github.com/fulldog/ktt/daigou-backend/internal/response"
	"github.com/fulldog/ktt/daigou-backend/internal/settings"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

type service struct{ pay wxpay.Payments }

func available(pay wxpay.Payments) bool {
	if p, ok := pay.(interface{ Enabled() bool }); ok {
		return p.Enabled()
	}
	return pay != nil
}

func owned(c *gin.Context, db *gorm.DB) (Order, error) {
	id, err := catalog.PathID(c)
	if err != nil {
		return Order{}, err
	}
	var body *struct{}
	if c.Request.ContentLength != 0 && (!request.Decode(c, &body) || body == nil) {
		return Order{}, catalog.ErrInvalid
	}
	var o Order
	err = db.Where("user_id = ?", c.GetUint64("user_id")).Take(&o, id).Error
	return o, err
}

// @Summary C34 发起已锁价订单全款支付
// @Tags 小程序订单
// @Security UserBearer
// @Produce json
// @Param id path int true "订单 ID"
// @Success 200 {object} catalog.Response{data=wxpay.JSAPIParams}
// @Failure 400,401,403,404,409,500,503 {object} catalog.Response
// @Router /api/v1/orders/{id}/pay [post]
func (s service) prepay(c *gin.Context, db *gorm.DB) (any, error) {
	ref, err := owned(c, db)
	if err != nil {
		return nil, err
	}
	var req wxpay.PrepayRequest
	err = db.Transaction(func(tx *gorm.DB) error {
		if _, err := group.LockForTrade(tx, ref.GroupID, ref.PickupPointID); err != nil {
			return err
		}
		var o Order
		if err := tx.Clauses(writeLock).Where("user_id = ?", ref.UserID).Take(&o, ref.ID).Error; err != nil {
			return err
		}
		if o.Status != Pending {
			return catalog.ErrConflict
		}
		u, err := buyer(tx, o.UserID)
		if err != nil {
			return err
		}
		rules, err := settings.Current(tx)
		if err != nil {
			return err
		}
		if !rules.PaymentsEnabled {
			return catalog.ErrConflict
		}
		if !available(s.pay) || o.Snapshot.Rules.PaymentChannelRef != "server_default" || u.OpenID == "" {
			return endpoint.ErrUnavailable
		}
		var p Payment
		if err := tx.Clauses(writeLock).Where("order_id = ?", o.ID).Limit(1).Find(&p).Error; err != nil {
			return err
		}
		now := tx.NowFunc().UTC()
		if p.ID != 0 || !now.Before(o.ExpiresAt) {
			return catalog.ErrConflict
		}
		p = Payment{OrderID: o.ID, OutTradeNo: o.OrderNo, OpenID: u.OpenID, AmountCents: o.PayableCents,
			Status: PaymentPending, Currency: "CNY", NextQueryAt: now}
		if err := tx.Create(&p).Error; err != nil {
			return err
		}
		req = wxpay.PrepayRequest{Order: p.channelOrder(), Description: "代购订单 " + o.OrderNo, ExpiresAt: o.ExpiresAt}
		return audit(tx, "user", o.UserID, o.ID, "payment.start", "", PaymentPending, c.Writer.Header().Get(response.TraceHeader))
	})
	if err != nil {
		return nil, err
	}
	// From here on even a timeout is a durable attempt. Never generate a
	// replacement trade number, or release based on a failed HTTP request.
	params, err := s.pay.Prepay(c.Request.Context(), req)
	if err != nil {
		return nil, endpoint.ErrUnavailable
	}
	// Suppress a JSAPI response that raced a manual cutoff or cancellation.
	var count int64
	now := db.NowFunc().UTC()
	err = db.Model(&Order{}).Joins("JOIN t_group g ON g.id = t_order.group_id").
		Joins("JOIN t_payment p ON p.order_id = t_order.id").
		Where("t_order.id = ? AND t_order.status = ? AND t_order.expires_at > ?", ref.ID, Pending, now).
		Where("g.status = ? AND g.cutoff_at > ? AND p.status = ? AND p.closing = ?", "open", now, PaymentPending, false).Count(&count).Error
	if err != nil {
		return nil, err
	}
	if count != 1 {
		return nil, catalog.ErrConflict
	}
	return params, nil
}

func lookupPayment(db *gorm.DB, no string) (Payment, error) {
	var p Payment
	err := db.Where("out_trade_no = ?", no).Take(&p).Error
	if err == nil && p.OutTradeNo != no {
		return Payment{}, wxpay.ErrMismatch
	}
	return p, err
}

// @Summary CB01 微信支付验签解密通知（独立渠道认证）
// @Tags 微信支付
// @Accept json
// @Param Wechatpay-Signature header string true "微信支付签名"
// @Param Wechatpay-Serial header string true "公钥 ID"
// @Param Wechatpay-Timestamp header string true "时间戳"
// @Param Wechatpay-Nonce header string true "随机串"
// @Success 204 "已入账或幂等重放"
// @Failure 401,500,503 {object} map[string]string
// @Router /pay/wechat/notify [post]
func Callback(db *gorm.DB, pay wxpay.Payments) gin.HandlerFunc {
	return func(c *gin.Context) {
		fail := func(code int) { c.JSON(code, gin.H{"code": "FAIL", "message": "未确认支付"}) }
		if !available(pay) {
			fail(http.StatusServiceUnavailable)
			return
		}
		ctx := c.Request.Context()
		result, err := pay.PaymentNotify(ctx, c.Request, func(ctx context.Context, no string) (wxpay.Order, error) {
			p, err := lookupPayment(db.WithContext(ctx), no)
			return p.channelOrder(), err
		})
		if errors.Is(err, wxpay.ErrNotify) {
			fail(http.StatusUnauthorized)
			return
		}
		if err != nil || settle(db.WithContext(ctx), result, c.Writer.Header().Get(response.TraceHeader)) != nil {
			fail(http.StatusInternalServerError)
			return
		}
		c.Status(http.StatusNoContent)
	}
}

func matches(p Payment, r wxpay.Payment) bool {
	return r.Order == p.channelOrder() && r.Currency == "CNY" && r.AppID != "" && r.MchID != ""
}

// settle is the only entry point for both verified query and callback credit.
func settle(db *gorm.DB, r wxpay.Payment, trace string) error {
	if r.State != "SUCCESS" || r.TransactionID == "" || r.SuccessTime.IsZero() {
		return wxpay.ErrMismatch
	}
	ref, err := lookupPayment(db, r.OutTradeNo)
	if err != nil {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		g, o, items, err := LockOrder(tx, ref.OrderID)
		if err != nil {
			return err
		}
		var p Payment
		if err := tx.Clauses(writeLock).Take(&p, ref.ID).Error; err != nil {
			return err
		}
		if !matches(p, r) || o.PayableCents != r.Total || o.OrderNo != r.OutTradeNo {
			return wxpay.ErrMismatch
		}
		if p.Status == PaymentSuccess {
			if p.TransactionID == nil || *p.TransactionID != r.TransactionID || p.MchID != r.MchID || p.AppID != r.AppID ||
				p.SuccessTime == nil || !p.SuccessTime.Equal(r.SuccessTime.UTC().Truncate(time.Millisecond)) {
				return wxpay.ErrMismatch
			}
			return nil
		}
		if !(p.Status == PaymentPending && o.Status == Pending || p.Status == PaymentClosed && o.Status == Cancelled) {
			return catalog.ErrConflict
		}
		late := p.Status == PaymentClosed || !r.SuccessTime.Before(g.CutoffAt) || !r.SuccessTime.Before(o.ExpiresAt) ||
			(g.Status != "open" && g.Status != "closed") || g.Decision != "pending"
		when := r.SuccessTime.UTC().Truncate(time.Millisecond)
		if err := one(tx.Model(&p).Where("status = ?", p.Status).Updates(map[string]any{
			"status": PaymentSuccess, "transaction_id": r.TransactionID, "success_time": when, "late": late,
			"mch_id": r.MchID, "app_id": r.AppID, "closing": false,
		})); err != nil {
			return err
		}
		if late {
			if o.Status == Pending {
				if err := cancelLocked(tx, o, items, 0, trace); err != nil {
					return err
				}
			}
			if err := one(tx.Model(&o).Where("status = ?", Cancelled).Updates(map[string]any{
				"paid_cents": r.Total, "paid_at": when, "refund_status": RefundLate,
			})); err != nil {
				return err
			}
			if err := tx.Create(&foundation.LocalMessage{EventType: EventLatePayment,
				EventKey: foundation.Key(fmt.Sprintf("trade:late:%d", p.ID)), BusinessRef: p.OutTradeNo,
				RecipientID: o.UserID, Status: foundation.MessagePending, NextRunAt: tx.NowFunc().UTC()}).Error; err != nil {
				return err
			}
			return audit(tx, "system", 0, o.ID, "payment.late", o.Status, RefundLate, trace)
		}
		if err := one(tx.Model(&o).Where("status = ?", Pending).Updates(map[string]any{
			"status": Paid, "paid_cents": r.Total, "paid_at": when,
		})); err != nil {
			return err
		}
		if err := moveStock(tx, o, items, deduct, ""); err != nil {
			return err
		}
		if o.MarketingEnabled {
			if err := marketing.Pay(tx, o.ID); err != nil {
				return err
			}
		}
		if err := notify.Enqueue(tx, notify.Event{Type: notify.Payment, BusinessID: o.ID, UserID: o.UserID,
			Data:      map[string]string{"order_no": o.OrderNo, "paid_cents": strconv.FormatInt(r.Total, 10)},
			ExpiresAt: when.Add(24 * time.Hour)}); err != nil {
			return err
		}
		return audit(tx, "system", 0, o.ID, "payment.success", Pending, Paid, trace)
	})
}
