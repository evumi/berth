package notify

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
)

// fakeTelegram records Bot API calls by method. refuse answers a method with that status (once
// per entry in fail, or always through refuse); sends return increasing message ids.
type fakeTelegram struct {
	mu     sync.Mutex
	calls  []string
	bodies []map[string]any
	refuse map[string]int
	fail   map[string][]tgFail
	nextID int64
	srv    *httptest.Server
}

type tgFail struct {
	code int
	desc string
}

func newFakeTelegram(t *testing.T, refuse map[string]int) *fakeTelegram {
	ft := &fakeTelegram{refuse: refuse, fail: map[string][]tgFail{}, nextID: 100}
	ft.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		ft.mu.Lock()
		ft.calls = append(ft.calls, method)
		ft.bodies = append(ft.bodies, m)
		f := tgFail{code: ft.refuse[method], desc: "Bad Request: refused"}
		if q := ft.fail[method]; len(q) > 0 {
			f, ft.fail[method] = q[0], q[1:]
		}
		ft.nextID++
		id := ft.nextID
		ft.mu.Unlock()
		if f.code != 0 {
			w.WriteHeader(f.code)
			b, _ := json.Marshal(map[string]any{"ok": false, "error_code": f.code, "description": f.desc})
			_, _ = w.Write(b)
			return
		}
		if strings.HasPrefix(method, "send") {
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, id)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}))
	t.Cleanup(ft.srv.Close)
	return ft
}

func (ft *fakeTelegram) failNext(method string, code int, desc string) {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	ft.fail[method] = append(ft.fail[method], tgFail{code, desc})
}

func (ft *fakeTelegram) reset() {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	ft.calls, ft.bodies = nil, nil
}

func (ft *fakeTelegram) snapshot() ([]string, []map[string]any) {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return append([]string(nil), ft.calls...), append([]map[string]any(nil), ft.bodies...)
}

// The template must stay inside Telegram's limits, counted the way the server counts them.
func TestWidgetHTMLWithinTelegramLimits(t *testing.T) {
	if len(widgetHTML) > 32768 || !utf8.ValidString(widgetHTML) || strings.ContainsRune(widgetHTML, 0) {
		t.Fatalf("widget html: %d bytes, valid=%v", len(widgetHTML), utf8.ValidString(widgetHTML))
	}
	var buf bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&buf, zlib.BestCompression)
	_, _ = zw.Write([]byte(widgetHTML))
	_ = zw.Close()
	// Go's deflate differs from the server's zlib by a few dozen bytes: keep a margin.
	if buf.Len() > 3584 {
		t.Fatalf("compressed widget = %d bytes (limit 4096)", buf.Len())
	}
	for _, banned := range []string{"<script src", "<link", "@import", "fetch(", "XMLHttpRequest", "url(http"} {
		if strings.Contains(widgetHTML, banned) {
			t.Fatalf("widget uses %q, which Telegram removes or refuses", banned)
		}
	}
}

func TestPrivateChat(t *testing.T) {
	for target, want := range map[string]bool{"42": true, "123456789012": true, "-42": false, "-1001234": false, "@ops": false, "0": false, "": false, "4x": false} {
		if privateChat(target) != want {
			t.Errorf("privateChat(%q) = %v", target, !want)
		}
	}
}

