package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestSampleEventsRender(t *testing.T) {
	for _, k := range Kinds {
		states := []string{""}
		if alertKind(k) {
			states = TestStates
		}
		for _, s := range states {
			e, err := sampleEvent("org_x", k, s)
			if err != nil {
				t.Fatalf("%s/%s: %v", k, s, err)
			}
			for _, lang := range []string{"zh", "en"} {
				title, text := Render(lang, e)
				if title == k || text == "" {
					t.Fatalf("%s/%s/%s: %q %q", k, s, lang, title, text)
				}
			}
		}
	}
	for _, c := range []struct{ kind, state, field string }{
		{"nope", "", "event"},
		{DeploymentRunning, "", "event"}, // card-only events are not offered
		{HTTPErrors, StateClosed, "state"},
		{DeploymentLive, StateFiring, "state"},
	} {
		_, err := sampleEvent("org_x", c.kind, c.state)
		var ie *InputError
		if !errors.As(err, &ie) || ie.Field != c.field {
			t.Fatalf("%s/%s: %v", c.kind, c.state, err)
		}
	}
}

func TestTestSendWebhook(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{})
	h := newHook(t)
	s, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "webhook", URL: new(h.srv.URL + "/hook"), SigningSecret: new("0123456789abcdef"), Events: []string{DeploymentFailed}}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.n.Test(ctx, f.org, s.Items[0].ID, TestInput{Event: HTTPErrors, State: StateResolved})
	if err != nil || !res.OK || res.Subscribed {
		t.Fatalf("%+v %v", res, err)
	}
	if h.count() != 1 || h.reqs[0].Header.Get("X-Berth-Test") != "1" {
		t.Fatalf("requests %d", h.count())
	}
	var p WebhookPayload
	_ = json.Unmarshal(h.body[0], &p)
	if !p.Test || p.Event != HTTPErrors || p.State != StateResolved || !strings.HasPrefix(p.Title, "[Test] Resolved:") {
		t.Fatalf("payload %+v", p)
	}

	// One attempt only, and the failure is a result with the URL scrubbed.
	h.fails.Store(5)
	res, err = f.n.Test(ctx, f.org, s.Items[0].ID, TestInput{Event: DeploymentFailed})
	if err != nil || res.OK || !res.Subscribed || res.Error == "" || strings.Contains(res.Error, h.srv.URL) {
		t.Fatalf("%+v %v", res, err)
	}
	if h.count() != 2 {
		t.Fatalf("retried: %d requests", h.count())
	}
}

func TestTestSendScopedAndValidated(t *testing.T) {
	ctx := context.Background()
	f := setup(t, Config{})
	h := newHook(t)
	s, err := f.n.Put(ctx, f.org, "en", []ChannelInput{{Kind: "slack", URL: new(h.srv.URL + "/services/T/B/x")}})
	if err != nil {
		t.Fatal(err)
	}
	other := newOrg(t, f.ms, f.box)
	if _, err := f.n.Test(ctx, other, s.Items[0].ID, TestInput{Event: DeploymentLive}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("other org: %v", err)
	}
	if _, err := f.n.Test(ctx, f.org, s.Items[0].ID, TestInput{Event: DeploymentLive, Format: FormatWidget}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("format on slack: %v", err)
	}
	if _, err := f.n.Test(ctx, f.org, s.Items[0].ID, TestInput{Event: "nope"}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("bad event: %v", err)
	}
	if h.count() != 0 {
		t.Fatalf("sent %d", h.count())
	}
}

