package wechat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	return f(r)
}

const (
	tokenJSON = `{"access_token":"test-token+&","expires_in":7200}`
	phoneJSON = `{"errcode":0,"phone_info":{"phoneNumber":"13800000000","watermark":{"appid":"test-app"}}}`
)

func mockClient(t *testing.T, handler transportFunc) *Client {
	t.Helper()
	c := New("test-app", "test-secret+&")
	c.httpClient.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "api.weixin.qq.com" {
			t.Error("unexpected endpoint")
		}
		if _, ok := r.Context().Deadline(); !ok {
			t.Error("request is missing a deadline")
		}
		return handler(r)
	})
	return c
}

func reply(body string) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestExchange(t *testing.T) {
	const code = `a+&"b`
	var tokenCalls int
	c := mockClient(t, func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/sns/jscode2session":
			if r.Method != "GET" || q.Get("appid") != "test-app" || q.Get("secret") != "test-secret+&" ||
				q.Get("grant_type") != "authorization_code" || q.Get("js_code") != code {
				t.Error("incorrect login request")
			}
			return reply(`{"openid":"user-id","session_key":"must-not-return"}`)
		case "/cgi-bin/token":
			tokenCalls++
			if r.Method != "GET" || q.Get("appid") != "test-app" || q.Get("secret") != "test-secret+&" ||
				q.Get("grant_type") != "client_credential" {
				t.Error("incorrect token request")
			}
			return reply(tokenJSON)
		case "/wxa/business/getuserphonenumber":
			var body map[string]string
			if r.Method != "POST" || q.Get("access_token") != "test-token+&" || len(q) != 1 ||
				r.Header.Get("Content-Type") != "application/json" ||
				json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["code"] != code {
				t.Error("incorrect phone request")
			}
			return reply(phoneJSON)
		default:
			t.Fatal("unexpected path")
			return nil, nil
		}
	})
	ctx := context.Background()
	if id, err := c.Login(ctx, code); err != nil || id != "user-id" {
		t.Fatalf("Login = %q, %v", id, err)
	}
	for range 2 {
		if number, err := c.Phone(ctx, code); err != nil || number != "13800000000" {
			t.Fatalf("Phone = %q, %v", number, err)
		}
	}
	if tokenCalls != 1 {
		t.Fatalf("expected a cached token, got %d requests", tokenCalls)
	}
	c.token.expires = time.Now().Add(-time.Second)
	if _, err := c.Phone(ctx, code); err != nil || tokenCalls != 2 {
		t.Fatalf("expired token: calls = %d, err = %v", tokenCalls, err)
	}
}

func TestChannelErrors(t *testing.T) {
	for _, tc := range []struct {
		name, stage, body string
		invalid           bool
	}{
		{"invalid login", "login", `{"errcode":40029,"errmsg":"private"}`, true},
		{"used login", "login", `{"errcode":40163}`, true},
		{"expired login", "login", `{"errcode":42003}`, true},
		{"rate limit", "login", `{"errcode":45011,"errmsg":"private"}`, false},
		{"missing openid", "login", `{"session_key":"private"}`, false},
		{"bad JSON", "login", `{"openid":"private"} garbage`, false},
		{"oversized", "login", `{"openid":"private"}` + strings.Repeat(" ", maxResponse), false},
		{"bad token credentials", "token", `{"errcode":40029,"errmsg":"private"}`, false},
		{"missing ttl", "token", `{"access_token":"private"}`, false},
		{"invalid phone", "phone", `{"errcode":40029}`, true},
		{"used phone", "phone", `{"errcode":40163}`, true},
		{"missing number", "phone", `{"errcode":0,"phone_info":{}}`, false},
		{"wrong app", "phone", `{"phone_info":{"phoneNumber":"private","watermark":{"appid":"other"}}}`, false},
		{"busy", "phone", `{"errcode":-1,"errmsg":"private"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := mockClient(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/cgi-bin/token" && tc.stage == "phone" {
					return reply(tokenJSON)
				}
				return reply(tc.body)
			})
			exchange := c.Phone
			if tc.stage == "login" {
				exchange = c.Login
			}
			value, err := exchange(context.Background(), "test-code")
			if value != "" || err == nil || errors.Is(err, ErrInvalidCode) != tc.invalid || strings.Contains(err.Error(), "private") {
				t.Fatalf("unexpected result: %q, %v", value, err)
			}
		})
	}
}

func TestRejectRedirectAndSanitizeErrors(t *testing.T) {
	for _, mode := range []string{"redirect", "http error", "network error"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			c := mockClient(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if mode == "network error" {
					return nil, fmt.Errorf("private error at %s", r.URL)
				}
				resp, _ := reply(`{"errcode":40029,"errmsg":"private"}`)
				resp.StatusCode = http.StatusBadGateway
				if mode == "redirect" && calls == 1 {
					resp.StatusCode = http.StatusTemporaryRedirect
					resp.Header.Set("Location", "https://example.invalid/")
				}
				return resp, nil
			})
			_, err := c.Login(context.Background(), "private")
			var urlErr *url.Error
			if calls != 1 || err == nil || errors.Is(err, ErrInvalidCode) || errors.As(err, &urlErr) ||
				strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "test-secret") {
				t.Fatalf("unexpected error or redirect: calls = %d, err = %v", calls, err)
			}
		})
	}
}

func TestTokenRejectionRetriesOnce(t *testing.T) {
	for _, tc := range []struct {
		name, second string
		success      bool
	}{
		{"refreshed", `{"errcode":0,"phone_info":{"purePhoneNumber":"13800000000"}}`, true},
		{"still rejected", `{"errcode":40014}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tokens, phones int
			c := mockClient(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/cgi-bin/token" {
					tokens++
					return reply(fmt.Sprintf(`{"access_token":"t%d","expires_in":7200}`, tokens))
				}
				phones++
				if r.URL.Query().Get("access_token") != fmt.Sprintf("t%d", phones) {
					t.Error("stale token")
				}
				if phones == 1 {
					return reply(`{"errcode":42001}`)
				}
				return reply(tc.second)
			})
			number, err := c.Phone(context.Background(), "test-code")
			if tokens != 2 || phones != 2 || (err == nil) != tc.success || errors.Is(err, ErrInvalidCode) ||
				(number == "13800000000") != tc.success {
				t.Fatalf("tokens = %d, phones = %d, number = %q, err = %v", tokens, phones, number, err)
			}
		})
	}
}

func TestConcurrentRefreshAndCancellation(t *testing.T) {
	var tokens atomic.Int32
	started := make(chan struct{})
	c := mockClient(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/cgi-bin/token" {
			if tokens.Add(1) == 1 {
				close(started)
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return reply(tokenJSON)
		}
		return reply(phoneJSON)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	leader := make(chan error, 1)
	go func() {
		_, err := c.Phone(ctx, "first")
		leader <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("token request did not start")
	}
	waitCtx, stop := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer stop()
	if _, err := c.Phone(waitCtx, "waiting"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting caller: %v", err)
	}
	const n = 20
	results := make(chan error, n)
	for i := range n {
		go func() {
			_, err := c.Phone(context.Background(), fmt.Sprint(i))
			results <- err
		}()
	}
	cancel()
	if err := <-leader; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller: %v", err)
	}
	for range n {
		if err := <-results; err != nil {
			t.Fatalf("independent caller failed: %v", err)
		}
	}
	if tokens.Load() != 2 {
		t.Fatalf("expected one cancelled and one shared refresh, got %d", tokens.Load())
	}
}
