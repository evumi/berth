package notify

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestHonkValidation(t *testing.T) {
	f := setup(t, Config{})
	tok := "aZ3kQ9xT:Gw2K7mxSecret"
	bad := []struct {
		in    ChannelInput
		field string
	}{
		{ChannelInput{Kind: "honk"}, ".bot_token"},
		{ChannelInput{Kind: "honk", BotToken: new("no-colon-token-here")}, ".bot_token"},
		{ChannelInput{Kind: "honk", BotToken: new(tok), Target: "https://g.example/path"}, ".target"},
		{ChannelInput{Kind: "honk", BotToken: new(tok), Target: "ftp://g.example"}, ".target"},
	}
	for _, c := range bad {
		_, err := f.n.Put(context.Background(), f.org, "", []ChannelInput{c.in})
		var ie *InputError
		if !errors.As(err, &ie) || !strings.HasSuffix(ie.Field, c.field) {
			t.Errorf("%+v: %v", c.in, err)
		}
	}
	if _, err := f.n.Put(context.Background(), f.org, "", []ChannelInput{{Kind: "honk", BotToken: new(tok), Format: FormatWidget}}); err != nil {
		t.Fatal(err)
	}
}

func TestHonkDelivers(t *testing.T) {
	f := setup(t, Config{})
	h := newHook(t)
	tok := "aZ3kQ9xT:Gw2K7mxSecret"
	if _, err := f.n.Put(context.Background(), f.org, "en", []ChannelInput{{Kind: "honk", BotToken: new(tok), Target: h.srv.URL, Format: FormatWidget}}); err != nil {
		t.Fatal(err)
	}
	f.n.Notify(Event{Kind: DeploymentFailed, OrgID: f.org, Project: "shop", Service: "web", Environment: "production", DeploymentID: "dep_1", Detail: "build failed"})
	f.n.Wait()
	if h.count() != 1 {
		t.Fatalf("requests = %d", h.count())
	}
	if p := h.reqs[0].URL.Path; p != "/bot"+tok+"/sendMessage" {
		t.Fatalf("path %s", p)
	}
	var m map[string]any
	if err := json.Unmarshal(h.body[0], &m); err != nil {
		t.Fatal(err)
	}
	if m["id"] != "deployment:dep_1" || m["html"] == nil || m["body"] == "" || m["level"] != "timeSensitive" {
		t.Fatalf("body %v", m)
	}
}

func TestHonkWidgetSettlesOnlyExistingCards(t *testing.T) {
	f := setup(t, Config{})
	h := newHook(t)
	tok := "aZ3kQ9xT:Gw2K7mxSecret"
	if _, err := f.n.Put(context.Background(), f.org, "en", []ChannelInput{{Kind: "honk", BotToken: new(tok), Target: h.srv.URL, Format: FormatWidget, Events: []string{DeploymentFailed}}}); err != nil {
		t.Fatal(err)
	}
	ev := func(kind string, id string) Event {
		return Event{Kind: kind, OrgID: f.org, Project: "shop", Service: "web", Environment: "production", DeploymentID: id}
	}
	// A success the channel did not subscribe to, with no card sent before: nothing.
	f.n.Notify(ev(DeploymentLive, "dep_1"))
	f.n.Wait()
	if h.count() != 0 {
		t.Fatalf("unsubscribed outcome sent %d messages", h.count())
	}
	// A subscribed failure opens a card with the deployment's id; a later cancel settles it.
	f.n.Notify(ev(DeploymentFailed, "dep_2"))
	f.n.Wait()
	if h.count() != 1 {
		t.Fatalf("failure sent %d messages", h.count())
	}
}

func TestHonkGateway(t *testing.T) {
	tests := []struct {
		raw       string
		allowHTTP bool
		want      string
		ok        bool
	}{
		{"", false, DefaultHonkGateway, true},
		{"https://g.example/", false, "https://g.example", true},
		{"https://g.example:8443", false, "https://g.example:8443", true},
		{"http://g.example", false, "", false},
		{"http://127.0.0.1:9", true, "http://127.0.0.1:9", true},
		{"https://u:p@g.example", false, "", false},
		{"https://g.example/x", false, "", false},
		{"https://g.example/?a=b", false, "", false},
	}
	for _, tt := range tests {
		got, ok := honkGateway(tt.raw, tt.allowHTTP)
		if got != tt.want || ok != tt.ok {
			t.Errorf("honkGateway(%q, %v) = %q, %v", tt.raw, tt.allowHTTP, got, ok)
		}
	}
}

func TestHonkCardFitsLimits(t *testing.T) {
	// Honk's profile v1 limits, the same as Telegram's: 32 KB raw, 4 KB after zlib level 9.
	var buf bytes.Buffer
	w, _ := zlib.NewWriterLevel(&buf, zlib.BestCompression)
	w.Write([]byte(honkCard))
	w.Close()
	if len(honkCard) > 32*1024 || buf.Len() > 4*1024 {
		t.Fatalf("card is %d bytes, %d compressed", len(honkCard), buf.Len())
	}
	for _, bad := range []string{"<style", "<script", "<svg", "url("} {
		if strings.Contains(honkCard, bad) {
			t.Errorf("card contains %s, which Honk drops", bad)
		}
	}
}

func TestHonkData(t *testing.T) {
	dep := Event{Kind: DeploymentFailed, OrgID: "org_1", Project: "shop", Service: "web", Environment: "production", DeploymentID: "dep_1", Detail: "build failed"}
	m := honkCardData(widgetFor("en", dep, "https://panel.example/o/org_1/services/s/deployments/dep_1"))
	want := map[string]string{
		"b": "Failed", "h": "shop / web", "e": "Deployment · production", "c": honkTones["bad"].color, "k": honkTones["bad"].tint, "g": "!",
		"k0": "Deployment ID", "v0": "dep_1", "m0": "monospace", "x1": "none", "x2": "none", "xm": "none",
		"r": "build failed", "uc": "Open in Berth",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %q, want %q", k, m[k], v)
		}
	}
	for _, k := range []string{"xf", "x0", "xr", "xu"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s set: a shown section must not carry a hide key", k)
		}
	}

	alert := Event{Kind: HTTPErrors, OrgID: "org_1", Project: "shop", Service: "web", State: StateFiring, Value: 140, Threshold: 5, Window: 5 * time.Minute}
	m = honkCardData(widgetFor("en", alert, ""))
	if m["mp"] != "100.0" || m["mq"] != "5.0" || m["xm"] != "" || m["xu"] != "none" || m["xr"] != "none" {
		t.Errorf("meter card %v", m)
	}

	// A long reason is trimmed so the data stays within Honk's 1 KB.
	dep.Detail = strings.Repeat("失败原因", 400)
	b, _ := json.Marshal(honkCardData(widgetFor("zh", dep, "")))
	if len(b) > widgetDataMax {
		t.Fatalf("data is %d bytes", len(b))
	}
}
