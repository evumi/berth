package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var meshEvents = []string{MeshControlDown, MeshVersionConflict, MeshCertExpiring, MeshAPIKeyExpiring, MeshUpgradeFailed}

func TestMeshAlertsRender(t *testing.T) {
	for _, kind := range meshEvents {
		if !ValidKind(kind) || !alertKind(kind) {
			t.Fatalf("%s is not a known alert event", kind)
		}
		want := "Headscale"
		if kind == MeshCertExpiring {
			want = "mesh.example.com"
		}
		for _, lang := range []string{"en", "zh"} {
			for _, state := range TestStates {
				e, err := sampleEvent("org", kind, state)
				if err != nil {
					t.Fatal(err)
				}
				if state != StateResolved {
					e.Node, e.Detail = "tokyo-1, seoul-1", "what happened"
				}
				title, text := Render(lang, e)
				if !strings.Contains(title, want) || strings.Contains(title+text, "%!") {
					t.Errorf("%s %s %s: %q %q", kind, lang, state, title, text)
				}
				if named := strings.Contains(text, "tokyo-1, seoul-1") && strings.Contains(text, "what happened"); named != (state != StateResolved) {
					t.Errorf("%s %s %s nodes and detail: %q", kind, lang, state, text)
				}
				if w := widgetFor(lang, e, ""); w.H != want || w.E == "" {
					t.Errorf("%s widget %+v", kind, w)
				}
			}
			closed := Event{Kind: kind, State: StateClosed}
			if kind == MeshCertExpiring {
				closed.Hostname = "mesh.example.com"
			}
			if title, _ := Render(lang, closed); !strings.Contains(title, want) || strings.Contains(title, kind) {
				t.Errorf("%s closed: %q", kind, title)
			}
		}
	}
}

func TestMeshExpiryWordingAndSeverity(t *testing.T) {
	for _, tc := range []struct {
		kind  string
		value float64
		en    string
		zh    string
		tone  string
		crit  bool
	}{
		{MeshCertExpiring, 13.9, "13 days left", "剩余 13 天", "warn", false},
		{MeshCertExpiring, 3, "3 days left", "剩余 3 天", "warn", false},
		{MeshCertExpiring, 1.2, "1 day left", "剩余 1 天", "bad", true},
		{MeshCertExpiring, 0.4, "less than a day left", "剩余不到 1 天", "bad", true},
		{MeshCertExpiring, -0.5, "has expired", "已过期", "bad", true},
		{MeshAPIKeyExpiring, 2, "2 days left", "剩余 2 天", "warn", false},
		{MeshAPIKeyExpiring, -3, "has expired", "已过期", "bad", true},
	} {
		e := Event{Kind: tc.kind, State: StateFiring, Hostname: "mesh.example.com", Value: tc.value, Threshold: 14}
		for lang, want := range map[string]string{"en": tc.en, "zh": tc.zh} {
			title, text := Render(lang, e)
			if !strings.Contains(text, want) {
				t.Errorf("%s %v: %q", tc.kind, tc.value, text)
			}
			if expired := strings.Contains(title, "expired") || strings.Contains(title, "已过期"); expired != (tc.value < 0) {
				t.Errorf("%s %v title %q", tc.kind, tc.value, title)
			}
		}
		if tone(e) != tc.tone || critical(e) != tc.crit || widgetFor("en", e, "").T != tc.tone {
			t.Errorf("%s %v: tone %s critical %v widget %s", tc.kind, tc.value, tone(e), critical(e), widgetFor("en", e, "").T)
		}
	}
	// Resolved because the date is no longer known: the old days are not presented as the new ones.
	_, text := Render("en", Event{Kind: MeshAPIKeyExpiring, State: StateResolved, Value: 5, Threshold: 14})
	if strings.Contains(text, "5") {
		t.Errorf("resolved %q", text)
	}
}

func TestMeshAlertPayloads(t *testing.T) {
	ctx := context.Background()
	bodies := make(chan map[string]any, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		bodies <- m
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	f := setup(t, Config{PagerDutyAPI: srv.URL})
	rk := "rkey_secret_1234567890abcdef"
	send := func(ch ChannelInput, e Event) map[string]any {
		t.Helper()
		if _, err := f.n.Put(ctx, f.org, "en", []ChannelInput{ch}); err != nil {
			t.Fatal(err)
		}
		f.n.deliver(ctx, e)
		select {
		case m := <-bodies:
			return m
		case <-time.After(5 * time.Second):
			t.Fatal("nothing delivered")
			return nil
		}
	}
	e := Event{Kind: MeshCertExpiring, OrgID: f.org, State: StateFiring, IncidentID: "inc_1", RuleID: "alr_1", Hostname: "mesh.example.com",
		Node: "tokyo-1", Detail: "renewed on disk but not loaded", Value: 2.5, Days: 2, Threshold: 14}
	hook := send(ChannelInput{Kind: "webhook", URL: new(srv.URL), SigningSecret: new("secret-signing-value-1234")}, e)
	if hook["event"] != MeshCertExpiring || hook["hostname"] != "mesh.example.com" || hook["node"] != "tokyo-1" || hook["days"] != 2.0 ||
		hook["value"] != 2.5 || !strings.Contains(hook["message"].(string), "renewed on disk") {
		t.Fatalf("webhook %v", hook)
	}
	pd := ChannelInput{Kind: "pagerduty", RoutingKey: &rk}
	for _, tc := range []struct {
		e    Event
		want string
	}{{e, "critical"}, {Event{Kind: MeshCertExpiring, OrgID: f.org, State: StateFiring, Value: 10}, "warning"},
		{Event{Kind: MeshControlDown, OrgID: f.org, State: StateFiring, Value: 130}, "critical"}} {
		if got := send(pd, tc.e)["payload"].(map[string]any)["severity"]; got != tc.want {
			t.Errorf("%s value %v: severity %v, want %s", tc.e.Kind, tc.e.Value, got, tc.want)
		}
	}
}