func TestWidgetDataFitsBudget(t *testing.T) {
	long := strings.Repeat("服务名很长", 120)
	events := []Event{
		{Kind: DeploymentFailed, OrgID: "org_1", Project: long, Service: long, Environment: long, DeploymentID: "dep_1", ServiceID: "svc_1", Detail: strings.Repeat("原因非常长。", 300)},
		{Kind: HTTPErrors, OrgID: "org_1", Project: "shop", Service: "web", State: StateFiring, Value: 12.5, Threshold: 5, Window: 5 * time.Minute},
		{Kind: UptimeDown, OrgID: "org_1", Monitor: long, Hostname: long, State: StateResolved, Value: 3},
		{Kind: "future.kind", OrgID: "org_1"},
	}
	for _, e := range events {
		for _, lang := range []string{"zh", "en"} {
			s := widgetFor(lang, e, "https://berth.example.com/o/org_1/alerts").encode()
			if len(s) > widgetDataMax {
				t.Fatalf("%s/%s: %d bytes", e.Kind, lang, len(s))
			}
			var d widgetData
			if err := json.Unmarshal([]byte(s), &d); err != nil || d.V != 1 || d.T == "" {
				t.Fatalf("%s/%s: %s %v", e.Kind, lang, s, err)
			}
		}
	}
}

func TestWidgetCards(t *testing.T) {
	d := widgetFor("en", Event{Kind: ServiceCPUHigh, Project: "shop", Service: "web", Environment: "staging", State: StateResolved, Value: 41, Threshold: 80, Window: time.Hour}, "")
	if d.T != "ok" || d.B != "Resolved" || d.H != "shop / web" || d.E != "CPU use · staging" || d.M == nil || d.M.A != "41.0%" || d.M.B != "Threshold 80.0%" || d.U != "" || d.C != "" {
		t.Fatalf("cpu card = %+v", d)
	}
	d = widgetFor("zh", Event{Kind: CertExpiring, Hostname: "shop.example.com", Days: 6}, "https://p.example/x")
	if d.T != "warn" || d.B != "6 天后过期" || d.H != "shop.example.com" || d.E != "证书" || len(d.F) != 0 || d.C != "在 Berth 中查看" {
		t.Fatalf("cert card = %+v", d)
	}
	for kind, want := range map[string][2]string{DeploymentRunning: {"run", "Deploying"}, DeploymentLive: {"ok", "Live"},
		DeploymentFailed: {"bad", "Failed"}, DeploymentCancelled: {"info", "Cancelled"}} {
		d = widgetFor("en", Event{Kind: kind, Service: "web", DeploymentID: "dep_9"}, "")
		if d.T != want[0] || d.B != want[1] || d.E != "Deployment · production" || d.F[0] != [2]string{"Deployment ID", "dep_9"} {
			t.Fatalf("%s card = %+v", kind, d)
		}
	}
	d = widgetFor("en", Event{Kind: HTTPErrors, Service: "web", State: StateReminder, Value: 9, Threshold: 5}, "")
	if d.T != "bad" || d.B != "Still firing" {
		t.Fatalf("reminder card = %+v", d)
	}
}

func TestWidgetLink(t *testing.T) {
	dep := Event{Kind: DeploymentFailed, OrgID: "org_1", ServiceID: "svc_1", DeploymentID: "dep_1"}
	cases := []struct {
		base string
		e    Event
		want string
	}{
		{"https://berth.example.com/", dep, "https://berth.example.com/o/org_1/services/svc_1/deployments/dep_1"},
		{"https://example.com/panel", Event{Kind: NodeOffline, OrgID: "org_1"}, "https://example.com/panel/o/org_1/nodes"},
		{"https://b.example", Event{Kind: HTTPErrors, OrgID: "org_1", ServiceID: "svc_1", State: StateFiring}, "https://b.example/o/org_1/alerts"},
		{"https://b.example", Event{Kind: ErrorNew, OrgID: "org_1", ServiceID: "svc_1", ErrorIssueID: "err_abc", State: StateFiring}, "https://b.example/o/org_1/services/svc_1/otel?tab=errors&issue=err_abc"},
		{"https://b.example", Event{Kind: ErrorSpike, OrgID: "org_1", ServiceID: "svc_1", State: StateFiring}, "https://b.example/o/org_1/services/svc_1/otel?tab=errors"},
		{"https://b.example", Event{Kind: UptimeDown, OrgID: "org_1", State: StateFiring}, "https://b.example/o/org_1/uptime"},
		{"https://b.example", Event{Kind: CertFailed, OrgID: "org_1"}, ""}, // no service to open
		{"http://127.0.0.1:8080", dep, ""}, // Telegram opens https only
		{"https://t.me", dep, ""},
		{"https://u:p@b.example", dep, ""},
		{"", dep, ""},
		{"https://b.example/" + strings.Repeat("x", 250), dep, ""}, // over 256 characters
	}
	for _, c := range cases {
		if got := widgetLink(c.base, c.e); got != c.want {
			t.Errorf("widgetLink(%q, %s) = %q, want %q", c.base, c.e.Kind, got, c.want)
		}
	}
}

