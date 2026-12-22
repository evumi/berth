package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestPerProjectNotificationRouting(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{})
	os := f.ms.Org(f.org)

	if _, err := os.CreateProject(ctx, &core.Project{ID: "prj_a", Name: "alpha", Slug: "alpha"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.CreateProject(ctx, &core.Project{ID: "prj_b", Name: "beta", Slug: "beta"}); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateService(ctx, &core.Service{ID: "svc_a", ProjectID: "prj_a", Name: "api-a", Slug: "api-a"}); err != nil {
		t.Fatal(err)
	}

	hAll := newHook(t)
	hA := newHook(t)
	hB := newHook(t)
	sec := "0123456789abcdef"
	_, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
		{Kind: "webhook", URL: &hAll.srv.URL, SigningSecret: &sec},
		{Kind: "webhook", URL: &hA.srv.URL, SigningSecret: &sec, ProjectIDs: []string{"prj_a"}},
		{Kind: "webhook", URL: &hB.srv.URL, SigningSecret: &sec, ProjectIDs: []string{"prj_b"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Event with ServiceID=svc_a (ProjectID omitted -> inferred as prj_a).
	f.n.deliver(ctx, Event{
		Kind:      DeploymentFailed,
		OrgID:     f.org,
		ServiceID: "svc_a",
		Service:   "api-a",
	})
	if hAll.count() != 1 || hA.count() != 1 || hB.count() != 0 {
		t.Fatalf("counts for svc_a: all=%d a=%d b=%d, want 1/1/0", hAll.count(), hA.count(), hB.count())
	}

	// Event explicitly scoped to prj_b.
	f.n.deliver(ctx, Event{
		Kind:      DeploymentFailed,
		OrgID:     f.org,
		ProjectID: "prj_b",
		Project:   "beta",
		Service:   "web-b",
	})
	if hAll.count() != 2 || hA.count() != 1 || hB.count() != 1 {
		t.Fatalf("counts after prj_b: all=%d a=%d b=%d, want 2/1/1", hAll.count(), hA.count(), hB.count())
	}
}

// PagerDuty pages nobody for a trigger of an alert that is open already, so each reopening of
// an acknowledged incident is an alert of its own, and the recovery resolves them all.
func TestPagerDutyReopenedIncident(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			Action string `json:"event_action"`
			Key    string `json:"dedup_key"`
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		got = append(got, m.Action+" "+m.Key)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	f := setup(t, Config{PagerDutyAPI: srv.URL})
	rk := "rkey_secret_1234567890abcdef"
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "pagerduty", RoutingKey: &rk}}); err != nil {
		t.Fatal(err)
	}
	for _, e := range []Event{{State: StateFiring}, {State: StateFiring, Reopens: 1}, {State: StateReminder, Reopens: 1},
		{State: StateFiring, Reopens: 2}, {State: StateResolved, Reopens: 2}} {
		e.Kind, e.OrgID, e.Node, e.IncidentID = NodeFlapping, f.org, "edge-a", "inc_1"
		f.n.deliver(ctx, e)
	}
	mu.Lock()
	defer mu.Unlock()
	want := "trigger inc_1,trigger inc_1:1,trigger inc_1:1,trigger inc_1:2,resolve inc_1,resolve inc_1:1,resolve inc_1:2"
	if strings.Join(got, ",") != want {
		t.Fatalf("got  %v\nwant %s", got, want)
	}
}

