package wxpay

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	testApp   = "wx0000000000000000"
	testMch   = "0000000001"
	testKeyID = "PUB_KEY_ID_00000001"
	payJSON   = `{"appid":"wx0000000000000000","mchid":"0000000001","out_trade_no":"TRADE001",
	"transaction_id":"10000001","trade_type":"JSAPI","trade_state":"SUCCESS",
	"success_time":"2026-10-01T12:00:00+08:00","payer":{"openid":"openid-test"},
	"amount":{"total":1200,"currency":"CNY"}}`
	refundJSON = `{"transaction_id":"10000001","out_trade_no":"TRADE001","out_refund_no":"REF001",
	"refund_id":"50000001","status":"SUCCESS","channel":"ORIGINAL","success_time":"2026-10-02T09:00:00+08:00",
	"amount":{"total":1200,"refund":400,"currency":"CNY"}}`
)

func testOrder() Order {
	return Order{OutTradeNo: "TRADE001", OpenID: "openid-test", Total: 1200}
}

func testRefund() RefundRequest {
	return RefundRequest{
		Payment: Payment{Order: testOrder(), AppID: testApp, MchID: testMch, Currency: "CNY",
			State: "SUCCESS", TransactionID: "10000001", SuccessTime: time.Unix(1790827200, 0)},
		OutRefundNo: "REF001", Amount: 400,
	}
}

// No test uses the process environment, the default transport or a remote server.
type fixture struct {
	*Client
	t                  *testing.T
	merchant, platform *rsa.PrivateKey
	env                map[string]string
	respond            func(req *http.Request, body string) *http.Response
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, merchant: must(rsa.GenerateKey(rand.Reader, 2048)), platform: must(rsa.GenerateKey(rand.Reader, 2048))}
	write := func(name string, data []byte) string {
		path := filepath.Join(t.TempDir(), "test.pem")
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: name, Bytes: data}), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	key := make([]byte, 24)
	must(rand.Read(key))
	f.env = map[string]string{
		"WXPAY_ENABLED": "true", "WXPAY_APP_ID": testApp, "WXPAY_MCH_ID": testMch, "WXPAY_MCH_SERIAL_NO": "A123",
		"WXPAY_PUBLIC_KEY_ID": testKeyID, "WXPAY_API_V3_KEY": base64.StdEncoding.EncodeToString(key),
		"WXPAY_NOTIFY_URL":           "https://shop.invalid/pay/wechat/notify",
		"WXPAY_REFUND_NOTIFY_URL":    "https://shop.invalid/pay/wechat/refund-notify",
		"WXPAY_MCH_PRIVATE_KEY_PATH": write("PRIVATE KEY", must(x509.MarshalPKCS8PrivateKey(f.merchant))),
		"WXPAY_PUBLIC_KEY_PATH":      write("PUBLIC KEY", must(x509.MarshalPKIXPublicKey(&f.platform.PublicKey))),
	}
	f.Client = must(newClient(func(name string) string { return f.env[name] }, f))
	return f
}

func (f *fixture) headers(body string, now time.Time) http.Header {
	ts := strconv.FormatInt(now.Unix(), 10)
	sum := sha256.Sum256([]byte(ts + "\nnonce\n" + body + "\n"))
	sig := must(rsa.SignPKCS1v15(rand.Reader, f.platform, crypto.SHA256, sum[:]))
	h := make(http.Header)
	h.Set("Wechatpay-Timestamp", ts)
	h.Set("Wechatpay-Nonce", "nonce")
	h.Set("Wechatpay-Serial", testKeyID)
	h.Set("Wechatpay-Signature", base64.StdEncoding.EncodeToString(sig))
	return h
}

func (f *fixture) response(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: f.headers(body, time.Now()), Body: io.NopCloser(strings.NewReader(body))}
}

func (f *fixture) verify(message, signature string) {
	f.t.Helper()
	sum := sha256.Sum256([]byte(message))
	sig := must(base64.StdEncoding.DecodeString(signature))
	if err := rsa.VerifyPKCS1v15(&f.merchant.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		f.t.Fatal("invalid merchant signature", err)
	}
}

var authPattern = regexp.MustCompile(`^WECHATPAY2-SHA256-RSA2048 mchid="0000000001",nonce_str="([^"]+)",timestamp="([0-9]+)",serial_no="A123",signature="([^"]+)"$`)