func TestCaptionTruncatesUTF16(t *testing.T) {
	c := caption("标题", strings.Repeat("😀", 2000))
	if n := len(utf16.Encode([]rune(c))); n > captionMax || !strings.HasSuffix(c, "…") || !utf8.ValidString(c) {
		t.Fatalf("caption %d units", n)
	}
	if c := caption("t", "m"); c != "t\nm" {
		t.Fatalf("short caption %q", c)
	}
}

func TestTelegramWidgetDelivery(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{Retries: 1})
	ft := newFakeTelegram(t, nil)
	f.n.cfg.TelegramAPI = ft.srv.URL
	f.n.PanelURL = func() string { return "https://berth.example.com" }
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
		{Kind: "telegram", BotToken: new("123456:telegram-bot-token-WXYZ"), Target: "424242", Format: FormatWidget},
		{Kind: "telegram", BotToken: new("123456:telegram-bot-token-WXYZ"), Target: "-1001234", Format: FormatWidget},
		{Kind: "telegram", BotToken: new("123456:telegram-bot-token-WXYZ"), Target: "@ops_channel", Format: FormatWidget},
		{Kind: "telegram", BotToken: new("123456:telegram-bot-token-WXYZ"), Target: "777", Format: FormatText},
	}); err != nil {
		t.Fatal(err)
	}
	f.n.Notify(Event{Kind: DeploymentFailed, OrgID: f.org, Project: "shop", Service: "web", ServiceID: "svc_1", Environment: "production",
		DeploymentID: "dep_1", Detail: "health check failed"})
	f.n.Wait()
	calls, bodies := ft.snapshot()
	if len(calls) != 4 {
		t.Fatalf("calls = %v", calls)
	}
	byChat := map[string]string{}
	for i, c := range calls {
		byChat[bodies[i]["chat_id"].(string)] = c
	}
	// Only the private chat gets a widget; groups and channels silently get text.
	want := map[string]string{"424242": "sendWidget", "-1001234": "sendMessage", "@ops_channel": "sendMessage", "777": "sendMessage"}
	for chat, m := range want {
		if byChat[chat] != m {
			t.Fatalf("chat %s got %s, want %s (calls %v)", chat, byChat[chat], m, calls)
		}
	}
	for i, c := range calls {
		if c != "sendWidget" {
			continue
		}
		b := bodies[i]
		if b["html"] != widgetHTML || !strings.HasPrefix(b["caption"].(string), "Deployment failed: shop / web (production)\n") {
			t.Fatalf("widget body %v", b)
		}
		var d widgetData
		if err := json.Unmarshal([]byte(b["public_data"].(string)), &d); err != nil {
			t.Fatal(err)
		}
		if d.B != "Failed" || d.T != "bad" || d.R != "health check failed" || d.U != "https://berth.example.com/o/"+f.org+"/services/svc_1/deployments/dep_1" {
			t.Fatalf("public_data %+v", d)
		}
	}
}

