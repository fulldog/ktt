package wxpay

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wechatpay-apiv3/wechatpay-go/utils"
)

// Payments is the order service's channel dependency.
type Payments interface {
	Prepay(context.Context, PrepayRequest) (JSAPIParams, error)
	QueryOrder(context.Context, Order) (Payment, error)
	CloseOrder(context.Context, string) error
	PaymentNotify(context.Context, *http.Request, OrderLookup) (Payment, error)
}

// Order is the trusted local payment attempt, with the locked total in CNY fen.
type Order struct {
	OutTradeNo string
	OpenID     string
	Total      int64
}

type OrderLookup func(ctx context.Context, outTradeNo string) (Order, error)

type PrepayRequest struct {
	Order
	Description string
	ExpiresAt   time.Time
}

type JSAPIParams struct {
	AppID     string `json:"appId"`
	TimeStamp string `json:"timeStamp"`
	NonceStr  string `json:"nonceStr"`
	Package   string `json:"package"`
	SignType  string `json:"signType"`
	PaySign   string `json:"paySign"`
}

// Payment is shared by query and notification. Only SUCCESS confirms payment.
type Payment struct {
	Order
	MchID, AppID, Currency string
	TransactionID, State   string
	SuccessTime            time.Time
	NotifyID               string
}

var (
	_         Payments = (*Client)(nil)
	tradeNo            = regexp.MustCompile(`^[A-Za-z0-9_*@-]{6,32}$`)
	channelID          = regexp.MustCompile(`^[0-9]{1,32}$`)
	tokenID            = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

func (o Order) valid() bool {
	return tradeNo.MatchString(o.OutTradeNo) && tokenID.MatchString(o.OpenID) && o.Total > 0 && o.Total <= 2147483647
}

// Prepay creates a JSAPI transaction and signs the mini-program invocation.
func (c *Client) Prepay(ctx context.Context, in PrepayRequest) (JSAPIParams, error) {
	if err := c.ready(ctx); err != nil {
		return JSAPIParams{}, err
	}
	if !in.Order.valid() || !in.ExpiresAt.Truncate(time.Second).After(time.Now()) ||
		strings.TrimSpace(in.Description) == "" || len(in.Description) > 127 || !utf8.ValidString(in.Description) {
		return JSAPIParams{}, ErrInput
	}
	var res struct {
		PrepayID string `json:"prepay_id"`
	}
	err := c.call(ctx, "/pay/transactions/jsapi", map[string]any{
		"appid": c.appID, "mchid": c.mchID, "description": in.Description,
		"out_trade_no": in.OutTradeNo, "notify_url": c.payURL,
		"time_expire": in.ExpiresAt.Format(time.RFC3339),
		"amount":      map[string]any{"total": in.Total, "currency": "CNY"},
		"payer":       map[string]string{"openid": in.OpenID},
	}, &res)
	if err != nil {
		return JSAPIParams{}, err
	}
	if !tokenID.MatchString(res.PrepayID) {
		return JSAPIParams{}, ErrChannel
	}
	nonce, err := utils.GenerateNonce()
	if err != nil {
		return JSAPIParams{}, ErrChannel
	}
	p := JSAPIParams{
		AppID: c.appID, TimeStamp: strconv.FormatInt(time.Now().Unix(), 10),
		NonceStr: nonce, Package: "prepay_id=" + res.PrepayID, SignType: "RSA",
	}
	message := fmt.Sprintf("%s\n%s\n%s\n%s\n", p.AppID, p.TimeStamp, p.NonceStr, p.Package)
	signature, err := c.credential.Signer.Sign(ctx, message)
	if err != nil {
		return JSAPIParams{}, ErrChannel
	}
	p.PaySign = signature.Signature
	return p, nil
}

const orderPath = "/pay/transactions/out-trade-no/"

func (c *Client) QueryOrder(ctx context.Context, o Order) (Payment, error) {
	if err := c.ready(ctx); err != nil {
		return Payment{}, err
	}
	if !o.valid() {
		return Payment{}, ErrInput
	}
	var tx transaction
	if err := c.call(ctx, orderPath+url.PathEscape(o.OutTradeNo)+"?mchid="+c.mchID, nil, &tx); err != nil {
		return Payment{}, err
	}
	return c.checkPayment(tx, o, "")
}

func (c *Client) CloseOrder(ctx context.Context, outTradeNo string) error {
	if err := c.ready(ctx); err != nil {
		return err
	}
	if !tradeNo.MatchString(outTradeNo) {
		return ErrInput
	}
	return c.call(ctx, orderPath+url.PathEscape(outTradeNo)+"/close", map[string]string{"mchid": c.mchID}, nil)
}

type transaction struct {
	AppID         string    `json:"appid"`
	MchID         string    `json:"mchid"`
	OutTradeNo    string    `json:"out_trade_no"`
	TransactionID string    `json:"transaction_id"`
	TradeType     string    `json:"trade_type"`
	State         string    `json:"trade_state"`
	SuccessTime   time.Time `json:"success_time"`
	Payer         struct {
		OpenID string `json:"openid"`
	} `json:"payer"`
	Amount struct {
		Total         int64   `json:"total"`
		Currency      string  `json:"currency"`
		PayerTotal    *int64  `json:"payer_total"`
		PayerCurrency *string `json:"payer_currency"`
	} `json:"amount"`
}

func (c *Client) checkPayment(tx transaction, o Order, notifyID string) (Payment, error) {
	if !o.valid() || tx.MchID != c.mchID || tx.AppID != c.appID || tx.OutTradeNo != o.OutTradeNo ||
		tx.Amount.Total != o.Total || tx.Amount.Currency != "CNY" ||
		(tx.Payer.OpenID != "" && tx.Payer.OpenID != o.OpenID) || (tx.TradeType != "" && tx.TradeType != "JSAPI") {
		return Payment{}, ErrMismatch
	}
	switch tx.State {
	case "SUCCESS", "REFUND":
		// The full-payment flow has no channel-funded discounts.
		if !channelID.MatchString(tx.TransactionID) || tx.SuccessTime.IsZero() ||
			(tx.Amount.PayerTotal != nil && *tx.Amount.PayerTotal != o.Total) ||
			(tx.Amount.PayerCurrency != nil && *tx.Amount.PayerCurrency != "CNY") ||
			tx.Payer.OpenID != o.OpenID || tx.TradeType != "JSAPI" {
			return Payment{}, ErrMismatch
		}
	case "NOTPAY", "CLOSED", "REVOKED", "USERPAYING", "PAYERROR":
		// These states must never result in a credit.
	default:
		return Payment{}, ErrChannel
	}
	return Payment{
		Order: o, MchID: tx.MchID, AppID: tx.AppID, Currency: tx.Amount.Currency,
		TransactionID: tx.TransactionID, State: tx.State, SuccessTime: tx.SuccessTime, NotifyID: notifyID,
	}, nil
}