func (f *fixture) RoundTrip(req *http.Request) (*http.Response, error) {
	f.t.Helper()
	if req.URL.Scheme != "https" || req.URL.Host != "api.mch.weixin.qq.com" || f.respond == nil {
		f.t.Fatal("unexpected outbound request")
	}
	body := ""
	if req.Body != nil {
		defer req.Body.Close()
		body = string(must(io.ReadAll(req.Body)))
	}
	m := authPattern.FindStringSubmatch(req.Header.Get("Authorization"))
	if m == nil || req.Header.Get("Wechatpay-Serial") != testKeyID {
		f.t.Fatal("missing merchant credentials")
	}
	f.verify(fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n", req.Method, req.URL.RequestURI(), m[2], m[1], body), m[3])
	return f.respond(req, body), nil
}

func (f *fixture) expect(method, path, payload string, code int, reply string) {
	f.respond = func(r *http.Request, body string) *http.Response {
		if r.Method != method || r.URL.RequestURI() != "/v3"+path {
			f.t.Fatalf("unexpected %s %s", r.Method, r.URL.RequestURI())
		}
		if payload != body {
			var got, want any
			if json.Unmarshal([]byte(body), &got) != nil || json.Unmarshal([]byte(payload), &want) != nil || !reflect.DeepEqual(got, want) {
				f.t.Fatalf("unexpected request body: %s", body)
			}
		}
		return f.response(code, reply)
	}
}

func TestDisabledAndInvalidConfig(t *testing.T) {
	ctx := context.Background()
	c := must(newClient(func(name string) string {
		if name != "WXPAY_ENABLED" {
			t.Fatal("read key when disabled")
		}
		return ""
	}, nil))
	if c.Enabled() || c.CloseOrder(ctx, "TRADE001") != ErrDisabled {
		t.Fatal("default must be disabled")
	}
	f := setup(t)
	for _, name := range []string{"WXPAY_API_V3_KEY", "WXPAY_MCH_PRIVATE_KEY_PATH", "WXPAY_PUBLIC_KEY_PATH",
		"WXPAY_APP_ID", "WXPAY_MCH_ID", "WXPAY_NOTIFY_URL", "WXPAY_REFUND_NOTIFY_URL", "WXPAY_PUBLIC_KEY_ID", "WXPAY_MCH_SERIAL_NO", "WXPAY_ENABLED"} {
		t.Run(name, func(t *testing.T) {
			_, err := newClient(func(k string) string {
				if k == name {
					return "not-valid!"
				}
				return f.env[k]
			}, f)
			if err != ErrConfig {
				t.Fatalf("unexpected config error: %v", err)
			}
		})
	}
	invalid := testRefund()
	invalid.Amount = invalid.Payment.Total + 1
	if _, err := f.Refund(ctx, invalid); err != ErrInput {
		t.Fatal(err)
	}
	if _, err := f.Prepay(ctx, PrepayRequest{Order: testOrder(), Description: "test", ExpiresAt: time.Now().Add(-time.Second)}); err != ErrInput {
		t.Fatal(err)
	}
	if err := f.CloseOrder(ctx, "bad/no"); err != ErrInput {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.QueryOrder(canceled, testOrder()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestPaymentsAndRefunds(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	expires := time.Now().UTC().Add(10 * time.Minute)
	f.expect("POST", "/pay/transactions/jsapi", fmt.Sprintf(`{"appid":"wx0000000000000000","mchid":"0000000001",
	"description":"团购","out_trade_no":"TRADE001","notify_url":"https://shop.invalid/pay/wechat/notify",
	"time_expire":%q,"payer":{"openid":"openid-test"},"amount":{"total":1200,"currency":"CNY"}}`, expires.Format(time.RFC3339)), 200, `{"prepay_id":"wx123"}`)
	p := must(f.Prepay(ctx, PrepayRequest{Order: testOrder(), Description: "团购", ExpiresAt: expires}))
	if p.Package != "prepay_id=wx123" || p.SignType != "RSA" || p.AppID != testApp || p.NonceStr == "" || p.TimeStamp == "" {
		t.Fatal("invalid JSAPI params")
	}
	f.verify(fmt.Sprintf("%s\n%s\n%s\n%s\n", p.AppID, p.TimeStamp, p.NonceStr, p.Package), p.PaySign)
	const query = "/pay/transactions/out-trade-no/TRADE001?mchid=0000000001"
	f.expect("GET", query, "", 200, payJSON)
	payment := must(f.QueryOrder(ctx, testOrder()))
	if payment.State != "SUCCESS" || payment.TransactionID != "10000001" || payment.SuccessTime.IsZero() {
		t.Fatal(payment)
	}
	f.expect("GET", query, "", 200, `{"appid":"wx0000000000000000","mchid":"0000000001","out_trade_no":"TRADE001",
	"trade_state":"NOTPAY","amount":{"total":1200,"currency":"CNY"}}`)
	if pending := must(f.QueryOrder(ctx, testOrder())); pending.State != "NOTPAY" || pending.TransactionID != "" {
		t.Fatal(pending)
	}
	f.expect("POST", "/pay/transactions/out-trade-no/TRADE001/close", `{"mchid":"0000000001"}`, 204, "")
	if err := f.CloseOrder(ctx, "TRADE001"); err != nil {
		t.Fatal(err)
	}
	r := testRefund()
	r.Payment = payment
	f.expect("POST", "/refund/domestic/refunds", `{"transaction_id":"10000001","out_refund_no":"REF001",
	"notify_url":"https://shop.invalid/pay/wechat/refund-notify","amount":{"total":1200,"refund":400,"currency":"CNY"}}`,
		200, `{"transaction_id":"10000001","out_trade_no":"TRADE001","out_refund_no":"REF001",
		"refund_id":"50000001","status":"PROCESSING","channel":"ORIGINAL","amount":{"total":1200,"refund":400,"currency":"CNY"}}`)
	refund := must(f.Refund(ctx, r))
	if refund.Status != "PROCESSING" || refund.RefundID != "50000001" {
		t.Fatal(refund)
	}
	f.expect("GET", "/refund/domestic/refunds/REF001", "", 200, refundJSON)
	done := must(f.QueryRefund(ctx, refund.RefundRequest))
	if done.Status != "SUCCESS" || done.Channel != "ORIGINAL" || done.SuccessTime.Day() != 2 {
		t.Fatal(done)
	}
	r.RefundID = "50000002"
	if _, err := f.QueryRefund(ctx, r); err != ErrMismatch {
		t.Fatal(err)
	}
	r = testRefund()
	r.Amount = r.Payment.Total
	f.expect("POST", "/refund/domestic/refunds", `{"transaction_id":"10000001","out_refund_no":"REF001",
	"notify_url":"https://shop.invalid/pay/wechat/refund-notify","amount":{"total":1200,"refund":1200,"currency":"CNY"}}`,
		200, strings.Replace(refundJSON, `"refund":400`, `"refund":1200`, 1))
	if full := must(f.Refund(ctx, r)); full.Amount != 1200 || full.Status != "SUCCESS" {
		t.Fatal(full)
	}
}

func TestUnconfirmedResponses(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	for _, tc := range []struct {
		name  string
		code  int
		reply string
		want  error
	}{
		{"network error status", 500, `{"message":"must stay private"}`, ErrChannel},
		{"invalid json", 200, `{`, ErrChannel},
		{"trailing json", 200, payJSON + `{}`, ErrChannel},
		{"unknown state", 200, strings.Replace(payJSON, "SUCCESS", "UNKNOWN", 1), ErrChannel},
		{"amount mismatch", 200, strings.Replace(payJSON, "1200", "1199", 1), ErrMismatch},
		{"bad signature", 200, payJSON, ErrChannel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.respond = func(*http.Request, string) *http.Response {
				resp := f.response(tc.code, tc.reply)
				if tc.name == "bad signature" {
					resp.Header.Set("Wechatpay-Signature", "bad")
				}
				return resp
			}
			p, err := f.QueryOrder(ctx, testOrder())
			if err != tc.want || p.State != "" {
				t.Fatalf("result=%+v err=%v", p, err)
			}
		})
	}
	f.respond = func(*http.Request, string) *http.Response {
		resp := f.response(204, "")
		resp.Header = nil
		return resp
	}
	if err := f.CloseOrder(ctx, "TRADE001"); err != ErrChannel {
		t.Fatal("unsigned close", err)
	}
}
