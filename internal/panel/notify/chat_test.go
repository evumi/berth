package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
)

const (
	discordURL  = "https://discord.com/api/webhooks/1234567890/discord-token-ABCD"
	feishuURL   = "https://open.feishu.cn/open-apis/bot/v2/hook/feishu-token-EFGH"
	dingtalkURL = "https://oapi.dingtalk.com/robot/send?access_token=dingtalk-token-IJKL"
	wecomURL    = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=wecom-key-MNOP"
)

func TestChatChannelValidation(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{})
	tests := []struct {
		name    string
		in      ChannelInput
		field   string // "" = accepted
		wantErr string
	}{
		{"discord ok", ChannelInput{Kind: "discord", URL: ptr(discordURL)}, "", ""},
		{"discord legacy host", ChannelInput{Kind: "discord", URL: ptr("https://discordapp.com/api/webhooks/1/tok")}, "", ""},
		{"discord versioned path and thread", ChannelInput{Kind: "discord", URL: ptr("https://discord.com/api/v10/webhooks/1/tok?thread_id=9")}, "", ""},
		{"discord signing secret ignored", ChannelInput{Kind: "discord", URL: ptr(discordURL), SigningSecret: ptr("ignored-secret")}, "", ""},
		{"discord http", ChannelInput{Kind: "discord", URL: ptr("http://discord.com/api/webhooks/1/tok")}, ".url", ""},
		{"discord other host", ChannelInput{Kind: "discord", URL: ptr("https://evil.example/api/webhooks/1/tok")}, ".url", ""},
		{"discord lookalike host", ChannelInput{Kind: "discord", URL: ptr("https://discord.com.evil.example/api/webhooks/1/tok")}, ".url", ""},
		{"discord credentials", ChannelInput{Kind: "discord", URL: ptr("https://u:p@discord.com/api/webhooks/1/tok")}, ".url", ""},
		{"discord port", ChannelInput{Kind: "discord", URL: ptr("https://discord.com:8443/api/webhooks/1/tok")}, ".url", ""},
		{"discord no token", ChannelInput{Kind: "discord", URL: ptr("https://discord.com/api/webhooks/1")}, ".url", ""},
		{"discord other api", ChannelInput{Kind: "discord", URL: ptr("https://discord.com/api/users/1/tok")}, ".url", ""},
		{"discord unknown query", ChannelInput{Kind: "discord", URL: ptr(discordURL + "?wait=true")}, ".url", ""},
		{"discord missing", ChannelInput{Kind: "discord"}, ".url", ""},
		{"feishu ok", ChannelInput{Kind: "feishu", URL: ptr(feishuURL)}, "", ""},
		{"feishu lark signed", ChannelInput{Kind: "feishu", URL: ptr("https://open.larksuite.com/open-apis/bot/v2/hook/tok"), SigningSecret: ptr("lark-signing-secret")}, "", ""},
		{"feishu bad secret", ChannelInput{Kind: "feishu", URL: ptr(feishuURL), SigningSecret: ptr("short")}, ".signing_secret", ""},
		{"feishu secret with space", ChannelInput{Kind: "feishu", URL: ptr(feishuURL), SigningSecret: ptr("has a space in it")}, ".signing_secret", ""},
		{"feishu other host", ChannelInput{Kind: "feishu", URL: ptr("https://open.feishu.example/open-apis/bot/v2/hook/tok")}, ".url", "open.feishu.cn"},
		{"feishu wrong path", ChannelInput{Kind: "feishu", URL: ptr("https://open.feishu.cn/open-apis/im/v1/messages")}, ".url", ""},
		{"feishu empty token", ChannelInput{Kind: "feishu", URL: ptr("https://open.feishu.cn/open-apis/bot/v2/hook/")}, ".url", ""},
		{"dingtalk ok", ChannelInput{Kind: "dingtalk", URL: ptr(dingtalkURL)}, "", ""},
		{"dingtalk signed", ChannelInput{Kind: "dingtalk", URL: ptr(dingtalkURL), SigningSecret: ptr("SECabcdef0123456789")}, "", ""},
		{"dingtalk no token", ChannelInput{Kind: "dingtalk", URL: ptr("https://oapi.dingtalk.com/robot/send")}, ".url", ""},
		{"dingtalk extra param", ChannelInput{Kind: "dingtalk", URL: ptr(dingtalkURL + "&sign=x")}, ".url", ""},
		{"dingtalk other host", ChannelInput{Kind: "dingtalk", URL: ptr("https://oapi.dingtalk.example/robot/send?access_token=x")}, ".url", ""},
		{"wecom ok", ChannelInput{Kind: "wecom", URL: ptr(wecomURL)}, "", ""},
		{"wecom no key", ChannelInput{Kind: "wecom", URL: ptr("https://qyapi.weixin.qq.com/cgi-bin/webhook/send?token=x")}, ".url", ""},
		{"wecom other path", ChannelInput{Kind: "wecom", URL: ptr("https://qyapi.weixin.qq.com/cgi-bin/message/send?key=x")}, ".url", ""},
		{"wecom fragment", ChannelInput{Kind: "wecom", URL: ptr(wecomURL + "#x")}, ".url", ""},
		{"wecom bad event", ChannelInput{Kind: "wecom", URL: ptr(wecomURL), Events: []string{"nope"}}, ".events", ""},
		{"wecom alert event", ChannelInput{Kind: "wecom", URL: ptr(wecomURL), Events: []string{UptimeDown, NodeDiskHigh}}, "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.n.Put(ctx, f.org, "", []ChannelInput{tc.in})
			if tc.field == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var ie *InputError
			if !errors.As(err, &ie) || !strings.HasSuffix(ie.Field, tc.field) || !errors.Is(err, core.ErrInvalid) {
				t.Fatalf("err = %v, want field %s", err, tc.field)
			}
			if !strings.Contains(ie.Msg, tc.wantErr) {
				t.Fatalf("msg %q does not mention %q", ie.Msg, tc.wantErr)
			}
			// Input values never echo back.
			if strings.Contains(ie.Msg, "/tok") || strings.Contains(ie.Msg, "=x") || tc.in.SigningSecret != nil && strings.Contains(ie.Msg, *tc.in.SigningSecret) {
				t.Fatalf("msg %q echoes the input", ie.Msg)
			}
		})
	}
}

