package wxpay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/wechatpay-apiv3/wechatpay-go/core/notify"
)

// parse consumes the original body. Never re-encode JSON before verification.
func (c *Client) parse(ctx context.Context, req *http.Request, kind string, out any) (*notify.Request, error) {
	if err := c.ready(ctx); err != nil {
		return nil, err
	}
	if req == nil || req.Method != http.MethodPost || req.Body == nil || !signedHeaders(req.Header) {
		return nil, ErrNotify
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, req.Body, maxJSON))
	if err != nil {
		return nil, ErrNotify
	}
	// The SDK dereferences Resource and GCM.Open requires a 12-byte nonce.
	// Only inspect shape here; no business data is trusted before ParseNotifyRequest.
	var envelope notify.Request
	if json.Unmarshal(body, &envelope) != nil || envelope.Resource == nil || len(envelope.Resource.Nonce) != 12 {
		return nil, ErrNotify
	}
	copyReq := req.Clone(ctx)
	copyReq.Body = io.NopCloser(bytes.NewReader(body))
	n, err := c.handler.ParseNotifyRequest(ctx, copyReq, out)
	if err != nil || n.ResourceType != "encrypt-resource" || n.Resource.OriginalType != kind ||
		strings.TrimSpace(n.ID) == "" || n.CreateTime == nil || n.CreateTime.IsZero() {
		return nil, ErrNotify
	}
	return n, nil
}

// PaymentNotify verifies and decrypts CB01 before looking up the payment attempt.
func (c *Client) PaymentNotify(ctx context.Context, req *http.Request, lookup OrderLookup) (Payment, error) {
	var tx transaction
	n, err := c.parse(ctx, req, "transaction", &tx)
	if err != nil {
		return Payment{}, err
	}
	if n.EventType != "TRANSACTION.SUCCESS" || tx.State != "SUCCESS" ||
		tx.AppID != c.appID || tx.MchID != c.mchID || !tradeNo.MatchString(tx.OutTradeNo) {
		return Payment{}, ErrMismatch
	}
	if lookup == nil {
		return Payment{}, ErrInput
	}
	o, err := lookup(ctx, tx.OutTradeNo)
	if err != nil {
		return Payment{}, err
	}
	return c.checkPayment(tx, o, n.ID)
}

// RefundNotify verifies CB02 and requires a matching local refund and original payment.
func (c *Client) RefundNotify(ctx context.Context, req *http.Request, lookup RefundLookup) (Refund, error) {
	var res refundResult
	n, err := c.parse(ctx, req, "refund", &res)
	if err != nil {
		return Refund{}, err
	}
	if res.MchID == nil || *res.MchID != c.mchID || !refundNo.MatchString(res.OutRefundNo) ||
		n.EventType != "REFUND."+res.RefundStatus || res.RefundStatus == "PROCESSING" {
		return Refund{}, ErrMismatch
	}
	if lookup == nil {
		return Refund{}, ErrInput
	}
	r, err := lookup(ctx, res.OutRefundNo)
	if err != nil {
		return Refund{}, err
	}
	return c.checkRefund(res, r, n.ID)
}
