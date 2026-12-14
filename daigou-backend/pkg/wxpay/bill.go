package wxpay

import (
	"bytes"
	"context"
	"crypto/sha1" // WeChat specifies SHA1 in the signed trade bill manifest.
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type TradeBills interface {
	DownloadTradeBill(ctx context.Context, date string) (TradeBill, error)
}

// TradeBill contains a verified, uncompressed ALL transaction bill.
type TradeBill struct {
	Date, HashType, HashValue string
	Data                      []byte
}

var _ TradeBills = (*Client)(nil)

const maxBill = 32 << 20

// DownloadTradeBill takes a Beijing business date in YYYY-MM-DD format.
func (c *Client) DownloadTradeBill(ctx context.Context, date string) (TradeBill, error) {
	if err := c.ready(ctx); err != nil {
		return TradeBill{}, err
	}
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return TradeBill{}, ErrInput
	}
	var manifest struct {
		DownloadURL string `json:"download_url"`
		HashType    string `json:"hash_type"`
		HashValue   string `json:"hash_value"`
	}
	if err := c.call(ctx, "/bill/tradebill?bill_date="+date+"&bill_type=ALL", nil, &manifest); err != nil {
		return TradeBill{}, err
	}
	u, err := url.Parse(manifest.DownloadURL)
	if err != nil || u.Scheme != "https" || u.Host != "api.mch.weixin.qq.com" || u.User != nil ||
		u.EscapedPath() != "/v3/billdownload/file" || u.Fragment != "" || u.Query().Get("token") == "" {
		return TradeBill{}, ErrBill
	}
	digest := sha256.New()
	switch manifest.HashType {
	case "SHA1":
		digest = sha1.New()
	case "SHA256":
	default:
		return TradeBill{}, ErrBill
	}
	want, err := hex.DecodeString(manifest.HashValue)
	if err != nil || len(want) != digest.Size() {
		return TradeBill{}, ErrBill
	}
	// The binary download has no APIv3 response signature. Trust only bytes
	// matching the digest from the verified manifest; never expose the URL.
	resp, err := c.send(ctx, http.MethodGet, manifest.DownloadURL, nil)
	if err != nil {
		return TradeBill{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > maxBill {
		return TradeBill{}, ErrBill
	}
	data, err := io.ReadAll(io.TeeReader(http.MaxBytesReader(nil, resp.Body, maxBill), digest))
	if err != nil || len(data) == 0 || !bytes.Equal(digest.Sum(nil), want) {
		return TradeBill{}, ErrBill
	}
	return TradeBill{
		Date: date, HashType: manifest.HashType, HashValue: strings.ToLower(manifest.HashValue), Data: data,
	}, nil
}
