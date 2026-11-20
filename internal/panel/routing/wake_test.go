package routing

import (
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
)

func TestSleepingPreviewRoutesToPanel(t *testing.T) {
	svc := core.Service{ID: "svc_web", Port: 3000, Public: true}
	dom := core.Domain{ID: "dom_prev", ServiceID: svc.ID, EnvironmentID: "env_pr1", Hostname: "web-pr-1.acme.preview.example.com"}
	live := core.Domain{ID: "dom_live", ServiceID: svc.ID, EnvironmentID: "env_pr2", Hostname: "web-pr-2.acme.preview.example.com"}
	inst := core.Instance{ID: "ins_1", ServiceID: svc.ID, EnvironmentID: "env_pr2", State: core.InstanceHealthy, Weight: 100, BackendAddr: "127.0.0.1:4000"}
	for _, tc := range []struct {
		name     string
		sleeping map[string]bool
		wantWake bool
	}{
		{"asleep", map[string]bool{"env_pr1": true, "env_pr2": true}, true},
		{"not a preview", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Render(Input{Instances: []core.Instance{inst}, Services: map[string]core.Service{svc.ID: svc},
				Domains: []core.Domain{dom, live}, Now: time.Now(), Sleeping: tc.sleeping}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			y := string(r.YAML)
			if got := strings.Contains(y, "wake-dom_prev:") && strings.Contains(y, "Host(`web-pr-1.acme.preview.example.com`)"); got != tc.wantWake {
				t.Fatalf("wake route present = %v:\n%s", got, y)
			}
			// A routed environment always goes to its instances, never to the wake page.
			if strings.Contains(y, "wake-dom_live") || !strings.Contains(y, "dom-dom_live:") {
				t.Fatalf("live preview mis-routed:\n%s", y)
			}
		})
	}
}

// A paused service's hostnames answer with the paused page, also in a sleeping preview (its
// wake could not start the service) and never once an instance is routed.
func TestPausedServiceRoutesToPausedPage(t *testing.T) {
	paused := core.Service{ID: "svc_web", Port: 3000, Public: true, Paused: true}
	other := core.Service{ID: "svc_api", Port: 3000, Public: true}
	doms := []core.Domain{
		{ID: "dom_prod", ServiceID: paused.ID, EnvironmentID: "env_prod", Hostname: "web.example.com"},
		{ID: "dom_prev", ServiceID: paused.ID, EnvironmentID: "env_pr1", Hostname: "web-pr-1.preview.example.com"},
		{ID: "dom_api", ServiceID: other.ID, EnvironmentID: "env_prod", Hostname: "api.example.com"},
	}
	in := Input{Services: map[string]core.Service{paused.ID: paused, other.ID: other}, Domains: doms, Now: time.Now(),
		Sleeping: map[string]bool{"env_pr1": true}}
	r, err := Render(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	y := string(r.YAML)
	page := errorpage.Path(errorpage.ServicePaused)
	for _, want := range []string{"notready-dom_prod:", "notready-dom_prev:", "notready-dom_api:", "berth-page-paused", page, errorpage.Path(errorpage.DeploymentNotReady)} {
		if !strings.Contains(y, want) {
			t.Fatalf("missing %q:\n%s", want, y)
		}
	}
	if strings.Contains(y, "wake-dom_prev") {
		t.Fatalf("a paused service got the wake page:\n%s", y)
	}
	if got := strings.Count(y, "- berth-page-paused"); got != 2 {
		t.Fatalf("%d routers use the paused page, want 2:\n%s", got, y)
	}

	// A service that is not public had no route and gets none for being paused.
	private := paused
	private.Public = false
	in.Services[paused.ID] = private
	if r, err = Render(in, Options{}); err != nil {
		t.Fatal(err)
	}
	if y := string(r.YAML); strings.Contains(y, "berth-page-paused") || strings.Contains(y, "web.example.com") {
		t.Fatalf("a private paused service got a route:\n%s", y)
	}
	in.Services[paused.ID] = paused

	// An instance still routed (the pause has not stopped it yet) keeps serving.
	in.Instances = []core.Instance{{ID: "ins_1", ServiceID: paused.ID, EnvironmentID: "env_prod", State: core.InstanceHealthy, Weight: 100, BackendAddr: "127.0.0.1:4000"}}
	r, err = Render(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if y := string(r.YAML); !strings.Contains(y, "dom-dom_prod:") || strings.Contains(y, "notready-dom_prod:") {
		t.Fatalf("routed instance of a paused service:\n%s", y)
	}
}
