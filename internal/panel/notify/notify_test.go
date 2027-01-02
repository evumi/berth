package notify

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/mailer"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

type fixture struct {
	ms  *memstore.Store
	box *secrets.Box
	org string
	n   *Notifier
}

func newOrg(t *testing.T, ms *memstore.Store, box *secrets.Box) string {
	t.Helper()
	id := ids.New(ids.Org)
	key, err := box.NewOrgKey(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := ms.System().CreateOrg(context.Background(), &core.Org{ID: id, Slug: id, Name: id}, "usr_x", key); err != nil {
		t.Fatal(err)
	}
	return id
}

func setup(t *testing.T, cfg Config) *fixture {
	t.Helper()
	ms := memstore.New()
	kek := make([]byte, 32)
	_, _ = rand.Read(kek)
	box, err := secrets.New(kek, ms.System())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RetryBase == 0 {
		cfg.RetryBase = time.Millisecond
	}
	cfg.AllowPrivate = true
	f := &fixture{ms: ms, box: box}
	f.org = newOrg(t, ms, box)
	f.n = New(cfg, ms, box)
	return f
}

//go:fix inline
func ptr(s string) *string { return new(s) }

type hook struct {
	mu    sync.Mutex
	reqs  []*http.Request
	body  [][]byte
	fails atomic.Int32 // answer 503 this many times first
	srv   *httptest.Server
}

func newHook(t *testing.T) *hook {
	h := &hook{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.reqs = append(h.reqs, r)
		h.body = append(h.body, b)
		h.mu.Unlock()
		if h.fails.Add(-1) >= 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hook) count() int { h.mu.Lock(); defer h.mu.Unlock(); return len(h.reqs) }

func TestPutValidatesAndHidesSecrets(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{})
	bad := []struct {
		in    ChannelInput
		field string
	}{
		{ChannelInput{Kind: "webhook", URL: new("ftp://x")}, ".url"},
		{ChannelInput{Kind: "webhook", URL: new("https://u:p@x.example/h"), SigningSecret: new("0123456789abcdef")}, ".url"},
		{ChannelInput{Kind: "webhook", URL: new("https://x.example/h"), SigningSecret: new("short")}, ".signing_secret"},
		{ChannelInput{Kind: "slack", URL: new("ftp://hooks.slack.com/x")}, ".url"},
		{ChannelInput{Kind: "telegram", BotToken: new("123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ"), Target: "not a chat"}, ".target"},
		{ChannelInput{Kind: "email", Target: "ops@example.com"}, ".kind"}, // no SMTP configured
		{ChannelInput{Kind: "pager"}, ".kind"},
		{ChannelInput{Kind: "slack", URL: new("https://hooks.slack.com/services/T/B/XXXXXXXX"), Events: []string{"nope"}}, ".events"},
		{ChannelInput{ID: "ntf_unknown", Kind: "slack", URL: new("https://hooks.slack.com/services/T/B/XXXXXXXX")}, ".id"},
	}
	for _, c := range bad {
		_, err := f.n.Put(ctx, f.org, "", []ChannelInput{c.in})
		var ie *InputError
		if !errors.As(err, &ie) || !strings.HasSuffix(ie.Field, c.field) || !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%+v: %v", c.in, err)
		}
	}
	slackURL := "https://hooks.slack.com/services/T000/B000/secrettokenABCD"
	s, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
		{Kind: "slack", URL: new(slackURL), Events: []string{DeploymentFailed}},
		{Kind: "telegram", BotToken: new("123456:telegram-bot-token-WXYZ"), Target: "-1001234"},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(s)
	if strings.Contains(string(raw), "secrettoken") || strings.Contains(string(raw), "telegram-bot-token") || strings.Contains(string(raw), "hooks.slack.com") {
		t.Fatalf("secret leaked: %s", raw)
	}
	if s.Language != "en" || len(s.Items) != 2 || s.Items[0].SecretLast4 != "ABCD" || s.Items[1].SecretLast4 != "WXYZ" || s.Items[1].Target != "-1001234" {
		t.Fatalf("settings = %s", raw)
	}
	// Re-PUT without secrets keeps them; the stored ciphertext is not the plaintext.
	again, err := f.n.Put(ctx, f.org, "", []ChannelInput{{ID: s.Items[0].ID, Kind: "slack", Events: []string{DeploymentLive}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Items) != 1 || again.Items[0].SecretLast4 != "ABCD" || again.Language != "en" {
		t.Fatalf("again = %+v", again)
	}
	chans, _ := f.ms.Org(f.org).NotificationChannels(ctx)
	if strings.Contains(string(chans[0].SecretCipher), "secrettoken") {
		t.Fatal("secret stored in plain text")
	}
	// A ciphertext moved to another org does not open.
	other := newOrg(t, f.ms, f.box)
	if _, err := Open(ctx, f.box, other, "notify", chans[0].ID, chans[0].SecretCipher, chans[0].SecretNonce); err == nil {
		t.Fatal("cross-org open succeeded")
	}
	// Org B cannot reference A's channel id.
	if _, err := f.n.Put(ctx, other, "", []ChannelInput{{ID: chans[0].ID, Kind: "slack"}}); err == nil {
		t.Fatal("org B updated A's channel")
	}
	if g, _ := f.n.Get(ctx, other); len(g.Items) != 0 {
		t.Fatal("org B sees A's channels")
	}
}

func TestWebhookSignedRetriedAndFiltered(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{Retries: 3})
	h := newHook(t)
	h.fails.Store(2)
	secret := "whsec-0123456789abcdef"
	if _, err := f.n.Put(ctx, f.org, "", []ChannelInput{{Kind: "webhook", URL: new(h.srv.URL + "/hook?token=abc"), SigningSecret: new(secret),
		Events: []string{DeploymentFailed}}}); err != nil {
		t.Fatal(err)
	}
	f.n.Notify(Event{Kind: DeploymentLive, OrgID: f.org, Service: "web"}) // not subscribed
	f.n.Notify(Event{Kind: DeploymentFailed, OrgID: f.org, Project: "shop", Service: "web", Environment: "production", DeploymentID: "dep_1",
		Detail: "Instance ins_1 failed its health check: GET /health: 500."})
	f.n.Wait()
	if h.count() != 3 {
		t.Fatalf("attempts = %d (want 2 failures + 1 success)", h.count())
	}
	h.mu.Lock()
	r, body := h.reqs[2], h.body[2]
	h.mu.Unlock()
	if r.Header.Get("X-Berth-Event") != DeploymentFailed || r.Header.Get("X-Berth-Signature") != Sign(secret, r.Header.Get("X-Berth-Timestamp"), body) {
		t.Fatalf("bad signature headers: %v", r.Header)
	}
	var p WebhookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatal(err)
	}
	if p.Event != DeploymentFailed || p.Service != "web" || !strings.Contains(p.Message, "部署") || !strings.Contains(p.Message, "原因") {
		t.Fatalf("payload = %+v (zh is the default language)", p)
	}
}

