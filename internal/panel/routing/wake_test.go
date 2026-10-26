package routing

import (
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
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
