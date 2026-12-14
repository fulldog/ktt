package wechat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	loginURL = "https://api.weixin.qq.com/sns/jscode2session"
	tokenURL = "https://api.weixin.qq.com/cgi-bin/token"
	phoneURL = "https://api.weixin.qq.com/wxa/business/getuserphonenumber"

	timeout     = 5 * time.Second
	maxResponse = 64 << 10
)

// ErrInvalidCode means WeChat explicitly rejected the user's one-time code.
var ErrInvalidCode = errors.New("wechat: invalid, expired or used authorization code")

var errUpstream = errors.New("wechat: request failed or invalid response")

// Client is safe for concurrent use. Reuse one client per mini program.
type Client struct {
	appID, secret string
	httpClient    *http.Client

	mu      sync.Mutex
	token   *accessToken
	refresh *tokenRefresh
}

// New creates a mini program client without making a network request.
func New(appID, secret string) *Client {
	return &Client{
		appID:  appID,
		secret: secret,
		httpClient: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// Login exchanges a wx.login code for the user's OpenID.
func (c *Client) Login(ctx context.Context, code string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	q := url.Values{
		"appid":      {c.appID},
		"secret":     {c.secret},
		"js_code":    {code},
		"grant_type": {"authorization_code"},
	}
	var result struct {
		ErrCode int    `json:"errcode"`
		OpenID  string `json:"openid"`
	}
	if err := c.request(ctx, http.MethodGet, loginURL+"?"+q.Encode(), nil, &result); err != nil {
		return "", err
	}
	return authorizationResult(result.ErrCode, result.OpenID)
}

// Phone exchanges a getPhoneNumber code for the authorized phone number.
func (c *Client) Phone(ctx context.Context, code string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	body, err := json.Marshal(map[string]string{"code": code})
	if err != nil {
		return "", errUpstream
	}
	for range 2 {
		token, err := c.getToken(ctx)
		if err != nil {
			return "", err
		}
		var result struct {
			ErrCode   int `json:"errcode"`
			PhoneInfo struct {
				Number     string `json:"phoneNumber"`
				PureNumber string `json:"purePhoneNumber"`
				Watermark  struct {
					AppID string `json:"appid"`
				} `json:"watermark"`
			} `json:"phone_info"`
		}
		endpoint := phoneURL + "?access_token=" + url.QueryEscape(token.value)
		if err := c.request(ctx, http.MethodPost, endpoint, bytes.NewReader(body), &result); err != nil {
			return "", err
		}
		switch result.ErrCode {
		case 40001, 40014, 42001:
			// Retry only an explicit token rejection, never an ambiguous POST failure.
			c.mu.Lock()
			if c.token == token {
				c.token = nil
			}
			c.mu.Unlock()
			continue
		}
		info := result.PhoneInfo
		if id := info.Watermark.AppID; id != "" && id != c.appID {
			return "", errUpstream
		}
		if info.Number == "" {
			info.Number = info.PureNumber
		}
		return authorizationResult(result.ErrCode, info.Number)
	}
	return "", errUpstream
}

func authorizationResult(errCode int, value string) (string, error) {
	switch errCode {
	case 40029, 40163, 42003:
		return "", ErrInvalidCode
	case 0:
		if strings.TrimSpace(value) != "" {
			return value, nil
		}
	}
	return "", errUpstream
}

func (c *Client) request(ctx context.Context, method, endpoint string, body io.Reader, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return errUpstream
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Transport errors can include the full URL, including secret or access_token.
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errUpstream
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errUpstream
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || len(data) > maxResponse || json.Unmarshal(data, out) != nil {
		return errUpstream
	}
	return nil
}