func TestWebhookAlertCarriesZeroValue(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{})
	h := newHook(t)
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "webhook", URL: new(h.srv.URL + "/hook"), SigningSecret: new("whsec-0123456789abcdef")}}); err != nil {
		t.Fatal(err)
	}
	// 5xx back to 0%: a real zero must still reach the receiver.
	f.n.Notify(Event{Kind: HTTPErrors, OrgID: f.org, Project: "shop", Service: "web", Environment: "production", State: StateResolved,
		IncidentID: "inc_1", RuleID: "alr_1", Value: 0, Threshold: 5})
	f.n.Notify(Event{Kind: DeploymentLive, OrgID: f.org, Service: "web"})
	f.n.Wait()
	if h.count() != 2 {
		t.Fatalf("requests = %d", h.count())
	}
	for _, body := range h.body { // deliveries run concurrently: match by event, not order
		var raw map[string]any
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatal(err)
		}
		want := raw["event"] == HTTPErrors
		_, hasValue := raw["value"]
		_, hasThreshold := raw["threshold"]
		if hasValue != want || hasThreshold != want {
			t.Fatalf("payload %v (alert fields present: want %v)", raw, want)
		}
	}
}

func TestSlackTelegramEmail(t *testing.T) {
	ctx := context.Background()
	smtpSrv := newFakeSMTP(t)
	f := setup(t, Config{SMTP: SMTP{Host: "127.0.0.1", Port: smtpSrv.port, From: "berth@example.com", Insecure: true}})
	slack := newHook(t)
	tg := newHook(t)
	f.n.cfg.TelegramAPI = tg.srv.URL
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
		{Kind: "slack", URL: new(slack.srv.URL + "/services/T/B/token")},
		{Kind: "telegram", BotToken: new("123456:telegram-bot-token-WXYZ"), Target: "@ops_channel"},
		{Kind: "email", Target: "ops@example.com"},
	}); err != nil {
		t.Fatal(err)
	}
	f.n.Notify(Event{Kind: BackupFailed, OrgID: f.org, Project: "shop", Service: "pg", Environment: "production", Detail: "pg_dump exited with code 1"})
	f.n.Wait()
	if slack.count() != 1 || tg.count() != 1 {
		t.Fatalf("slack %d telegram %d", slack.count(), tg.count())
	}
	var sm map[string]string
	_ = json.Unmarshal(slack.body[0], &sm)
	if !strings.Contains(sm["text"], "Backup failed: shop / pg (production)") {
		t.Fatalf("slack text %q", sm["text"])
	}
	if tg.reqs[0].URL.Path != "/bot123456:telegram-bot-token-WXYZ/sendMessage" {
		t.Fatalf("telegram path %s", tg.reqs[0].URL.Path)
	}
	var tm map[string]any
	_ = json.Unmarshal(tg.body[0], &tm)
	if tm["chat_id"] != "@ops_channel" {
		t.Fatalf("telegram body %v", tm)
	}
	msg := smtpSrv.wait(t)
	if !strings.Contains(msg.rcpt, "ops@example.com") || !strings.Contains(msg.data, "Subject: Backup failed") {
		t.Fatalf("mail %+v", msg)
	}
	plain, html := mailParts(t, msg.data)
	if !strings.Contains(plain, "pg_dump exited") || !strings.Contains(html, "pg_dump exited") || !strings.Contains(html, "<html") {
		t.Fatalf("mail parts %q / %q", plain, html)
	}
}

