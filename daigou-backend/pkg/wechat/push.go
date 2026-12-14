package wechat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

var (
	ErrPushDisabled  = errors.New("wechat: subscription delivery disabled")
	ErrPushDenied    = errors.New("wechat: subscription not authorized")
	ErrPushRejected  = errors.New("wechat: subscription message rejected")
	ErrPushUnknown   = errors.New("wechat: subscription delivery unconfirmed")
	ErrPushTemporary = errors.New("wechat: subscription service temporarily unavailable")
)

// Push contains the actual WeChat template ID and field names, not a business code.
type Push struct {
	OpenID     string
	TemplateID string
	Page       string
	Data       map[string]string
}

// PushSender deliberately requires separate opt-in even when login is enabled.
type PushSender struct {
	client  *Client
	enabled bool
}

func NewPushSender(client *Client, enabled bool) *PushSender {
	return &PushSender{client: client, enabled: enabled}
}

func (s *PushSender) Enabled() bool {
	return s != nil && s.enabled && s.client != nil && s.client.httpClient != nil &&
		strings.TrimSpace(s.client.appID) != "" && strings.TrimSpace(s.client.secret) != ""
}

// Send returns nil only for explicit channel acceptance, never for an empty
// response. An ambiguous POST must not be repeated automatically.
func (s *PushSender) Send(ctx context.Context, p Push) error {
	if !s.Enabled() {
		return ErrPushDisabled
	}
	if strings.TrimSpace(p.OpenID) == "" || strings.TrimSpace(p.TemplateID) == "" || len(p.Data) == 0 {
		return ErrPushRejected
	}
	data := make(map[string]map[string]string, len(p.Data))
	for key, value := range p.Data {
		data[key] = map[string]string{"value": value}
	}
	body, err := json.Marshal(struct {
		To       string                       `json:"touser"`
		Template string                       `json:"template_id"`
		Page     string                       `json:"page,omitempty"`
		Data     map[string]map[string]string `json:"data"`
	}{p.OpenID, p.TemplateID, p.Page, data})
	if err != nil {
		return ErrPushRejected
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := s.client
	for range 2 {
		token, err := c.getToken(ctx)
		if err != nil {
			return errors.Join(ErrPushTemporary, err)
		}
		var result struct {
			ErrCode *int `json:"errcode"`
		}
		endpoint := "https://api.weixin.qq.com/cgi-bin/message/subscribe/send?access_token=" + url.QueryEscape(token.value)
		if err := c.request(ctx, http.MethodPost, endpoint, bytes.NewReader(body), &result); err != nil || result.ErrCode == nil {
			return ErrPushUnknown
		}
		switch code := *result.ErrCode; code {
		case 0:
			return nil
		case 40001, 40014, 42001:
			c.mu.Lock()
			if c.token == token {
				c.token = nil
			}
			c.mu.Unlock()
		case 43101:
			return ErrPushDenied
		case -1, 45009, 45011:
			return fmt.Errorf("%w: %d", ErrPushTemporary, code)
		default:
			return fmt.Errorf("%w: %d", ErrPushRejected, code)
		}
	}
	return ErrPushTemporary
}
