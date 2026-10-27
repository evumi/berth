package traefik

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
)

func TestApplyWaitsForChangedDocumentNotExistingServiceNames(t *testing.T) {
	for _, change := range []string{"backend", "certificate", "panel-only"} {
		t.Run(change, func(t *testing.T) {
			in := routing.Input{Now: time.Now(),
				Services:  map[string]core.Service{"app": {ID: "app", Public: true, Port: 3000}},
				Instances: []core.Instance{{ServiceID: "app", EnvironmentID: "env", BackendAddr: "127.0.0.1:32000", State: core.InstanceHealthy, Weight: 100}},
				Domains:   []core.Domain{{ID: "domain", ServiceID: "app", EnvironmentID: "env", Hostname: "app.example.com"}},
				Certs:     []core.Certificate{{ID: "cert", Domains: []string{"app.example.com"}, CertPEM: []byte("OLD-CERT"), NotAfter: time.Now().Add(time.Hour)}},
			}
			if change == "panel-only" {
				in = routing.Input{}
			}
			old, err := routing.Render(in, routing.Options{})
			if err != nil {
				t.Fatal(err)
			}
			opt := routing.Options{}
			switch change {
			case "backend":
				in.Instances[0].BackendAddr = "127.0.0.1:32001"
			case "certificate":
				in.Certs[0].CertPEM = []byte("RENEWED-CERT")
			case "panel-only":
				opt.PanelHost = "panel.example.com"
			}
			next, err := routing.Render(in, opt)
			if err != nil || old.Hash == next.Hash {
				t.Fatalf("changed state did not change document identity: %v", err)
			}
			qualified := func(names []string) []string {
				out := make([]string, len(names))
				for i, name := range names {
					out[i] = name + "@file"
				}
				return out
			}
			ft := newFakeTraefik(t)
			ft.services.Store(qualified(old.ExpectServices))
			w := newWriter(t, ft.srv.URL)
			w.ConfirmTimeout = 40 * time.Millisecond
			req := &agentpb.ApplyRoutes{Version: "2", TraefikYaml: next.YAML, ExpectServices: next.ExpectServices}
			res, warning, err := w.Apply(context.Background(), req)
			if err != nil || res.Confirmed || !strings.Contains(warning, "berth-config-"+next.Hash) {
				t.Fatalf("old document confirmed a new %s: confirmed=%v warning=%q err=%v", change, res.GetConfirmed(), warning, err)
			}
			ft.services.Store(qualified(next.ExpectServices))
			res, warning, err = w.Apply(context.Background(), req)
			if err != nil || !res.GetConfirmed() || warning != "" {
				t.Fatalf("loaded document did not confirm: confirmed=%v warning=%q err=%v", res.GetConfirmed(), warning, err)
			}
		})
	}
}