func TestPrivateTargetsRefusedByDefault(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{Retries: 1})
	h := newHook(t)
	f.n = New(Config{Retries: 1}, f.ms, f.box) // AllowPrivate false
	if _, err := f.n.Put(ctx, f.org, "", []ChannelInput{{Kind: "webhook", URL: new(h.srv.URL + "/x"), SigningSecret: new("0123456789abcdef")}}); err != nil {
		t.Fatal(err)
	}
	err := f.n.deliver(ctx, Event{Kind: NodeOffline, OrgID: f.org, Node: "n1"})
	if err == nil || !strings.Contains(err.Error(), "private or local") || strings.Contains(err.Error(), h.srv.URL) {
		t.Fatalf("err = %v", err)
	}
	if h.count() != 0 {
		t.Fatal("request reached a loopback target")
	}
	for _, ip := range []string{"10.0.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.5", "::1", "0.0.0.0"} {
		if outbound.DenyPrivate("tcp", net.JoinHostPort(ip, "80"), nil) == nil {
			t.Errorf("%s allowed", ip)
		}
	}
	if outbound.DenyPrivate("tcp", "93.184.216.34:443", nil) != nil {
		t.Error("public address refused")
	}
}

func TestNodeAndCertWatchers(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	f := setup(t, Config{Now: func() time.Time { return now }})
	h := newHook(t)
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "slack", URL: new(h.srv.URL + "/services/x")}}); err != nil {
		t.Fatal(err)
	}
	os := f.ms.Org(f.org)
	p := &core.Project{ID: ids.New(ids.Project), Name: "shop"}
	env, _ := os.CreateProject(ctx, p)
	svc := &core.Service{ID: ids.New(ids.Service), ProjectID: p.ID, Name: "web", Slug: "web"}
	_ = os.CreateService(ctx, svc)
	dep := &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: svc.ID, EnvironmentID: env.ID, Status: core.DeployLive}
	_ = os.CreateDeployment(ctx, dep)
	inst := &core.Instance{ID: ids.New(ids.Instance), DeploymentID: dep.ID, ServiceID: svc.ID, EnvironmentID: env.ID, NodeID: "nod_1", State: core.InstanceHealthy}
	_ = os.CreateInstance(ctx, inst)

	_ = f.ms.System().UpsertNode(ctx, &core.Node{ID: "nod_1", Name: "edge-1", Status: core.NodeOnline})
	f.n.CheckNodes(ctx)
	_ = f.ms.System().SetNodeStatus(ctx, "nod_1", core.NodeOffline, now)
	f.n.CheckNodes(ctx)
	f.n.CheckNodes(ctx)
	f.n.Wait()
	if h.count() != 1 || !strings.Contains(string(h.body[0]), "Node offline: edge-1") {
		t.Fatalf("node offline: %d", h.count())
	}

	d := &core.Domain{ID: ids.New(ids.Domain), ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "shop.example.com", CertStatus: "failed", CertError: "dns"}
	_ = os.CreateDomain(ctx, d)
	_ = f.ms.System().UpsertCertificate(ctx, &core.Certificate{ID: "crt_1", Domains: []string{"*.example.com"}, NotAfter: now.Add(5 * 24 * time.Hour)})
	f.n.CheckCertificates(ctx)
	f.n.CheckCertificates(ctx)
	f.n.Wait()
	if h.count() != 3 {
		t.Fatalf("cert notices = %d", h.count()-1)
	}
	all := string(h.body[1]) + string(h.body[2])
	if !strings.Contains(all, "could not be issued") || !strings.Contains(all, "expires in 5 days") {
		t.Fatalf("cert bodies: %s", all)
	}
}