func TestChatChannelSecretsSealed(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{})
	in := []ChannelInput{
		{Kind: "discord", URL: ptr(discordURL)},
		{Kind: "feishu", URL: ptr(feishuURL), SigningSecret: ptr("feishu-signing-secret")},
		{Kind: "dingtalk", URL: ptr(dingtalkURL), SigningSecret: ptr("SECdingtalk-signing")},
		{Kind: "wecom", URL: ptr(wecomURL), Target: "ignored"},
	}
	s, err := f.n.Put(ctx, f.org, "", in)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(s)
	for _, leak := range []string{"discord-token", "feishu-token", "dingtalk-token", "wecom-key", "signing", "discord.com", "feishu.cn", "dingtalk.com", "weixin"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("%s leaked: %s", leak, raw)
		}
	}
	want := []string{"ABCD", "EFGH", "IJKL", "MNOP"}
	for i, c := range s.Items {
		if c.SecretLast4 != want[i] || c.Target != "" {
			t.Fatalf("item %d = %+v", i, c)
		}
	}
	chans, _ := f.ms.Org(f.org).NotificationChannels(ctx)
	for _, c := range chans {
		if strings.Contains(string(c.SecretCipher), "token") || strings.Contains(string(c.SecretCipher), "signing") {
			t.Fatal("secret stored in plain text")
		}
	}
	// Re-PUT without secrets keeps them; an empty signing_secret clears it.
	keep := []ChannelInput{{ID: s.Items[1].ID, Kind: "feishu"}, {ID: s.Items[2].ID, Kind: "dingtalk", SigningSecret: ptr("")}}
	if _, err := f.n.Put(ctx, f.org, "", keep); err != nil {
		t.Fatal(err)
	}
	chans, _ = f.ms.Org(f.org).NotificationChannels(ctx)
	secs := map[string]channelSecret{}
	for _, c := range chans {
		pt, err := Open(ctx, f.box, f.org, "notify", c.ID, c.SecretCipher, c.SecretNonce)
		if err != nil {
			t.Fatal(err)
		}
		var sec channelSecret
		_ = json.Unmarshal(pt, &sec)
		secs[c.Kind] = sec
	}
	if secs["feishu"].URL != feishuURL || secs["feishu"].SigningSecret != "feishu-signing-secret" {
		t.Fatalf("feishu kept = %+v", secs["feishu"])
	}
	if secs["dingtalk"].URL != dingtalkURL || secs["dingtalk"].SigningSecret != "" {
		t.Fatalf("dingtalk = %+v", secs["dingtalk"])
	}
}