// A widget Telegram refuses (an older Bot API, a chat that turned out not to be private)
// still delivers the notification as text.
func TestTelegramWidgetRefusedFallsBackToText(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{Retries: 3})
	ft := newFakeTelegram(t, map[string]int{"sendWidget": http.StatusBadRequest})
	f.n.cfg.TelegramAPI = ft.srv.URL
	if _, err := f.n.Put(ctx, f.org, "", []ChannelInput{{Kind: "telegram", BotToken: new("123456:telegram-bot-token-WXYZ"), Target: "42", Format: FormatWidget}}); err != nil {
		t.Fatal(err)
	}
	f.n.Notify(Event{Kind: NodeOffline, OrgID: f.org, Node: "edge-1"})
	f.n.Wait()
	calls, bodies := ft.snapshot()
	if strings.Join(calls, ",") != "sendWidget,sendMessage" || !strings.Contains(bodies[1]["text"].(string), "edge-1") {
		t.Fatalf("calls = %v", calls)
	}
}

func TestChannelFormatValidation(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{})
	for _, in := range []ChannelInput{
		{Kind: "slack", URL: new("https://hooks.slack.com/services/T/B/XXXXXXXX"), Format: FormatWidget},
		{Kind: "telegram", BotToken: new("123456:telegram-bot-token-WXYZ"), Target: "42", Format: "html"},
	} {
		_, err := f.n.Put(ctx, f.org, "", []ChannelInput{in})
		var ie *InputError
		if !errors.As(err, &ie) || ie.Field != "items[0].format" || !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%s/%s: %v", in.Kind, in.Format, err)
		}
	}
	s, err := f.n.Put(ctx, f.org, "", []ChannelInput{
		{Kind: "telegram", BotToken: new("123456:telegram-bot-token-WXYZ"), Target: "42", Format: FormatWidget},
		{Kind: "slack", URL: new("https://hooks.slack.com/services/T/B/XXXXXXXX")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Items[0].Format != FormatWidget || s.Items[1].Format != FormatText {
		t.Fatalf("formats %+v", s.Items)
	}
	// An older client that does not know the field keeps the stored format.
	s, err = f.n.Put(ctx, f.org, "", []ChannelInput{{ID: s.Items[0].ID, Kind: "telegram", Target: "42"}})
	if err != nil || s.Items[0].Format != FormatWidget {
		t.Fatalf("format after PUT without it: %+v %v", s, err)
	}
	s, err = f.n.Put(ctx, f.org, "", []ChannelInput{{ID: s.Items[0].ID, Kind: "telegram", Target: "42", Format: FormatText}})
	if err != nil || s.Items[0].Format != FormatText {
		t.Fatalf("format back to text: %+v %v", s, err)
	}
}

func TestWidgetResolvedDropsZeroCounts(t *testing.T) {
	for _, kind := range []string{UptimeDown, HealthFailing, ContainerOOM, ContainerCrashLoop} {
		e := Event{Kind: kind, OrgID: "o", Service: "api", Monitor: "home", Hostname: "shop.example", State: StateResolved, Threshold: 3, Window: 5 * time.Minute}
		for _, r := range widgetFor("en", e, "").F {
			if strings.HasPrefix(r[1], "0") {
				t.Errorf("%s resolved shows %q: %q", kind, r[0], r[1])
			}
		}
		e.State = StateFiring
		e.Value = 2
		if len(widgetFor("en", e, "").F) == 0 {
			t.Errorf("%s firing lost its rows", kind)
		}
	}
}

func TestWidgetMeterScale(t *testing.T) {
	tests := []struct{ v, q, p, wq float64 }{
		{12.4, 5, 50, 20.2}, // small rates: the bar spans twice the larger
		{0.8, 5, 8, 50},
		{93, 80, 93, 80}, // otherwise 0-100%
		{140, 5, 140, 5},
	}
	for _, tt := range tests {
		m := widgetFor("en", Event{Kind: HTTPErrors, Service: "api", State: StateFiring, Value: tt.v, Threshold: tt.q}, "").M
		if m == nil || m.P != tt.p || m.Q != tt.wq {
			t.Errorf("%v/%v: %+v", tt.v, tt.q, m)
		}
	}
}