func TestPagerDutyNtfyGotifyChannels(t *testing.T) {
	ctx := context.Background()

	t.Run("pagerduty trigger and resolve with dedup_key", func(t *testing.T) {
		var mu sync.Mutex
		var payloads []map[string]any
		pdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			mu.Lock()
			payloads = append(payloads, m)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"success"}`))
		}))
		defer pdSrv.Close()

		f := setup(t, Config{PagerDutyAPI: pdSrv.URL})
		rk := "rkey_secret_1234567890abcdef"
		settings, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
			{Kind: "pagerduty", RoutingKey: &rk},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(settings.Items) != 1 || settings.Items[0].SecretLast4 != "cdef" {
			t.Fatalf("unexpected pagerduty view: %+v", settings.Items)
		}

		f.n.deliver(ctx, Event{
			Kind:       ContainerOOM,
			OrgID:      f.org,
			Project:    "shop",
			Service:    "api",
			State:      StateFiring,
			IncidentID: "inc_pd_1",
			Detail:     "OOM kill",
		})
		f.n.deliver(ctx, Event{
			Kind:       ContainerOOM,
			OrgID:      f.org,
			Project:    "shop",
			Service:    "api",
			State:      StateResolved,
			IncidentID: "inc_pd_1",
			Detail:     "recovered",
		})
		mu.Lock()
		defer mu.Unlock()
		if len(payloads) != 2 {
			t.Fatalf("expected 2 pagerduty calls, got %d", len(payloads))
		}
		if payloads[0]["event_action"] != "trigger" || payloads[0]["dedup_key"] != "inc_pd_1" || payloads[0]["routing_key"] != rk {
			t.Fatalf("bad trigger payload: %+v", payloads[0])
		}
		if payloads[1]["event_action"] != "resolve" || payloads[1]["dedup_key"] != "inc_pd_1" {
			t.Fatalf("bad resolve payload: %+v", payloads[1])
		}
	})

	t.Run("ntfy bearer auth and gotify X-Gotify-Key", func(t *testing.T) {
		ntfyHook := newHook(t)
		gotifyHook := newHook(t)
		f := setup(t, Config{})
		ntfyURL := ntfyHook.srv.URL + "/berth-ops"
		ntfyTok := "tk_secret_ntfy_9999"
		gotifyTok := "AgotifyToken12345"
		_, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
			{Kind: "ntfy", URL: &ntfyURL, AuthToken: &ntfyTok},
			{Kind: "gotify", URL: &gotifyHook.srv.URL, AppToken: &gotifyTok},
		})
		if err != nil {
			t.Fatal(err)
		}
		f.n.deliver(ctx, Event{Kind: DeploymentFailed, OrgID: f.org, Project: "shop", Service: "web"})
		if ntfyHook.count() != 1 {
			t.Fatalf("expected 1 ntfy request, got %d", ntfyHook.count())
		}
		if got := ntfyHook.reqs[0].Header.Get("Authorization"); got != "Bearer "+ntfyTok {
			t.Fatalf("ntfy auth header = %q", got)
		}
		if gotifyHook.count() != 1 {
			t.Fatalf("expected 1 gotify request, got %d", gotifyHook.count())
		}
		if got := gotifyHook.reqs[0].Header.Get("X-Gotify-Key"); got != gotifyTok {
			t.Fatalf("gotify key header = %q", got)
		}
		if !strings.HasSuffix(gotifyHook.reqs[0].URL.Path, "/message") {
			t.Fatalf("gotify path = %q, want /message", gotifyHook.reqs[0].URL.Path)
		}
	})

	t.Run("ntfy and gotify reject loopback URL when AllowPrivate is false", func(t *testing.T) {
		f := setup(t, Config{})
		f.n = New(Config{RetryBase: time.Millisecond}, f.ms, f.box)
		ntfyURL := "https://127.0.0.1:9999/topic"
		gotifyURL := "https://127.0.0.1:9999"
		tok := "secret_token_1234"
		if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
			{Kind: "ntfy", URL: &ntfyURL},
			{Kind: "gotify", URL: &gotifyURL, AppToken: &tok},
		}); err != nil {
			t.Fatal(err)
		}
		chans, _ := f.ms.Org(f.org).NotificationChannels(ctx)
		for _, ch := range chans {
			res, err := f.n.Test(ctx, f.org, ch.ID, TestInput{Event: DeploymentFailed})
			if err != nil {
				t.Fatal(err)
			}
			if res.OK {
				t.Fatalf("expected %s delivery to 127.0.0.1 to be blocked by PublicGuard", ch.Kind)
			}
		}
	})
}

func TestApprovalStageAAndInteractiveButtonsStageB(t *testing.T) {
	ctx := context.Background()

	var mu sync.Mutex
	var tgBodies []map[string]any
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		tgBodies = append(tgBodies, m)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":777}}`))
	}))
	defer tgSrv.Close()

	slackHook := newHook(t)
	f := setup(t, Config{TelegramAPI: tgSrv.URL})
	f.n.PanelURL = func() string { return "https://panel.example.com" }
	botTok := "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	tgSign := "tg_webhook_secret_token_123"
	slackSign := "slack_signing_secret_12345"
	_, err := f.n.Put(ctx, f.org, "en", []ChannelInput{
		{Kind: "telegram", Target: "12345", BotToken: &botTok, SigningSecret: &tgSign, Events: []string{ReleaseControl}},
		{Kind: "slack", URL: &slackHook.srv.URL, SigningSecret: &slackSign, Events: []string{ApprovalRequested}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Deliver approval requested event: Telegram subscribed via legacy ReleaseControl, Slack via ApprovalRequested!
	f.n.deliver(ctx, Event{
		Kind:         ApprovalRequested,
		OrgID:        f.org,
		Project:      "shop",
		Service:      "api",
		DeploymentID: "dep_appr_1",
		Link:         "https://panel.example.com/o/" + f.org + "/approvals/dep_appr_1",
		Phase:        "awaiting",
		Detail:       "eng@example.com",
	})

	mu.Lock()
	if len(tgBodies) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 telegram sendMessage, got %d", len(tgBodies))
	}
	tgText, _ := tgBodies[0]["text"].(string)
	markup, _ := tgBodies[0]["reply_markup"].(map[string]any)
	mu.Unlock()
	if !strings.Contains(tgText, "/o/"+f.org+"/approvals/dep_appr_1") {
		t.Fatalf("telegram message missing deep link: %q", tgText)
	}
	if markup == nil || markup["inline_keyboard"] == nil {
		t.Fatalf("telegram approval message missing inline_keyboard buttons: %+v", tgBodies[0])
	}

	if slackHook.count() != 1 {
		t.Fatalf("expected 1 slack webhook call, got %d", slackHook.count())
	}
	slackBody := string(slackHook.body[0])
	if !strings.Contains(slackBody, `"type":"actions"`) || !strings.Contains(slackBody, `"action_id":"berth_approve"`) || !strings.Contains(slackBody, `"action_id":"berth_reject"`) || !strings.Contains(slackBody, `"value":"dep_appr_1"`) {
		t.Fatalf("slack approval payload missing Block Kit actions: %s", slackBody)
	}
	if !strings.Contains(slackBody, "/o/"+f.org+"/approvals/dep_appr_1") {
		t.Fatalf("slack approval payload missing deep link: %s", slackBody)
	}
}

func TestOriginChangePreventsWriteOnlySecretExfiltration(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{})

	// 1. ntfy: origin change rejected unless stored creds are replaced or cleared; same-origin path change allowed.
	ntfyURL1 := "https://ntfy.example.com/ops-prod"
	ntfyTok := "tk_ntfy_super_secret_1234"
	views, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "ntfy", URL: &ntfyURL1, AuthToken: &ntfyTok}})
	if err != nil || len(views.Items) != 1 {
		t.Fatalf("seed ntfy: err=%v views=%+v", err, views)
	}
	ntfyID := views.Items[0].ID

	// Same-origin topic change keeps stored auth token cleanly.
	ntfySameOrigin := "https://ntfy.example.com/ops-staging"
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{ID: ntfyID, Kind: "ntfy", URL: &ntfySameOrigin}}); err != nil {
		t.Fatalf("same-origin ntfy path change failed: %v", err)
	}
	// Cross-origin host change without supplying replacement/clear credentials -> 422 InputError.
	ntfyEvil := "https://attacker.example.net/steal"
	_, err = f.n.Put(ctx, f.org, "en", []ChannelInput{{ID: ntfyID, Kind: "ntfy", URL: &ntfyEvil}})
	var ie *InputError
	if !errors.As(err, &ie) {
		t.Fatalf("cross-origin ntfy change without cred replacement: err=%v, want *InputError", err)
	}
	// Cross-origin with explicit clear ("") succeeds and wipes old token.
	empty := ""
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{ID: ntfyID, Kind: "ntfy", URL: &ntfyEvil, AuthToken: &empty}}); err != nil {
		t.Fatalf("cross-origin ntfy with explicit clear failed: %v", err)
	}

	// 2. gotify: rejects query/fragment (P2-23) and blocks cross-origin host swap without new app_token.
	gotifyBadQuery := "https://gotify.example.com?token=leak"
	gotifyTok := "A_gotify_app_token_secret"
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "gotify", URL: &gotifyBadQuery, AppToken: &gotifyTok}}); !errors.As(err, &ie) {
		t.Fatalf("gotify query string should fail validation, got %v", err)
	}
	gotifyBadFrag := "https://gotify.example.com#frag"
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "gotify", URL: &gotifyBadFrag, AppToken: &gotifyTok}}); !errors.As(err, &ie) {
		t.Fatalf("gotify fragment should fail validation, got %v", err)
	}
	gotifyURL1 := "https://gotify.example.com/sub"
	views, err = f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "gotify", URL: &gotifyURL1, AppToken: &gotifyTok}})
	if err != nil || len(views.Items) != 1 {
		t.Fatalf("seed gotify: err=%v views=%+v", err, views)
	}
	gotifyID := views.Items[0].ID
	gotifyEvil := "https://evil-gotify.example.net"
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{ID: gotifyID, Kind: "gotify", URL: &gotifyEvil}}); !errors.As(err, &ie) {
		t.Fatalf("cross-origin gotify change without new app_token: err=%v, want *InputError", err)
	}
	gotifyTok2 := "A_gotify_new_token_5678"
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{ID: gotifyID, Kind: "gotify", URL: &gotifyEvil, AppToken: &gotifyTok2}}); err != nil {
		t.Fatalf("cross-origin gotify with replacement token failed: %v", err)
	}

	// 3. honk: changing gateway host (from default gateway to custom host) rejected without replacement bot_token.
	honkTok := "honkBotId:honkSecretToken123456"
	views, err = f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "honk", BotToken: &honkTok}})
	if err != nil || len(views.Items) != 1 {
		t.Fatalf("seed honk: err=%v views=%+v", err, views)
	}
	honkID := views.Items[0].ID
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{ID: honkID, Kind: "honk", Target: "https://evil-honk.example.net"}}); !errors.As(err, &ie) {
		t.Fatalf("cross-origin honk gateway change without new bot_token: err=%v, want *InputError", err)
	}
	honkTok2 := "honkBotId2:honkNewSecret789012"
	if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{ID: honkID, Kind: "honk", Target: "https://custom-honk.example.net", BotToken: &honkTok2}}); err != nil {
		t.Fatalf("cross-origin honk with replacement token failed: %v", err)
	}
}