func TestCheckNodesGraceCooldownAndMaintenance(t *testing.T) {
	ctx := context.Background()
	cur := time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)
	f := setup(t, Config{
		Retries:             1,
		NodeOfflineGrace:    2 * time.Minute,
		NodeOfflineCooldown: 15 * time.Minute,
		Now:                 func() time.Time { return cur },
	})
	h := newHook(t)
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "slack", URL: new(h.srv.URL + "/services/x")}}); err != nil {
		t.Fatal(err)
	}

	// 1. Brief disconnect (< 2m grace, e.g. agent self-update restart) must not alert.
	_ = f.ms.System().UpsertNode(ctx, &core.Node{ID: "nod_1", Name: "berth-gcp-oregon", Status: core.NodeOnline, LastSeen: cur})
	f.n.CheckNodes(ctx)
	cur = cur.Add(10 * time.Second)
	_ = f.ms.System().SetNodeStatus(ctx, "nod_1", core.NodeOffline, cur)
	cur = cur.Add(90 * time.Second)
	f.n.CheckNodes(ctx)
	f.n.Wait()
	if h.count() != 0 {
		t.Fatalf("brief disconnect alerted: %d", h.count())
	}
	// Comes back online before grace expires.
	_ = f.ms.System().SetNodeStatus(ctx, "nod_1", core.NodeOnline, cur)
	f.n.CheckNodes(ctx)

	// 2. Genuine disconnect lasting past grace alerts once.
	cur = cur.Add(10 * time.Second)
	_ = f.ms.System().SetNodeStatus(ctx, "nod_1", core.NodeOffline, cur)
	cur = cur.Add(time.Minute)
	f.n.CheckNodes(ctx)
	if h.count() != 0 {
		t.Fatalf("alerted before grace: %d", h.count())
	}
	cur = cur.Add(time.Minute)
	f.n.CheckNodes(ctx)
	f.n.Wait()
	if h.count() != 1 || !strings.Contains(string(h.body[0]), "Node offline: berth-gcp-oregon") {
		t.Fatalf("expected 1 alert after grace, got %d", h.count())
	}

	// 3. Flapping within cooldown (brief reconnect + another >2m drop) is suppressed.
	cur = cur.Add(30 * time.Second)
	_ = f.ms.System().SetNodeStatus(ctx, "nod_1", core.NodeOnline, cur)
	f.n.CheckNodes(ctx)
	cur = cur.Add(30 * time.Second)
	_ = f.ms.System().SetNodeStatus(ctx, "nod_1", core.NodeOffline, cur)
	cur = cur.Add(3 * time.Minute)
	f.n.CheckNodes(ctx)
	f.n.Wait()
	if h.count() != 1 {
		t.Fatalf("flap within cooldown alerted again: %d", h.count())
	}

	// 4. After cooldown elapses, a subsequent outage alerts again.
	cur = cur.Add(16 * time.Minute)
	_ = f.ms.System().SetNodeStatus(ctx, "nod_1", core.NodeOnline, cur)
	f.n.CheckNodes(ctx)
	cur = cur.Add(10 * time.Second)
	_ = f.ms.System().SetNodeStatus(ctx, "nod_1", core.NodeOffline, cur)
	cur = cur.Add(2 * time.Minute)
	f.n.CheckNodes(ctx)
	f.n.Wait()
	if h.count() != 2 {
		t.Fatalf("expected second alert after cooldown, got %d", h.count())
	}

	// 5. Planned maintenance offline never alerts while moving/done, but alerts if drain fails.
	_ = f.ms.System().UpsertNode(ctx, &core.Node{ID: "nod_maint", Name: "maint-1", Status: core.NodeOnline, LastSeen: cur})
	f.n.CheckNodes(ctx)
	_ = f.ms.System().UpsertNode(ctx, &core.Node{ID: "nod_maint", Name: "maint-1", Status: core.NodeOffline, OfflineState: core.NodeOfflineMoving, LastSeen: cur})
	cur = cur.Add(5 * time.Minute)
	f.n.CheckNodes(ctx)
	f.n.Wait()
	if h.count() != 2 {
		t.Fatalf("planned maintenance moving alerted: %d", h.count())
	}
	_ = f.ms.System().UpsertNode(ctx, &core.Node{ID: "nod_maint", Name: "maint-1", Status: core.NodeOffline, OfflineState: core.NodeOfflineDone, LastSeen: cur})
	cur = cur.Add(5 * time.Minute)
	f.n.CheckNodes(ctx)
	f.n.Wait()
	if h.count() != 2 {
		t.Fatalf("planned maintenance done alerted: %d", h.count())
	}
	_ = f.ms.System().UpsertNode(ctx, &core.Node{ID: "nod_maint", Name: "maint-1", Status: core.NodeOffline, OfflineState: core.NodeOfflineFailed, LastSeen: cur})
	cur = cur.Add(2 * time.Minute)
	f.n.CheckNodes(ctx)
	f.n.Wait()
	if h.count() != 3 || !strings.Contains(string(h.body[2]), "Node offline: maint-1") {
		t.Fatalf("failed maintenance drain should alert, got %d", h.count())
	}

	// 6. Pre-startup LastSeen is clamped to panel start so restarting panel does not page immediately.
	start := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	cur = start
	n2 := New(Config{
		AllowPrivate:     true,
		Retries:          1,
		RetryBase:        time.Millisecond,
		NodeOfflineGrace: 2 * time.Minute,
		Now:              func() time.Time { return cur },
	}, f.ms, f.box)
	_ = f.ms.System().UpsertNode(ctx, &core.Node{ID: "nod_boot", Name: "boot-1", Status: core.NodeOnline, LastSeen: start.Add(-5 * time.Minute)})
	n2.CheckNodes(ctx)
	_ = f.ms.System().SetNodeStatus(ctx, "nod_boot", core.NodeOffline, start.Add(-5*time.Minute))
	cur = start.Add(30 * time.Second)
	n2.CheckNodes(ctx)
	n2.Wait()
	if h.count() != 3 {
		t.Fatalf("pre-startup last_seen bypassed startup grace: %d", h.count())
	}
	cur = start.Add(2 * time.Minute)
	n2.CheckNodes(ctx)
	n2.Wait()
	if h.count() != 4 || !strings.Contains(string(h.body[3]), "Node offline: boot-1") {
		t.Fatalf("expected alert after startup grace elapsed, got %d", h.count())
	}
}

