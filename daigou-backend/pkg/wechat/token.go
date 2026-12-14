package wechat

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type accessToken struct {
	value   string
	expires time.Time
}

type tokenRefresh struct {
	done chan struct{}
	err  error
}

func (c *Client) getToken(ctx context.Context) (*accessToken, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		if token := c.token; token != nil && time.Now().Before(token.expires) {
			c.mu.Unlock()
			return token, nil
		}
		if pending := c.refresh; pending != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-pending.done:
				if pending.err != nil {
					return nil, pending.err
				}
				continue
			}
		}
		pending := &tokenRefresh{done: make(chan struct{})}
		c.refresh = pending
		c.mu.Unlock()

		token, err := c.fetchToken(ctx)
		c.mu.Lock()
		c.token = token
		// A cancelled refresher must not cancel unrelated callers waiting for it.
		if ctx.Err() == nil {
			pending.err = err
		}
		c.refresh = nil
		close(pending.done)
		c.mu.Unlock()
		return token, err
	}
}

func (c *Client) fetchToken(ctx context.Context) (*accessToken, error) {
	q := url.Values{
		"grant_type": {"client_credential"},
		"appid":      {c.appID},
		"secret":     {c.secret},
	}
	var result struct {
		ErrCode   int    `json:"errcode"`
		Token     string `json:"access_token"`
		ExpiresIn int64  `json:"expires_in"`
	}
	start := time.Now()
	if err := c.request(ctx, http.MethodGet, tokenURL+"?"+q.Encode(), nil, &result); err != nil {
		return nil, err
	}
	// This endpoint uses app credentials, never the user's authorization code.
	if result.ErrCode != 0 || strings.TrimSpace(result.Token) == "" || result.ExpiresIn <= 0 {
		return nil, errUpstream
	}
	ttl := time.Duration(min(result.ExpiresIn, 86400)) * time.Second
	expires := start.Add(ttl - min(ttl/10, 5*time.Minute))
	if !time.Now().Before(expires) {
		return nil, errUpstream
	}
	return &accessToken{value: result.Token, expires: expires}, nil
}