// platform is a fake of all four chat APIs behind one TLS server; the notifier's client dials it
// whatever host the URL names, so the real allowlisted URLs are used end to end.
type platform struct {
	mu     sync.Mutex
	reqs   []*http.Request
	bodies map[string][]byte // by host
	answer func(host string) (int, string)
	srv    *httptest.Server
}

func newPlatform(t *testing.T, f *fixture) *platform {
	p := &platform{bodies: map[string][]byte{}, answer: func(host string) (int, string) {
		switch host {
		case "discord.com":
			return http.StatusNoContent, ""
		case "open.feishu.cn":
			return 200, `{"code":0,"msg":"success","data":{}}`
		}
		return 200, `{"errcode":0,"errmsg":"ok"}`
	}}
	p.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.reqs = append(p.reqs, r)
		p.bodies[r.Host] = b
		answer := p.answer
		p.mu.Unlock()
		code, body := answer(r.Host)
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(p.srv.Close)
	addr := p.srv.Listener.Addr().String()
	f.n.http = &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			},
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return p
}

func (p *platform) req(host string) (*http.Request, map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.reqs {
		if r.Host == host {
			var m map[string]any
			_ = json.Unmarshal(p.bodies[host], &m)
			return r, m
		}
	}
	return nil, nil
}

func (p *platform) count() int { p.mu.Lock(); defer p.mu.Unlock(); return len(p.reqs) }

