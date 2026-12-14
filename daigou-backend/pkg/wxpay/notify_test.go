package wxpay

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Seal independently with the standard library, and sign the actual raw body.
func (f *fixture) envelope(kind, event, plain string) string {
	gcm := must(cipher.NewGCM(must(aes.NewCipher([]byte(f.env["WXPAY_API_V3_KEY"])))))
	random := make([]byte, 9)
	must(rand.Read(random))
	nonce := base64.StdEncoding.EncodeToString(random)
	sealed := gcm.Seal(nil, []byte(nonce), []byte(plain), []byte(kind))
	return string(must(json.Marshal(map[string]any{
		"id": "NOTICE1", "event_type": event, "create_time": "2026-10-02T09:00:00+08:00", "resource_type": "encrypt-resource",
		"resource": map[string]string{
			"algorithm": "AEAD_AES_256_GCM", "original_type": kind, "associated_data": kind, "nonce": nonce,
			"ciphertext": base64.StdEncoding.EncodeToString(sealed),
		},
	})))
}

func (f *fixture) request(body string) *http.Request {
	req := httptest.NewRequest("POST", "/", strings.NewReader(body))
	req.Header = f.headers(body, time.Now())
	return req
}

func TestPaymentNotify(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	lookup := func(_ context.Context, no string) (Order, error) {
		if no != "TRADE001" {
			t.Fatal(no)
		}
		return testOrder(), nil
	}
	success := f.envelope("transaction", "TRANSACTION.SUCCESS", payJSON)
	got := must(f.PaymentNotify(ctx, f.request(success), lookup))
	if got.NotifyID != "NOTICE1" || got.State != "SUCCESS" || got.TransactionID != "10000001" || got.Total != 1200 {
		t.Fatal(got)
	}
	missing := errors.New("no matching local payment")
	if _, err := f.PaymentNotify(ctx, f.request(success), func(context.Context, string) (Order, error) { return Order{}, missing }); err != missing {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, old, new string }{
		{"merchant", testMch, "0000000002"},
		{"application", testApp, "wx1111111111111111"},
		{"currency", "CNY", "USD"},
		{"total", "1200", "1199"},
		{"payer total", `"total"`, `"payer_total":1000,"total"`},
		{"payer currency", `"total"`, `"payer_currency":"USD","total"`},
		{"payer", "openid-test", "other"},
		{"transaction ID", "10000001", ""},
		{"type", "JSAPI", "NATIVE"},
		{"state", "SUCCESS", "NOTPAY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := f.envelope("transaction", "TRANSACTION.SUCCESS", strings.Replace(payJSON, tc.old, tc.new, 1))
			if _, err := f.PaymentNotify(ctx, f.request(body), lookup); err != ErrMismatch {
				t.Fatal(err)
			}
		})
	}
}

func TestNotifyRejectsBeforeLookup(t *testing.T) {
	f := setup(t)
	body := f.envelope("transaction", "TRANSACTION.SUCCESS", payJSON)
	for _, name := range []string{"modified body", "missing signature", "duplicate header", "wrong key", "stale", "bad GCM tag", "short nonce", "missing resource", "too large"} {
		t.Run(name, func(t *testing.T) {
			req := f.request(body)
			switch name {
			case "modified body":
				req = httptest.NewRequest("POST", "/", strings.NewReader(body+"\n"))
				req.Header = f.headers(body, time.Now())
			case "missing signature":
				req.Header.Del("Wechatpay-Signature")
			case "duplicate header":
				req.Header.Add("Wechatpay-Serial", testKeyID)
			case "wrong key":
				req.Header.Set("Wechatpay-Serial", "PUB_KEY_ID_00000002")
			case "stale":
				req.Header = f.headers(body, time.Now().Add(-6*time.Minute))
			case "bad GCM tag":
				req = f.request(strings.Replace(body, `"associated_data":"transaction"`, `"associated_data":"other"`, 1))
			case "short nonce":
				req = f.request(`{"resource":{"algorithm":"AEAD_AES_256_GCM","nonce":"a","ciphertext":"AAAA"}}`)
			case "missing resource":
				req = f.request(`{"resource":null}`)
			case "too large":
				req = f.request(body + strings.Repeat(" ", maxJSON))
			}
			_, err := f.PaymentNotify(context.Background(), req, func(context.Context, string) (Order, error) {
				t.Fatal("must never look up an unverified notification")
				return Order{}, nil
			})
			if err != ErrNotify {
				t.Fatal(err)
			}
		})
	}
}

func TestRefundNotify(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	// Direct-merchant refund notifications omit appid and amount.currency.
	plain := strings.Replace(refundJSON, `"status":`, `"mchid":"0000000001","refund_status":`, 1)
	plain = strings.Replace(plain, `,"currency":"CNY"`, "", 1)
	plain = strings.Replace(plain, `"channel":"ORIGINAL",`, "", 1)
	local := testRefund()
	lookup := func(_ context.Context, no string) (RefundRequest, error) {
		if no != "REF001" {
			t.Fatal(no)
		}
		return local, nil
	}
	for _, state := range []string{"SUCCESS", "ABNORMAL", "CLOSED"} {
		t.Run(state, func(t *testing.T) {
			msg := strings.Replace(plain, "SUCCESS", state, 1)
			if state != "SUCCESS" {
				msg = strings.Replace(msg, `"success_time":"2026-10-02T09:00:00+08:00",`, "", 1)
			}
			got := must(f.RefundNotify(ctx, f.request(f.envelope("refund", "REFUND."+state, msg)), lookup))
			if got.NotifyID != "NOTICE1" || got.RefundID != "50000001" || got.Status != state || got.Amount != 400 {
				t.Fatal(got)
			}
		})
	}
	for _, tc := range []struct{ name, old, new string }{
		{"merchant", testMch, "0000000002"},
		{"application", `"mchid"`, `"appid":"other","mchid"`},
		{"currency", `"total"`, `"currency":"USD","total"`},
		{"order", "TRADE001", "TRADE002"},
		{"transaction", "10000001", "10000002"},
		{"total", "1200", "1199"},
		{"refund", "400", "401"},
		{"payer refund", `"total"`, `"payer_refund":100,"total"`},
		{"channel", `"mchid"`, `"channel":"BALANCE","mchid"`},
		{"status", "SUCCESS", "CLOSED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := f.envelope("refund", "REFUND.SUCCESS", strings.Replace(plain, tc.old, tc.new, 1))
			if _, err := f.RefundNotify(ctx, f.request(body), lookup); err != ErrMismatch {
				t.Fatal(err)
			}
		})
	}
	local.Payment.AppID = "wx1111111111111111"
	if _, err := f.RefundNotify(ctx, f.request(f.envelope("refund", "REFUND.SUCCESS", plain)), lookup); err != ErrMismatch {
		t.Fatal("must check trusted payment application", err)
	}
}
