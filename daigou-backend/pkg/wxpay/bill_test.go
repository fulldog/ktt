package wxpay

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestTradeBill(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if _, err := f.DownloadTradeBill(ctx, "2026-02-29"); err != ErrInput {
		t.Fatal(err)
	}
	const data = "交易时间,商户订单号\r\n`2026-10-01 12:00:00,`TRADE001\r\n"
	const download = "https://api.mch.weixin.qq.com/v3/billdownload/file?token=offline"
	sha1sum := fmt.Sprintf("%X", sha1.Sum([]byte(data)))
	sha256sum := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	for _, tc := range []struct {
		name, url, alg, hash string
		download             bool
		want                 error
	}{
		{"SHA1", download, "SHA1", sha1sum, true, nil},
		{"SHA256", download, "SHA256", sha256sum, true, nil},
		{"invalid digest", download, "SHA1", "bad", false, ErrBill},
		{"unknown digest", download, "MD5", sha1sum, false, ErrBill},
		{"foreign host", "https://other.invalid/v3/billdownload/file?token=offline", "SHA1", sha1sum, false, ErrBill},
		{"unsigned manifest", download, "SHA1", sha1sum, false, ErrChannel},
		{"changed bytes", download, "SHA1", strings.Repeat("0", 40), true, ErrBill},
		{"redirect", download, "SHA1", sha1sum, true, ErrBill},
		{"oversize", download, "SHA1", sha1sum, true, ErrBill},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			f.respond = func(r *http.Request, body string) *http.Response {
				calls++
				if r.Method != "GET" || body != "" {
					t.Fatal("expected empty GET")
				}
				if calls == 1 {
					if r.URL.RequestURI() != "/v3/bill/tradebill?bill_date=2026-10-01&bill_type=ALL" {
						t.Fatal("unexpected manifest request")
					}
					res := f.response(200, fmt.Sprintf(`{"download_url":%q,"hash_type":%q,"hash_value":%q}`, tc.url, tc.alg, tc.hash))
					if tc.name == "unsigned manifest" {
						res.Header = nil
					}
					return res
				}
				if !tc.download || calls != 2 || r.URL.String() != download {
					t.Fatal("unexpected download")
				}
				res := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}
				switch tc.name {
				case "redirect":
					res.StatusCode = 302
					res.Header = http.Header{"Location": {"https://other.invalid/"}}
				case "oversize":
					res.ContentLength = maxBill + 1
				}
				return res
			}
			bill, err := f.DownloadTradeBill(ctx, "2026-10-01")
			if err != tc.want || (calls == 2) != tc.download {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			if err == nil {
				if string(bill.Data) != data || bill.Date != "2026-10-01" || bill.HashValue != strings.ToLower(tc.hash) {
					t.Fatal("invalid verified bill")
				}
			} else if len(bill.Data) != 0 {
				t.Fatal("unverified bill escaped")
			}
		})
	}
}