func TestChatChannelsDeliver(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	f := setup(t, Config{Now: func() time.Time { return now }})
	p := newPlatform(t, f)
	feishuSecret, dingSecret := "feishu-signing-secret", "SECdingtalk-signing"
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
		{Kind: "discord", URL: ptr(discordURL)},
		{Kind: "feishu", URL: ptr(feishuURL), SigningSecret: ptr(feishuSecret)},
		{Kind: "dingtalk", URL: ptr(dingtalkURL), SigningSecret: ptr(dingSecret)},
		{Kind: "wecom", URL: ptr(wecomURL), Events: []string{HTTPErrors}},
	}); err != nil {
		t.Fatal(err)
	}
	f.n.Notify(Event{Kind: DeploymentFailed, OrgID: f.org, Project: "shop", Service: "web", Environment: "production", DeploymentID: "dep_1",
		Detail: "build exited with code 1"})
	f.n.Wait()
	if p.count() != 3 {
		t.Fatalf("requests = %d (wecom is not subscribed to deployment.failed)", p.count())
	}
	title := "Deployment failed: shop / web (production)"

	r, m := p.req("discord.com")
	if r == nil || r.URL.Path != "/api/webhooks/1234567890/discord-token-ABCD" || r.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("discord request %v", r)
	}
	embed := m["embeds"].([]any)[0].(map[string]any)
	if embed["title"] != title || !strings.Contains(embed["description"].(string), "build exited") || embed["color"].(float64) != 0xE5484D {
		t.Fatalf("discord embed %v", embed)
	}
	if am := m["allowed_mentions"].(map[string]any); len(am["parse"].([]any)) != 0 {
		t.Fatalf("discord mentions %v", am)
	}

	r, m = p.req("open.feishu.cn")
	if r == nil || r.URL.Path != "/open-apis/bot/v2/hook/feishu-token-EFGH" || m["msg_type"] != "interactive" {
		t.Fatalf("feishu %v %v", r, m)
	}
	ts := "1793952000" // now in unix seconds
	mac := hmac.New(sha256.New, []byte(ts+"\n"+feishuSecret))
	if m["timestamp"] != ts || m["sign"] != base64.StdEncoding.EncodeToString(mac.Sum(nil)) || m["sign"] != FeishuSign(feishuSecret, ts) {
		t.Fatalf("feishu signature %v %v", m["timestamp"], m["sign"])
	}
	card := m["card"].(map[string]any)
	header := card["header"].(map[string]any)
	if header["template"] != "red" || header["title"].(map[string]any)["content"] != title {
		t.Fatalf("feishu header %v", header)
	}

	r, m = p.req("oapi.dingtalk.com")
	if r == nil || r.URL.Path != "/robot/send" {
		t.Fatalf("dingtalk %v", r)
	}
	q := r.URL.Query()
	tsMs := "1793952000000"
	dmac := hmac.New(sha256.New, []byte(dingSecret))
	dmac.Write([]byte(tsMs + "\n" + dingSecret))
	wantSign := base64.StdEncoding.EncodeToString(dmac.Sum(nil))
	if q.Get("access_token") != "dingtalk-token-IJKL" || q.Get("timestamp") != tsMs || q.Get("sign") != wantSign || wantSign != DingTalkSign(dingSecret, tsMs) {
		t.Fatalf("dingtalk query %v", q)
	}
	// The sign is URL-encoded in the raw query (base64 has + / =).
	if strings.ContainsAny(strings.SplitN(r.URL.RawQuery, "sign=", 2)[1], "+/=") && strings.Contains(wantSign, "+") {
		t.Fatalf("dingtalk sign not encoded: %s", r.URL.RawQuery)
	}
	md := m["markdown"].(map[string]any)
	if m["msgtype"] != "markdown" || md["title"] != title || !strings.Contains(md["text"].(string), "#### ") || !strings.Contains(md["text"].(string), "\n\nReason: build exited") {
		t.Fatalf("dingtalk body %v", m)
	}

	// WeCom gets the alert it subscribed to, resolved = green ("info").
	f.n.Notify(Event{Kind: HTTPErrors, OrgID: f.org, Project: "shop", Service: "web", Environment: "production", State: StateResolved, Value: 0, Threshold: 5})
	f.n.Wait()
	r, m = p.req("qyapi.weixin.qq.com")
	if r == nil || r.URL.Query().Get("key") != "wecom-key-MNOP" || m["msgtype"] != "markdown" {
		t.Fatalf("wecom %v %v", r, m)
	}
	content := m["markdown"].(map[string]any)["content"].(string)
	if !strings.HasPrefix(content, `**<font color="info">Resolved: High 5xx rate`) {
		t.Fatalf("wecom content %q", content)
	}
}

