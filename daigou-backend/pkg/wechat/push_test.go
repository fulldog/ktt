package wechat

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestPushSender(t *testing.T) {
	p := Push{OpenID: "recipient", TemplateID: "template", Page: "pages/home", Data: map[string]string{"thing1": "开团"}}
	for _, tc := range []struct {
		name, body string
		want       error
	}{
		{"accepted", `{"errcode":0}`, nil},
		{"denied", `{"errcode":43101}`, ErrPushDenied},
		{"busy", `{"errcode":-1}`, ErrPushTemporary},
		{"invalid", `{"errcode":47003,"errmsg":"private"}`, ErrPushRejected},
		{"empty", `{}`, ErrPushUnknown},
		{"malformed", `not-json`, ErrPushUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, tokens int
			c := mockClient(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/cgi-bin/token" {
					tokens++
					return reply(tokenJSON)
				}
				posts++
				if r.Method != http.MethodPost || r.URL.Path != "/cgi-bin/message/subscribe/send" ||
					r.URL.Query().Get("access_token") != "test-token+&" {
					t.Fatal("unexpected send endpoint")
				}
				var body struct {
					To       string                       `json:"touser"`
					Template string                       `json:"template_id"`
					Page     string                       `json:"page"`
					Data     map[string]map[string]string `json:"data"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.To != p.OpenID ||
					body.Template != p.TemplateID || body.Page != p.Page || body.Data["thing1"]["value"] != "开团" {
					t.Fatalf("unexpected body: %+v (%v)", body, err)
				}
				if posts == 1 {
					return reply(`{"errcode":42001}`)
				}
				return reply(tc.body)
			})
			err := NewPushSender(c, true).Send(context.Background(), p)
			if !errors.Is(err, tc.want) || posts != 2 || tokens != 2 || (err != nil && strings.Contains(err.Error(), "private")) {
				t.Fatalf("err=%v posts=%d tokens=%d", err, posts, tokens)
			}
		})
	}
}

func TestPushOffByDefault(t *testing.T) {
	c := mockClient(t, func(r *http.Request) (*http.Response, error) {
		t.Fatal("disabled sender tried to connect")
		return nil, nil
	})
	for _, s := range []*PushSender{nil, {}, NewPushSender(c, false), NewPushSender(nil, true), NewPushSender(&Client{}, true)} {
		if err := s.Send(context.Background(), Push{}); !errors.Is(err, ErrPushDisabled) {
			t.Fatalf("disabled sender returned %v", err)
		}
	}
}