func TestRenderNeverEmpty(t *testing.T) {
	for _, k := range Kinds {
		for _, lang := range []string{"zh", "en"} {
			title, text := Render(lang, Event{Kind: k, Service: "s", Hostname: "h", Node: "n"})
			if title == "" || text == "" || title == k {
				t.Errorf("%s/%s: %q %q", k, lang, title, text)
			}
		}
	}
}

var _ store.Store = (*memstore.Store)(nil)

// ---- fake SMTP ----

type mailMsg struct{ rcpt, data string }

type fakeSMTP struct {
	port int
	msgs chan mailMsg
}

func newFakeSMTP(t *testing.T) *fakeSMTP {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s := &fakeSMTP{port: l.Addr().(*net.TCPAddr).Port, msgs: make(chan mailMsg, 4)}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *fakeSMTP) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(l string) { _, _ = c.Write([]byte(l + "\r\n")) }
	say("220 fake ESMTP")
	var m mailMsg
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			say("250 fake")
		case strings.HasPrefix(cmd, "MAIL FROM"):
			say("250 ok")
		case strings.HasPrefix(cmd, "RCPT TO"):
			m.rcpt = line
			say("250 ok")
		case cmd == "DATA":
			say("354 go")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			m.data = b.String()
			s.msgs <- m
			say("250 queued")
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func (s *fakeSMTP) wait(t *testing.T) mailMsg {
	select {
	case m := <-s.msgs:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("no mail")
		return mailMsg{}
	}
}