func TestChatChannelsErrorCodes(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{Retries: 3})
	p := newPlatform(t, f)
	tests := []struct {
		kind, url, host, answer string
		status                  int
		attempts                int
		wantErr                 string
	}{
		{"feishu", feishuURL, "open.feishu.cn", `{"code":19021,"msg":"sign match fail for feishu-token-EFGH"}`, 200, 1, "feishu answered code 19021"},
		{"feishu", feishuURL, "open.feishu.cn", `{"StatusCode":0,"StatusMessage":"success"}`, 200, 1, ""},
		{"feishu", feishuURL, "open.feishu.cn", `{"code":11232,"msg":"frequency limited"}`, 200, 3, "code 11232"},
		{"dingtalk", dingtalkURL, "oapi.dingtalk.com", `{"errcode":310000,"errmsg":"keywords not in content"}`, 200, 1, "dingtalk answered code 310000"},
		{"dingtalk", dingtalkURL, "oapi.dingtalk.com", `{"errcode":130101,"errmsg":"send too fast"}`, 200, 3, "code 130101"},
		{"wecom", wecomURL, "qyapi.weixin.qq.com", `{"errcode":93000,"errmsg":"invalid webhook url, key wecom-key-MNOP"}`, 200, 1, "wecom answered code 93000"},
		{"wecom", wecomURL, "qyapi.weixin.qq.com", `not json`, 200, 3, "not JSON"},
		{"discord", discordURL, "discord.com", `{"message":"Unknown Webhook"}`, 404, 1, "target answered 404"},
		{"discord", discordURL, "discord.com", ``, 429, 3, "target answered 429"},
		{"wecom", wecomURL, "qyapi.weixin.qq.com", ``, 502, 3, "target answered 502"},
	}
	for _, tc := range tests {
		t.Run(tc.kind+" "+tc.answer, func(t *testing.T) {
			s, err := f.n.Put(ctx, f.org, "", []ChannelInput{{Kind: tc.kind, URL: ptr(tc.url)}})
			if err != nil {
				t.Fatal(err)
			}
			p.mu.Lock()
			p.reqs = nil
			p.answer = func(string) (int, string) { return tc.status, tc.answer }
			p.mu.Unlock()
			err = f.n.deliver(ctx, Event{Kind: NodeOffline, OrgID: f.org, Node: "edge-1"})
			if p.count() != tc.attempts {
				t.Fatalf("attempts = %d, want %d", p.count(), tc.attempts)
			}
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), s.Items[0].ID) {
				t.Fatalf("err = %v", err)
			}
			for _, leak := range []string{"feishu-token-EFGH", "wecom-key-MNOP", "https://"} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("err leaks %q: %v", leak, err)
				}
			}
		})
	}
}

func TestClip(t *testing.T) {
	long := strings.Repeat("部署失败", 3000)
	if got := clipRunes(long, discordDescMax); utf8.RuneCountInString(got) != discordDescMax || !strings.HasSuffix(got, "…") {
		t.Fatalf("clipRunes len %d", utf8.RuneCountInString(got))
	}
	if got := clipBytes(long, wecomContentMax); len(got) > wecomContentMax || !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
		t.Fatalf("clipBytes len %d valid %v", len(got), utf8.ValidString(got))
	}
	if clipBytes("short", 10) != "short" || clipRunes("short", 10) != "short" {
		t.Fatal("short strings changed")
	}
}

func TestChatLongMessagesStayWithinLimits(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{})
	p := newPlatform(t, f)
	if _, err := f.n.Put(ctx, f.org, "zh", []ChannelInput{{Kind: "wecom", URL: ptr(wecomURL)}, {Kind: "discord", URL: ptr(discordURL)}}); err != nil {
		t.Fatal(err)
	}
	f.n.Notify(Event{Kind: BackupFailed, OrgID: f.org, Service: "pg", Detail: strings.Repeat("错误", 5000)})
	f.n.Wait()
	_, m := p.req("qyapi.weixin.qq.com")
	if c := m["markdown"].(map[string]any)["content"].(string); len(c) > wecomContentMax {
		t.Fatalf("wecom content %d bytes", len(c))
	}
	_, m = p.req("discord.com")
	if d := m["embeds"].([]any)[0].(map[string]any)["description"].(string); utf8.RuneCountInString(d) > discordDescMax {
		t.Fatalf("discord description %d chars", utf8.RuneCountInString(d))
	}
}
