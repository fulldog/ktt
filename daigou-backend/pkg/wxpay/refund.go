package wxpay

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

type Refunds interface {
	Refund(context.Context, RefundRequest) (Refund, error)
	QueryRefund(context.Context, RefundRequest) (Refund, error)
	RefundNotify(context.Context, *http.Request, RefundLookup) (Refund, error)
}

// RefundRequest must be reconstructed from the approved refund and the verified
// original payment. Set RefundID whenever the channel ID is already known.
type RefundRequest struct {
	Payment     Payment
	OutRefundNo string
	Amount      int64
	RefundID    string
}

type RefundLookup func(ctx context.Context, outRefundNo string) (RefundRequest, error)

type Refund struct {
	RefundRequest
	Status, Channel, NotifyID string
	SuccessTime               time.Time
}

var (
	_        Refunds = (*Client)(nil)
	refundNo         = regexp.MustCompile(`^[a-zA-Z0-9_|*@-]{1,64}$`)
)

const refundPath = "/refund/domestic/refunds"

func (c *Client) validRefund(r RefundRequest) bool {
	p := r.Payment
	return p.Order.valid() && p.MchID == c.mchID && p.AppID == c.appID && p.Currency == "CNY" &&
		(p.State == "SUCCESS" || p.State == "REFUND") && !p.SuccessTime.IsZero() &&
		channelID.MatchString(p.TransactionID) && refundNo.MatchString(r.OutRefundNo) &&
		(r.RefundID == "" || channelID.MatchString(r.RefundID)) && r.Amount > 0 && r.Amount <= p.Total
}

// Refund uses the original transaction ID, never an arbitrary destination.
func (c *Client) Refund(ctx context.Context, r RefundRequest) (Refund, error) {
	if err := c.ready(ctx); err != nil {
		return Refund{}, err
	}
	if !c.validRefund(r) || r.RefundID != "" {
		return Refund{}, ErrInput
	}
	var result refundResult
	err := c.call(ctx, refundPath, map[string]any{
		"transaction_id": r.Payment.TransactionID, "out_refund_no": r.OutRefundNo,
		"notify_url": c.refundURL,
		"amount":     map[string]any{"total": r.Payment.Total, "refund": r.Amount, "currency": "CNY"},
	}, &result)
	if err != nil {
		return Refund{}, err
	}
	return c.checkRefund(result, r, "")
}

func (c *Client) QueryRefund(ctx context.Context, r RefundRequest) (Refund, error) {
	if err := c.ready(ctx); err != nil {
		return Refund{}, err
	}
	if !c.validRefund(r) {
		return Refund{}, ErrInput
	}
	var result refundResult
	if err := c.call(ctx, refundPath+"/"+url.PathEscape(r.OutRefundNo), nil, &result); err != nil {
		return Refund{}, err
	}
	return c.checkRefund(result, r, "")
}

type refundResult struct {
	MchID         *string   `json:"mchid"`
	AppID         *string   `json:"appid"`
	TransactionID string    `json:"transaction_id"`
	OutTradeNo    string    `json:"out_trade_no"`
	OutRefundNo   string    `json:"out_refund_no"`
	RefundID      string    `json:"refund_id"`
	Channel       string    `json:"channel"`
	Status        string    `json:"status"`
	RefundStatus  string    `json:"refund_status"`
	SuccessTime   time.Time `json:"success_time"`
	Amount        struct {
		Total       int64   `json:"total"`
		Refund      int64   `json:"refund"`
		Currency    *string `json:"currency"`
		PayerTotal  *int64  `json:"payer_total"`
		PayerRefund *int64  `json:"payer_refund"`
	} `json:"amount"`
}

func (c *Client) checkRefund(res refundResult, r RefundRequest, notifyID string) (Refund, error) {
	// Direct-merchant refunds don't normally return appid. Bind to the verified
	// local CNY payment by BOTH payment IDs, not just a merchant refund number.
	if !c.validRefund(r) || res.OutRefundNo != r.OutRefundNo || res.OutTradeNo != r.Payment.OutTradeNo ||
		res.TransactionID != r.Payment.TransactionID || !channelID.MatchString(res.RefundID) ||
		(r.RefundID != "" && r.RefundID != res.RefundID) ||
		(res.AppID != nil && *res.AppID != c.appID) || (res.MchID != nil && *res.MchID != c.mchID) ||
		res.Amount.Total != r.Payment.Total || res.Amount.Refund != r.Amount ||
		(res.Channel != "" && res.Channel != "ORIGINAL") ||
		(res.Amount.Currency != nil && *res.Amount.Currency != "CNY") {
		return Refund{}, ErrMismatch
	}
	status := res.Status
	if notifyID != "" {
		if res.MchID == nil || (status != "" && status != res.RefundStatus) {
			return Refund{}, ErrMismatch
		}
		status = res.RefundStatus
	} else if res.Amount.Currency == nil || res.RefundStatus != "" || res.Channel == "" {
		return Refund{}, ErrMismatch
	}
	switch status {
	case "SUCCESS":
		if res.SuccessTime.IsZero() ||
			(res.Amount.PayerTotal != nil && *res.Amount.PayerTotal != r.Payment.Total) ||
			(res.Amount.PayerRefund != nil && *res.Amount.PayerRefund != r.Amount) {
			return Refund{}, ErrMismatch
		}
	case "CLOSED", "ABNORMAL", "PROCESSING":
	default:
		return Refund{}, ErrChannel
	}
	r.RefundID = res.RefundID
	return Refund{
		RefundRequest: r, Status: status, Channel: res.Channel,
		SuccessTime: res.SuccessTime, NotifyID: notifyID,
	}, nil
}