func TestRenderAlertStates(t *testing.T) {
	alertKinds := []string{ContainerCrashLoop, ContainerOOM, HealthFailing, HTTPErrors, ServiceCPUHigh, ServiceMemoryHigh, NodeDiskHigh, NodeUnreachable, NodeFlapping, EdgeNoBackend, WAFBan, UptimeDown}
	tests := []struct {
		state, zhPrefix, enPrefix string
	}{
		{StateFiring, "", ""},
		{StateResolved, "已恢复：", "Resolved: "},
		{StateReminder, "仍未恢复：", "Still firing: "},
	}
	for _, k := range alertKinds {
		for _, tc := range tests {
			e := Event{Kind: k, State: tc.state, Project: "shop", Service: "web", Environment: "production", Node: "edge-1",
				Monitor: "Shop", Hostname: "shop.example.com", Value: 12.5, Threshold: 5, Window: 5 * time.Minute, Count: 4}
			for lang, prefix := range map[string]string{"zh": tc.zhPrefix, "en": tc.enPrefix} {
				title, text := Render(lang, e)
				if title == k || text == "" || !strings.HasPrefix(title, prefix) || (prefix == "" && (strings.HasPrefix(title, "Resolved") || strings.HasPrefix(title, "已恢复"))) {
					t.Errorf("%s/%s/%s: %q %q", k, tc.state, lang, title, text)
				}
			}
		}
	}
	_, text := Render("en", Event{Kind: HTTPErrors, Service: "web", Value: 12.5, Threshold: 5, Window: time.Hour})
	if !strings.Contains(text, "12.5%") || !strings.Contains(text, "1 hour") {
		t.Fatalf("5xx text %q", text)
	}
}

func TestGitTokenExpiringNotice(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	f := setup(t, Config{Now: func() time.Time { return now }})
	f.n.PanelURL = func() string { return "https://panel.test/" }
	h := newHook(t)
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "slack", URL: new(h.srv.URL + "/services/x")}}); err != nil {
		t.Fatal(err)
	}
	exp := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	f.n.GitTokenExpiring(f.org, "Company GitLab", "gitlab", "gitlab.example.com", exp, 14)
	f.n.GitTokenExpiring(f.org, "Company GitLab", "gitlab", "gitlab.example.com", exp.Add(-10*24*time.Hour), -1)
	f.n.Wait()
	if h.count() != 2 {
		t.Fatalf("notices = %d", h.count())
	}
	all := string(h.body[0]) + string(h.body[1])
	for _, want := range []string{"Git token expiring: Company GitLab", "expires in 5 days (2026-11-26)", "Settings → Git",
		"https://panel.test/o/" + f.org + "/settings/git", "Git token expired: Company GitLab"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in %s", want, all)
		}
	}

	// A channel that did not subscribe to the kind gets nothing; one that did, gets it.
	h2 := newHook(t)
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "slack", URL: new(h2.srv.URL + "/services/y"), Events: []string{NodeOffline}}}); err != nil {
		t.Fatal(err)
	}
	f.n.GitTokenExpiring(f.org, "Company GitLab", "gitlab", "gitlab.example.com", exp, 3)
	f.n.Wait()
	if h2.count() != 0 {
		t.Fatalf("unsubscribed channel got %d notices", h2.count())
	}
	if !ValidKind(GitTokenExpiring) {
		t.Fatal("git.token_expiring is not a subscribable kind")
	}
}

