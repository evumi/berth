package waf

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/signing"
)

type plainBox struct{}

func (plainBox) SealOrgSecret(_ context.Context, org, _, id string, v []byte) ([]byte, []byte, error) {
	return append([]byte(org+id), v...), []byte("n"), nil
}
func (plainBox) OpenOrgSecret(_ context.Context, org, _, id string, c, _ []byte) ([]byte, error) {
	return c[len(org+id):], nil
}

type servedEdge struct{ ids []string }

func (e servedEdge) EdgeInput(context.Context, []core.Domain) (*routing.EdgeInput, error) {
	in := &routing.EdgeInput{Hosts: map[string]routing.EdgeHost{}}
	for _, id := range e.ids {
		in.Hosts[id] = routing.EdgeHost{}
	}
	return in, nil
}

func (w *world) eventKey(org, name string) string {
	_, v, err := w.m.CreateEventKey(w.ctx, w.db.Org(org), w.env(org, name), "usr")
	w.check(err)
	return v
}

func (w *world) tell(node, host, key string, ev core.WAFAppEvent) int {
	b, _ := json.Marshal(ev)
	id, secret, _ := strings.Cut(key, ".")
	r := httptest.NewRequest("POST", "http://"+host+core.WAFEventsPath, strings.NewReader(string(b)))
	r.Header.Set(signing.Header, signing.HeaderValue([]byte(secret), w.now(), b)+",k="+id)
	rec := httptest.NewRecorder()
	w.nodes[node].srv.ServeHTTP(rec, r)
	return rec.Code
}

// What the application tells one node counts on all of them: the client may be attacking through
// another. It stays in its environment.
func TestAppEventsReachTheOtherNodes(t *testing.T) {
	w := newWorld(t, "n1", "n2", "n3")
	w.m.c.Box = plainBox{}
	key := w.eventKey("org_a", "app")
	w.nodes["n3"].old = true
	w.routes()
	for i := range 7 {
		ev := core.WAFAppEvent{ID: string(rune('a' + i)), At: w.now(), Type: "signup_abuse", ClientIP: badClient, Severity: "high"}
		if c := w.tell("n1", "app.example", key, ev); c != 202 {
			t.Fatal(c)
		}
		if c := w.tell("n1", "shop.example", key, ev); c != 404 {
			t.Fatalf("taken at another project's host: %d", c)
		}
	}
	w.tick()
	w.m.det.events.wg.Wait()
	if w.nodes["n3"].events != 0 || w.nodes["n1"].events != 0 || w.nodes["n2"].events == 0 {
		t.Fatalf("sent to n1 %d, n2 %d, n3 %d times", w.nodes["n1"].events, w.nodes["n2"].events, w.nodes["n3"].events)
	}
	w.want(false, "n2", "app.example")
	// 80 points of the application's, and enough that the edge at n2 saw itself makes it a ban.
	for range core.WAFBanEvidenceRequests {
		w.get("n2", "app.example", badClient, "/.env")
	}
	w.want(true, "n2", "app.example")
	w.want(false, "n2", "shop.example")
	w.want(false, "n2", "other.example")
	w.tick()
	w.want(true, "n1", "app.example")
	// n1's limit and n2's ban are two entries of the same second, in either order.
	for _, d := range w.list("org_a", "app") {
		if d.Level != core.WAFLevelBan {
			continue
		}
		for _, s := range d.Signals {
			if s.Kind == core.WAFSignalApp && len(s.Types) == 1 && s.Types[0] == "signup_abuse" {
				return
			}
		}
		t.Fatalf("the evidence does not name the application's events: %+v", d.Signals)
	}
	t.Fatal("no ban is listed")
}

// A node's word about events is checked: an environment without a key cannot have reported any.
func TestRelayedEventsAreChecked(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.m.c.Box = plainBox{}
	w.eventKey("org_a", "app")
	ev := core.WAFAppEventReport{OrgID: "org_a", EnvironmentID: w.env("org_a", "shop"), Host: "shop.example", SignedAt: w.now(),
		Event: core.WAFAppEvent{ID: "x", At: w.now(), Type: "signup_abuse", ClientIP: badClient, Severity: "high"}}
	other := ev
	other.OrgID, other.EnvironmentID = "org_b", w.env("org_a", "app")
	w.m.relayEvents(w.ctx, "n1", []core.WAFAppEventReport{ev, other})
	w.m.det.events.wg.Wait()
	if n := w.nodes["n2"].events; n != 0 {
		t.Fatalf("passed on %d times", n)
	}
}

// Routes carry a key only to the hosts of its own environment, and only while detection is on.
func TestEventKeysInTheRoutes(t *testing.T) {
	w := newWorld(t)
	w.m.c.Box, w.m.c.Edge = plainBox{}, servedEdge{[]string{"dom_app", "dom_shop"}}
	first, second := w.eventKey("org_a", "app"), w.eventKey("org_a", "app")
	render := func() map[string]routing.EdgeHost {
		var ds []core.Domain
		for _, p := range []string{"prj_app", "prj_shop"} {
			d, err := w.db.Org("org_a").ProjectDomains(w.ctx, p)
			w.check(err)
			ds = append(ds, d...)
		}
		in, err := w.m.EdgeInput(w.ctx, ds)
		w.check(err)
		return in.Hosts
	}
	hs := render()
	got := hs["dom_app"].Detection.EventKeys
	if len(got) != 2 || got[0].ID+"."+got[0].Secret != second || got[1].ID+"."+got[1].Secret != first || len(hs["dom_shop"].Detection.EventKeys) != 0 {
		t.Fatalf("%+v %+v", got, hs["dom_shop"].Detection)
	}
	w.policy("org_a", "app", func(p *core.WAFDetectionPolicy) { p.Mode = core.WAFDetectOff })
	if d := render()["dom_app"].Detection; d == nil || d.Mode != core.WAFDetectOff || len(d.EventKeys) != 0 {
		t.Fatalf("%+v", d)
	}
}