func TestTestSendTelegramFormats(t *testing.T) {
	ctx := context.Background()
	env := newCardEnv(t, 3)
	f, ft := env.f, env.ft
	// The widget channel (private chat) tried both ways.
	ft.reset()
	res, err := f.n.Test(ctx, f.org, env.ch, TestInput{Event: DeploymentFailed})
	if err != nil || !res.OK || res.DeliveredAs != FormatWidget {
		t.Fatalf("%+v %v", res, err)
	}
	calls, bodies := ft.snapshot()
	if len(calls) != 1 || calls[0] != "sendWidget" || !strings.HasPrefix(bodies[0]["caption"].(string), "[Test] ") {
		t.Fatalf("%v %v", calls, bodies)
	}
	if d := publicData(t, bodies[0]); d.U != "" {
		t.Fatalf("sample card links to %q", d.U)
	}
	if env.card(t, "deployment:dep_example") != 0 {
		t.Fatal("a test recorded a card")
	}
	ft.reset()
	res, err = f.n.Test(ctx, f.org, env.ch, TestInput{Event: DeploymentFailed, Format: FormatText})
	if err != nil || !res.OK || res.DeliveredAs != FormatText {
		t.Fatalf("%+v %v", res, err)
	}
	if calls, _ := ft.snapshot(); len(calls) != 1 || calls[0] != "sendMessage" {
		t.Fatalf("%v", calls)
	}

	// A widget refused for good goes out as text, like a real delivery.
	ft.reset()
	ft.failNext("sendWidget", http.StatusBadRequest, "Bad Request: widgets are not supported")
	res, err = f.n.Test(ctx, f.org, env.ch, TestInput{Event: UptimeDown})
	if err != nil || !res.OK || res.DeliveredAs != FormatText || res.Fallback != FallbackRefused || res.Detail == "" {
		t.Fatalf("%+v %v", res, err)
	}

	// The group channel asked for a widget gets text and a note.
	set, _ := f.n.Get(ctx, f.org)
	ft.reset()
	res, err = f.n.Test(ctx, f.org, set.Items[1].ID, TestInput{Event: NodeOffline, Format: FormatWidget})
	if err != nil || !res.OK || res.DeliveredAs != FormatText || res.Fallback != FallbackPrivateOnly {
		t.Fatalf("%+v %v", res, err)
	}

	// Errors never carry the bot token.
	ft.reset()
	ft.failNext("sendMessage", http.StatusUnauthorized, "Unauthorized")
	res, err = f.n.Test(ctx, f.org, set.Items[1].ID, TestInput{Event: NodeOffline})
	if err != nil || res.OK || strings.Contains(res.Error, "telegram-bot-token") {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestPublicTestError(t *testing.T) {
	sec := channelSecret{URL: "https://hooks.example.com/x/secret-path-token?v=1"}
	for _, c := range []struct {
		kind string
		err  error
		want string
	}{
		{"webhook", errors.New("target answered 401"), "target answered 401"}, // short query values are left alone
		{"webhook", errors.New("dial tcp 10.2.3.4:443: target resolves to a private or local address"), "private or local address"},
		{"webhook", errors.New("dial tcp: lookup internal.corp: no such host"), "does not resolve"},
		{"webhook", errors.New("dial tcp 10.2.3.4:443: connect: connection refused"), "refused the connection"},
		{"webhook", errors.New("dial tcp 10.2.3.4:443: i/o timeout"), "in time"},
		{"webhook", errors.New("weird failure at 10.2.3.4"), "could not be reached"},
		{"email", errors.New("smtp connect: dial tcp 10.0.3.7:587: connection refused"), "panel operator"},
		{"feishu", errors.New("feishu answered code 19001: bad secret-path-token"), "feishu answered code 19001: bad ***"},
	} {
		got := publicTestError(c.kind, c.err, sec)
		if !strings.Contains(got, c.want) || strings.Contains(got, "10.") {
			t.Fatalf("%s %q: %q", c.kind, c.err, got)
		}
	}
}

func TestValidateTestInput(t *testing.T) {
	if err := ValidateTestInput(TestInput{Event: HTTPErrors, State: StateReminder, Format: FormatWidget}); err != nil {
		t.Fatal(err)
	}
	for _, in := range []TestInput{{Event: "nope"}, {Event: DeploymentLive, Format: "html"}, {Event: NodeDiskHigh, State: StateClosed}} {
		if err := ValidateTestInput(in); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("%+v: %v", in, err)
		}
	}
}

func TestTestWidgetMarked(t *testing.T) {
	e, _ := sampleEvent("org_x", DeploymentFailed, "")
	if d := widgetFor("en", e, ""); !strings.HasPrefix(d.E, "Test · ") || d.H != "example-project / example-service" {
		t.Fatalf("%+v", d)
	}
	e.Test = false
	if d := widgetFor("en", e, ""); strings.HasPrefix(d.E, "Test") {
		t.Fatalf("%+v", d)
	}
}
