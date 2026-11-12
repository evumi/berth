package api

import (
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestNormalizeKind(t *testing.T) {
	img := core.Source{Type: core.SourceImage, Image: "app:1"}
	tests := []struct {
		name  string
		svc   core.Service
		field string // "" = valid
	}{
		{"unset is http", core.Service{Source: img, Port: 8080}, ""},
		{"http without port", core.Service{Kind: core.ServiceHTTP, Source: img}, ""},
		{"unknown kind", core.Service{Kind: "worker", Source: img}, "kind"},
		{"grpc", core.Service{Kind: core.ServiceGRPC, Source: img, Port: 50051, Public: true, Health: core.HealthCheck{GRPCService: "pkg.v1.Users"}}, ""},
		{"grpc without port", core.Service{Kind: core.ServiceGRPC, Source: img}, "port"},
		{"grpc with http path", core.Service{Kind: core.ServiceGRPC, Source: img, Port: 50051, Health: core.HealthCheck{Path: "/healthz"}}, "health.path"},
		{"grpc service name syntax", core.Service{Kind: core.ServiceGRPC, Source: img, Port: 50051, Health: core.HealthCheck{GRPCService: "a b"}}, "health.grpc_service"},
		{"grpc service on http", core.Service{Kind: core.ServiceHTTP, Source: img, Port: 80, Health: core.HealthCheck{GRPCService: "pkg.Svc"}}, "health.grpc_service"},
		{"grpc command", core.Service{Kind: core.ServiceGRPC, Source: img, Port: 50051, Health: core.HealthCheck{Command: []string{"true"}}}, "health.command"},
		{"background", core.Service{Kind: core.ServiceBackground, Source: img, Health: core.HealthCheck{Command: []string{"/app/healthcheck", "--queue", "jobs"}}}, ""},
		{"background no command", core.Service{Kind: core.ServiceBackground, Source: img}, ""},
		{"background with port", core.Service{Kind: core.ServiceBackground, Source: img, Port: 8080}, "port"},
		{"background public", core.Service{Kind: core.ServiceBackground, Source: img, Public: true}, "public"},
		{"background http path", core.Service{Kind: core.ServiceBackground, Source: img, Health: core.HealthCheck{Path: "/"}}, "health.path"},
		{"background instance addressing", core.Service{Kind: core.ServiceBackground, Source: img, InstanceAddressing: true}, "instance_addressing"},
		{"command on http", core.Service{Kind: core.ServiceHTTP, Source: img, Port: 80, Health: core.HealthCheck{Command: []string{"true"}}}, "health.command"},
		{"empty program", core.Service{Kind: core.ServiceBackground, Source: img, Health: core.HealthCheck{Command: []string{" ", "x"}}}, "health.command"},
		{"nul in argument", core.Service{Kind: core.ServiceBackground, Source: img, Health: core.HealthCheck{Command: []string{"check", "a\x00b"}}}, "health.command"},
		{"too many arguments", core.Service{Kind: core.ServiceBackground, Source: img, Health: core.HealthCheck{Command: make33()}}, "health.command"},
		{"database stays http", core.Service{Kind: core.ServiceBackground, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}, "kind"},
		{"worker stays http", core.Service{Kind: core.ServiceGRPC, Source: core.Source{Type: core.SourceWorker}, Port: 3000}, "kind"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := tc.svc
			err := normalizeKind(&svc)
			if tc.field == "" {
				if err != nil {
					t.Fatalf("unexpected error %v", err)
				}
				if svc.Kind == "" {
					t.Fatal("kind left empty")
				}
				return
			}
			e, ok := err.(*Error)
			if !ok || e.Field != tc.field {
				t.Fatalf("got %v, want an error on %s", err, tc.field)
			}
		})
	}
}

func make33() []string {
	out := make([]string, 33)
	for i := range out {
		out[i] = "x"
	}
	return out
}

// The kind travels through the service API: created, read back, refused domains, and a
// service with domains cannot silently become a background service.
func TestServiceKindAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA

	var got core.Service
	c.must(200, "GET", base+"/services/"+w.svc, nil, &got)
	if got.Kind != core.ServiceHTTP {
		t.Fatalf("existing service kind %q, want http", got.Kind)
	}

	var bg core.Service
	c.must(201, "POST", base+"/projects/"+w.project+"/services", map[string]any{
		"name": "consumer", "kind": "background", "source": map[string]any{"type": "image", "image": "busybox:1.37"},
		"health": map[string]any{"command": []string{"/bin/check", "--queue", "jobs"}},
	}, &bg)
	if bg.Kind != core.ServiceBackground || bg.Port != 0 || len(bg.Health.Command) != 3 {
		t.Fatalf("background service %+v", bg)
	}
	// The merge decodes into a copy of the stored argv, never the stored one itself.
	var edited core.Service
	c.must(200, "PATCH", base+"/services/"+bg.ID, map[string]any{"health": map[string]any{"command": []string{"/bin/other"}}}, &edited)
	if len(edited.Health.Command) != 1 || edited.Health.Command[0] != "/bin/other" {
		t.Fatalf("command patch %+v", edited.Health)
	}
	r := c.do("POST", base+"/services/"+bg.ID+"/domains", map[string]string{"environment_id": w.prod, "hostname": "jobs.example.com"})
	if r.status != 422 || r.errCode() != "invalid" {
		t.Fatalf("domain on background: %d %s", r.status, r.body)
	}
	if r := c.do("POST", base+"/projects/"+w.project+"/services", map[string]any{
		"name": "bad", "kind": "background", "port": 8080, "source": map[string]any{"type": "image", "image": "busybox:1.37"},
	}); r.status != 422 {
		t.Fatalf("background with a port: %d %s", r.status, r.body)
	}

	// w.svc has a custom domain: becoming a background service would orphan it.
	if r := c.do("PATCH", base+"/services/"+w.svc, map[string]any{"kind": "background", "port": 0, "public": false, "health": map[string]any{"path": ""}}); r.status != 422 {
		t.Fatalf("background with domains: %d %s", r.status, r.body)
	}

	var g core.Service
	c.must(200, "PATCH", base+"/services/"+w.svc, map[string]any{"kind": "grpc", "port": 50051, "health": map[string]any{"path": "", "grpc_service": "shop.v1.Cart"}}, &g)
	if g.Kind != core.ServiceGRPC || g.Health.GRPCService != "shop.v1.Cart" {
		t.Fatalf("grpc patch %+v", g)
	}
}