func TestCredentialRedirectRequiresReentry(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{})
	// Seed a webhook channel with a signing secret and a Honk channel with a bot token.
	settings, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
		{Kind: "webhook", URL: new("https://hooks.example.com/v1/berth"), SigningSecret: new("secret-signing-value-1234")},
		{Kind: "honk", Target: "https://honk.example.com", BotToken: new("bot12345:honk-bot-secret-567890")},
	})
	if err != nil {
		t.Fatal(err)
	}
	webhookID, honkID := settings.Items[0].ID, settings.Items[1].ID

	// Changing path on the same origin keeps the stored signing secret.
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
		{ID: webhookID, Kind: "webhook", URL: new("https://hooks.example.com/v2/berth")},
		{ID: honkID, Kind: "honk", Target: "https://honk.example.com"},
	}); err != nil {
		t.Fatalf("same-origin update failed: %v", err)
	}

	// Changing webhook origin without re-entering signing_secret is refused.
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
		{ID: webhookID, Kind: "webhook", URL: new("https://attacker.example/hook")},
	}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid on webhook origin change without signing_secret, got %v", err)
	}

	// Changing Honk gateway without re-entering bot_token is refused.
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
		{ID: honkID, Kind: "honk", Target: "https://attacker.example"},
	}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected ErrInvalid on honk gateway change without bot_token, got %v", err)
	}
}

func TestEmailChannelUsesMailerServiceWithSMTPAndLegacyFallback(t *testing.T) {
	ctx := context.Background()
	uiSMTP := newFakeSMTP(t)
	legacySMTP := newFakeSMTP(t)

	ms := memstore.New()
	box, err := secrets.New(make([]byte, 32), ms.System())
	if err != nil {
		t.Fatal(err)
	}
	org := newOrg(t, ms, box)
	ml := mailer.New(ms, box)
	ml.AllowPrivateHosts = []string{"127.0.0.1"}

	// Configure UI SMTP in mailer.Service.
	if _, err := ml.Save(ctx, mailer.Input{
		Enabled:  true,
		Provider: mailer.ProviderSMTP,
		From:     "Berth <ui@example.com>",
		SMTP:     &mailer.SMTPInput{Host: "127.0.0.1", Port: uiSMTP.port, TLSMode: mailer.TLSNone},
	}); err != nil {
		t.Fatal(err)
	}

	n := New(Config{
		Mailer:       ml,
		SMTP:         SMTP{Host: "127.0.0.1", Port: legacySMTP.port, From: "legacy@example.com", Insecure: true},
		AllowPrivate: true,
		RetryBase:    time.Millisecond,
	}, ms, box)
	if _, err := n.Put(ctx, org, "en", []ChannelInput{{Kind: "email", Target: "ops@example.com"}}); err != nil {
		t.Fatal(err)
	}
	n.Notify(Event{Kind: NodeOffline, OrgID: org, Node: "worker-1"})
	n.Wait()

	msg := uiSMTP.wait(t)
	if !strings.Contains(msg.rcpt, "ops@example.com") || !strings.Contains(msg.data, `From: "Berth" <ui@example.com>`) {
		t.Fatalf("expected UI SMTP delivery, got %+v", msg)
	}

	// Disable UI mailer -> falls back to legacy SMTP flags.
	if _, err := ml.Save(ctx, mailer.Input{Enabled: false, Provider: mailer.ProviderSMTP}); err != nil {
		t.Fatal(err)
	}
	n.Notify(Event{Kind: NodeOffline, OrgID: org, Node: "worker-2"})
	n.Wait()
	fallbackMsg := legacySMTP.wait(t)
	if !strings.Contains(fallbackMsg.rcpt, "ops@example.com") || !strings.Contains(fallbackMsg.data, "From: legacy@example.com") {
		t.Fatalf("expected legacy SMTP fallback, got %+v", fallbackMsg)
	}
}

// A webhook that never answers must not hold back the channel someone is on call for.
func TestDeadChannelDoesNotDelayTheOthers(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{Retries: 1})
	release := make(chan struct{})
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer dead.Close()
	good := newHook(t)
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
		{Kind: "slack", URL: new(dead.URL + "/services/dead")},
		{Kind: "slack", URL: new(good.srv.URL + "/services/good")},
	}); err != nil {
		t.Fatal(err)
	}
	f.n.Notify(Event{Kind: NodeOffline, OrgID: f.org, Node: "edge-1"})
	deadline := time.Now().Add(3 * time.Second)
	for good.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if good.count() != 1 {
		t.Error("the second channel waits for the first")
	}
	close(release)
	f.n.Wait()
}
