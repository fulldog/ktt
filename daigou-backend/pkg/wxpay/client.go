// Package wxpay implements WeChat Pay APIv3 for a single direct JSAPI merchant.
package wxpay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/wechatpay-apiv3/wechatpay-go/core/auth/credentials"
	"github.com/wechatpay-apiv3/wechatpay-go/core/auth/signers"
	"github.com/wechatpay-apiv3/wechatpay-go/core/auth/validators"
	"github.com/wechatpay-apiv3/wechatpay-go/core/auth/verifiers"
	"github.com/wechatpay-apiv3/wechatpay-go/core/notify"
	"github.com/wechatpay-apiv3/wechatpay-go/utils"
)

var (
	ErrDisabled = errors.New("wxpay: channel disabled")
	ErrConfig   = errors.New("wxpay: invalid merchant configuration")
	ErrInput    = errors.New("wxpay: invalid request")
	ErrChannel  = errors.New("wxpay: unconfirmed channel result")
	ErrNotify   = errors.New("wxpay: invalid notification")
	ErrMismatch = errors.New("wxpay: transaction does not match")
	ErrBill     = errors.New("wxpay: invalid trade bill")
)

const (
	apiBase = "https://api.mch.weixin.qq.com/v3"
	maxJSON = 1 << 20
)

// Client is reusable concurrently. Its zero value is disabled.
type Client struct {
	appID, mchID, keyID string
	payURL, refundURL   string
	credential          *credentials.WechatPayCredentials
	validator           *validators.WechatPayResponseValidator
	handler             *notify.Handler
	http                *http.Client
}

// NewFromEnv reads only WXPAY_* variables. No keys are fetched over the network.
func NewFromEnv() (*Client, error) {
	return newClient(os.Getenv, http.DefaultTransport)
}

func newClient(get func(string) string, transport http.RoundTripper) (*Client, error) {
	switch get("WXPAY_ENABLED") {
	case "", "false":
		return &Client{}, nil
	case "true":
	default:
		return nil, ErrConfig
	}
	c := &Client{
		appID: get("WXPAY_APP_ID"), mchID: get("WXPAY_MCH_ID"),
		keyID:  get("WXPAY_PUBLIC_KEY_ID"),
		payURL: get("WXPAY_NOTIFY_URL"), refundURL: get("WXPAY_REFUND_NOTIFY_URL"),
		http: &http.Client{
			Transport: transport, Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	serial, key := get("WXPAY_MCH_SERIAL_NO"), get("WXPAY_API_V3_KEY")
	if len(key) != 32 || !regexp.MustCompile(`^wx[a-zA-Z0-9]{16}$`).MatchString(c.appID) ||
		!regexp.MustCompile(`^[0-9]{1,32}$`).MatchString(c.mchID) ||
		!regexp.MustCompile(`^[A-Fa-f0-9]{1,64}$`).MatchString(serial) ||
		!regexp.MustCompile(`^PUB_KEY_ID_[0-9]+$`).MatchString(c.keyID) ||
		!validURL(c.payURL, "/pay/wechat/notify") || !validURL(c.refundURL, "/pay/wechat/refund-notify") {
		return nil, ErrConfig
	}
	private, err := utils.LoadPrivateKeyWithPath(get("WXPAY_MCH_PRIVATE_KEY_PATH"))
	if err != nil || private.N.BitLen() != 2048 {
		return nil, ErrConfig
	}
	public, err := utils.LoadPublicKeyWithPath(get("WXPAY_PUBLIC_KEY_PATH"))
	if err != nil || public.N.BitLen() != 2048 || public.Equal(&private.PublicKey) {
		return nil, ErrConfig
	}
	c.credential = &credentials.WechatPayCredentials{Signer: &signers.SHA256WithRSASigner{
		MchID: c.mchID, CertificateSerialNo: serial, PrivateKey: private,
	}}
	verifier := verifiers.NewSHA256WithRSAPubkeyVerifier(c.keyID, *public)
	c.validator = validators.NewWechatPayResponseValidator(verifier)
	c.handler, err = notify.NewRSANotifyHandler(key, verifier)
	if err != nil {
		return nil, ErrConfig
	}
	return c, nil
}

func validURL(raw, path string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.EscapedPath() == path && !strings.ContainsAny(raw, "?#")
}

// Enabled indicates configuration, not whether a new order may still be paid.
func (c *Client) Enabled() bool { return c != nil && c.http != nil }

func (c *Client) ready(ctx context.Context) error {
	if !c.Enabled() {
		return ErrDisabled
	}
	return ctx.Err()
}

func signedHeaders(h http.Header) bool {
	for _, key := range []string{"Wechatpay-Serial", "Wechatpay-Signature", "Wechatpay-Timestamp", "Wechatpay-Nonce"} {
		if len(h.Values(key)) != 1 {
			return false
		}
	}
	types := h.Values("Wechatpay-Signature-Type")
	return len(types) == 0 || (len(types) == 1 && types[0] == "WECHATPAY2-SHA256-RSA2048")
}

// send signs the exact bytes on the wire. JSON and bill responses have distinct
// integrity checks: platform signature vs digest in a signed bill manifest.
func (c *Client) send(ctx context.Context, method, target string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, ErrInput
	}
	auth, err := c.credential.GenerateAuthorizationHeader(ctx, method, req.URL.RequestURI(), string(body))
	if err != nil {
		return nil, ErrChannel
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Wechatpay-Serial", c.keyID)
	req.Header.Set("Accept", "*/*")
	if len(body) != 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Neither SDK errors nor URL errors (download token) are safe to log.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrChannel
	}
	return resp, nil
}

func (c *Client) call(ctx context.Context, path string, input, output any) error {
	method := http.MethodGet
	var body []byte
	if input != nil {
		method = http.MethodPost
		var err error
		body, err = json.Marshal(input)
		if err != nil {
			return ErrInput
		}
	}
	resp, err := c.send(ctx, method, apiBase+path, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	want := http.StatusOK
	if output == nil {
		want = http.StatusNoContent
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, maxJSON)
	if resp.StatusCode != want || !signedHeaders(resp.Header) || c.validator.Validate(ctx, resp) != nil {
		return ErrChannel
	}
	// Validate replaces Body with a reader over the verified bytes.
	raw, err := io.ReadAll(resp.Body)
	if err != nil || (output == nil && len(raw) != 0) || (output != nil && json.Unmarshal(raw, output) != nil) {
		return ErrChannel
	}
	return nil
}
