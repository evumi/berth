package routing

import (
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"gopkg.in/yaml.v3"
)

var update = flag.Bool("update", false, "rewrite golden files")

var now = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

func inst(id, svc, env, dep, addr string, w int) core.Instance {
	return core.Instance{ID: id, OrgID: "org1", ServiceID: svc, EnvironmentID: env, DeploymentID: dep, BackendAddr: addr, Weight: w, State: core.InstanceHealthy}
}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	p := filepath.Join("testdata", name+".golden")
	if *update {
		if err := os.WriteFile(p, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run with -update)", err)
	}
	if string(want) != string(got) {
		t.Fatalf("%s mismatch\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func TestRenderGolden(t *testing.T) {
	web := core.Service{ID: "svc_web", Port: 3000, Public: true, Health: core.HealthCheck{Path: "/healthz", TimeoutSeconds: 3}}
	api := core.Service{ID: "svc_api", Port: 8080, Public: true}
	worker := core.Service{ID: "svc_worker", Port: 0}
	private := core.Service{ID: "svc_priv", Port: 9000, Public: false}
	services := map[string]core.Service{web.ID: web, api.ID: api, worker.ID: worker, private.ID: private}
	cert := core.Certificate{ID: "crt_web", Domains: []string{"*.acme.apps.example.com"}, CertPEM: []byte("CERT"), NotAfter: now.Add(time.Hour)}
	expired := core.Certificate{ID: "crt_old", Domains: []string{"shop.example.org"}, CertPEM: []byte("OLD"), NotAfter: now.Add(-time.Hour)}
	unrelated := core.Certificate{ID: "crt_other", Domains: []string{"gone.example.org"}, CertPEM: []byte("X"), NotAfter: now.Add(time.Hour)}
	panel := core.Certificate{ID: "crt_panel", Domains: []string{"panel.example.com"}, CertPEM: []byte("P"), NotAfter: now.Add(time.Hour)}

	tests := []struct {
		name string
		in   Input
		opt  Options
	}{
		{name: "empty", in: Input{}},
		{
			name: "full",
			opt:  Options{PanelHost: "panel.example.com", PanelBackend: "http://127.0.0.1:7000", NodeTag: "a1b2c3d4"},
			in: Input{
				Instances: []core.Instance{
					inst("i3", "svc_web", "env_p", "dep2", "127.0.0.1:32003", 100),
					inst("i1", "svc_web", "env_p", "dep2", "127.0.0.1:32001", 100),
					inst("i4", "svc_api", "env_p", "dep_new", "127.0.0.1:32010", 10),
					inst("i5", "svc_api", "env_p", "dep_old", "127.0.0.1:32011", 90),
					inst("i6", "svc_api", "env_p", "dep_old", "127.0.0.1:32012", 90),
					inst("i7", "svc_web", "env_p", "dep1", "127.0.0.1:32000", 0), // draining
					inst("i8", "svc_worker", "env_p", "dep9", "", 100),
					inst("i9", "svc_priv", "env_p", "dep8", "127.0.0.1:32020", 100),
				},
				Services: services,
				Domains: []core.Domain{
					{ID: "dom_b", ServiceID: "svc_web", EnvironmentID: "env_p", Hostname: "web-production.acme.apps.example.com", Generated: true},
					{ID: "dom_a", ServiceID: "svc_api", EnvironmentID: "env_p", Hostname: "API.example.org"},
					{ID: "dom_c", ServiceID: "svc_web", EnvironmentID: "env_preview", Hostname: "nothing-live.example.org"},
					{ID: "dom_d", ServiceID: "svc_priv", EnvironmentID: "env_p", Hostname: "private.example.org"},
					{ID: "dom_e", ServiceID: "svc_web", EnvironmentID: "env_p", Hostname: "bad`host.example.org"},
				},
				Certs:    []core.Certificate{unrelated, cert, expired, panel},
				Now:      now,
				Previews: map[string]bool{"env_preview": true},
			},
		},
		{
			name: "passthrough",
			opt: Options{PanelHost: "panel.example.com", Passthrough: []Passthrough{
				{Name: "headscale", Host: "mesh.example.com", Backend: "127.0.0.1:8085"},
				{Name: "derp", Host: "DERP.example.com", Backend: "127.0.0.1:8085"},
				{Name: "bad", Host: "bad`host", Backend: "127.0.0.1:1"}, // never rendered
			}},
			in: Input{Certs: []core.Certificate{panel}, Now: now},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r1, err := Render(tt.in, tt.opt)
			if err != nil {
				t.Fatal(err)
			}
			golden(t, tt.name, r1.YAML)
			// Determinism: shuffled input gives identical output.
			rev := tt.in
			rev.Instances = append([]core.Instance(nil), tt.in.Instances...)
			for i, j := 0, len(rev.Instances)-1; i < j; i, j = i+1, j-1 {
				rev.Instances[i], rev.Instances[j] = rev.Instances[j], rev.Instances[i]
			}
			r2, _ := Render(rev, tt.opt)
			if r1.Hash != r2.Hash || string(r1.YAML) != string(r2.YAML) {
				t.Fatal("render is not deterministic")
			}
		})
	}

	r, _ := Render(tests[1].in, tests[1].opt)
	var ids []string
	for _, c := range r.Certs {
		ids = append(ids, c.ID)
	}
	if strings.Join(ids, ",") != "crt_panel,crt_web" {
		t.Fatalf("certs = %v", ids)
	}
	want := configMarkerPrefix + r.Hash + ",svc-svc_api-env_p,svc-svc_api-env_p-w10,svc-svc_api-env_p-w90,svc-svc_web-env_p"
	if strings.Join(r.ExpectServices, ",") != want {
		t.Fatalf("expect = %v", r.ExpectServices)
	}
	// A renewed cert with the same id must change the document as well as its hash, so
	// Traefik reloads it and the old service names cannot acknowledge the renewal.
	in2 := tests[1].in
	in2.Certs = []core.Certificate{unrelated, {ID: cert.ID, Domains: cert.Domains, CertPEM: []byte("RENEWED"), NotAfter: cert.NotAfter}, panel}
	r2, _ := Render(in2, tests[1].opt)
	if string(r2.YAML) == string(r.YAML) || r2.Hash == r.Hash {
		t.Fatal("cert renewal must change the hash and confirmation marker")
	}
}

// TestCompressAttachedToTenantEdgeAndPanelNotACME proves berth-compress reaches every router
// rendered for a tenant host (direct and edge-fronted), the "-read" variant, and the panel
// itself, but never the ACME challenge router or the bare HTTP->HTTPS redirect (no body to
// compress on either). It also pins the compress middleware's own settings.
func TestCompressAttachedToTenantEdgeAndPanelNotACME(t *testing.T) {
	web := core.Service{ID: "svc_web", Port: 3000, Public: true}
	in := Input{
		Services:  map[string]core.Service{web.ID: web},
		Instances: []core.Instance{inst("i", "svc_web", "env_p", "dep", "127.0.0.1:32000", 100)},
		Domains:   []core.Domain{{ID: "dom_web", ServiceID: "svc_web", EnvironmentID: "env_p", Hostname: "app.example.com"}},
	}
	r, err := Render(in, Options{PanelHost: "panel.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	var d doc
	if err := yaml.Unmarshal(r.YAML, &d); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"berth-panel", "dom-dom_web", "dom-dom_web-read", "berth-not-found"} {
		rt, ok := d.HTTP.Routers[name]
		if !ok {
			t.Fatalf("missing router %s", name)
		}
		if !slices.Contains(rt.Middlewares, compressMiddleware) {
			t.Fatalf("%s: compress missing: %v", name, rt.Middlewares)
		}
	}
	for _, name := range []string{"berth-acme", "berth-http-redirect"} {
		rt, ok := d.HTTP.Routers[name]
		if !ok {
			t.Fatalf("missing router %s", name)
		}
		if slices.Contains(rt.Middlewares, compressMiddleware) {
			t.Fatalf("%s: compress must not be attached", name)
		}
	}
	mw, ok := d.HTTP.Middlewares[compressMiddleware]
	if !ok || mw.Compress == nil {
		t.Fatal("berth-compress middleware definition missing")
	}
	if mw.Compress.MinResponseBodyBytes != 1024 ||
		!slices.Equal(mw.Compress.Encodings, []string{"zstd", "br", "gzip"}) ||
		!slices.Contains(mw.Compress.ExcludedContentTypes, "text/event-stream") ||
		!slices.Contains(mw.Compress.ExcludedContentTypes, "application/grpc") {
		t.Fatalf("compress settings: %+v", mw.Compress)
	}
	// Edge-fronted (protected/toolbar) hosts go through the edge proxy's own router, not a
	// direct service: compress belongs there too.
	er, err := Render(edgeInput(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	var ed doc
	if err := yaml.Unmarshal(er.YAML, &ed); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dom-dom_shop", "dom-dom_pr1", "wake-dom_pr2"} {
		rt, ok := ed.HTTP.Routers[name]
		if !ok {
			t.Fatalf("missing edge router %s", name)
		}
		if !slices.Contains(rt.Middlewares, compressMiddleware) {
			t.Fatalf("edge router %s: compress missing: %v", name, rt.Middlewares)
		}
	}
}

// The platform's shared *.db.<BaseDomain> database-external-access certificate
// (core.Certificate.Purpose == "db-external") has no route host, so Render must never select
// or push it to Traefik even when it is present in Certs alongside ordinary routing certs.
func TestRenderExcludesDBCertificate(t *testing.T) {
	web := core.Service{ID: "svc_web", Port: 3000, Public: true}
	dbCert := core.Certificate{ID: "crt_db", Domains: []string{"*.db.example.com"}, CertPEM: []byte("DB"), NotAfter: now.Add(time.Hour), Purpose: "db-external"}
	webCert := core.Certificate{ID: "crt_web", Domains: []string{"*.acme.apps.example.com"}, CertPEM: []byte("WEB"), NotAfter: now.Add(time.Hour)}
	in := Input{
		Services: map[string]core.Service{web.ID: web},
		Domains: []core.Domain{
			{ID: "dom_web", ServiceID: "svc_web", EnvironmentID: "env_p", Hostname: "web-production.acme.apps.example.com", Generated: true},
		},
		Certs: []core.Certificate{dbCert, webCert},
		Now:   now,
	}
	r, err := Render(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range r.Certs {
		if c.ID == dbCert.ID {
			t.Fatalf("db-external certificate was pushed to Traefik: %+v", r.Certs)
		}
	}
	if len(r.Certs) != 1 || r.Certs[0].ID != webCert.ID {
		t.Fatalf("certs = %+v", r.Certs)
	}
}

func TestMatches(t *testing.T) {
	tests := []struct {
		name, host string
		want       bool
	}{
		{"a.example.com", "a.example.com", true},
		{"*.example.com", "a.example.com", true},
		{"*.example.com", "a.b.example.com", false},
		{"*.example.com", "example.com", false},
		{"A.example.com", "a.EXAMPLE.com", true},
	}
	for _, tt := range tests {
		if got := Matches(tt.name, tt.host); got != tt.want {
			t.Errorf("Matches(%q, %q) = %v", tt.name, tt.host, got)
		}
	}
}

type fakeSender struct {
	mu     sync.Mutex
	got    map[string][]*agentpb.ApplyRoutes
	fail   map[string]string
	unconf map[string]bool
	newer  string
}

func (f *fakeSender) Send(ctx context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got[node] = append(f.got[node], m.GetRoutes())
	if e := f.fail[node]; e != "" {
		return &agentpb.CommandResult{Ok: false, Error: e}, nil
	}
	v := m.GetRoutes().Version
	if f.newer != "" { // like the agent: a stale push is ignored and not confirmed
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: f.newer}}}, nil
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: v, Confirmed: !f.unconf[node]}}}, nil
}

type ingress []core.Node

func (i ingress) IngressNodes(context.Context) ([]core.Node, error) { return i, nil }

type kek struct{}

func (kek) OpenCertKey(id string, c, n []byte) ([]byte, error) {
	return append([]byte("plain:"+id+":"), c...), nil
}

func TestRefresher(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org1")
	_ = os.CreateService(ctx, &core.Service{ID: "svc_web", Port: 3000, Public: true})
	_ = os.CreateInstance(ctx, &core.Instance{ID: "i1", ServiceID: "svc_web", EnvironmentID: "env1", BackendAddr: "127.0.0.1:1", Weight: 100, State: core.InstanceHealthy})
	_ = os.CreateDomain(ctx, &core.Domain{ID: "d1", ServiceID: "svc_web", EnvironmentID: "env1", Hostname: "web.example.org"})
	_ = st.System().UpsertCertificate(ctx, &core.Certificate{ID: "c1", Domains: []string{"web.example.org"}, CertPEM: []byte("C"), KeyCipher: []byte("K"), NotAfter: time.Now().Add(time.Hour)})
	// An instance of a deleted service is skipped, not an error.
	_ = st.Org("org2").CreateInstance(ctx, &core.Instance{ID: "i2", ServiceID: "svc_gone", EnvironmentID: "env1", BackendAddr: "127.0.0.1:2", Weight: 100, State: core.InstanceHealthy})

	fs := &fakeSender{got: map[string][]*agentpb.ApplyRoutes{}, fail: map[string]string{}, unconf: map[string]bool{}}
	r := NewRefresher(st, fs, ingress{{ID: "n1"}, {ID: "n2"}}, kek{}, Options{}, nil)
	if err := r.RefreshRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fs.got["n1"]) != 1 || len(fs.got["n2"]) != 1 {
		t.Fatalf("pushes = %v", fs.got)
	}
	m := fs.got["n1"][0]
	if len(m.Certs) != 1 || string(m.Certs[0].KeyPem) != "plain:c1:K" || m.Certs[0].Name != "c1" {
		t.Fatalf("certs = %v", m.Certs)
	}
	if !strings.Contains(string(m.TraefikYaml), "svc-svc_web-env1") || strings.Contains(string(m.TraefikYaml), "svc_gone") {
		t.Fatalf("yaml:\n%s", m.TraefikYaml)
	}
	// Unchanged content keeps the version; a change produces a larger one.
	_ = r.RefreshNode(ctx, "n1")
	if fs.got["n1"][1].Version != m.Version {
		t.Fatal("version changed without content change")
	}
	_ = os.CreateInstance(ctx, &core.Instance{ID: "i3", ServiceID: "svc_web", EnvironmentID: "env1", BackendAddr: "127.0.0.1:3", Weight: 100, State: core.InstanceHealthy})
	_ = r.RefreshNode(ctx, "n1")
	if v := fs.got["n1"][2].Version; v <= m.Version {
		t.Fatalf("version %q not greater than %q", v, m.Version)
	}

	fs.fail["n2"] = "disk full"
	fs.unconf["n1"] = true
	err := r.RefreshRoutes(ctx)
	if err == nil || !strings.Contains(err.Error(), "n2") || !strings.Contains(err.Error(), "disk full") || errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("err = %v", err)
	}
	// Unconfirmed only: retried once, then reported as ErrUnconfirmed.
	delete(fs.fail, "n2")
	before := len(fs.got["n1"])
	err = r.RefreshRoutes(ctx)
	if !errors.Is(err, ErrUnconfirmed) || !strings.Contains(err.Error(), "n1") || len(fs.got["n1"]) != before+2 {
		t.Fatalf("err = %v, pushes = %d", err, len(fs.got["n1"])-before)
	}
	// An agent that keeps reporting a newer version never applied ours: not confirmed.
	fs.unconf["n1"] = false
	fs.newer = "zzzz-not-ours"
	if err := r.RefreshRoutes(ctx); err == nil || !strings.Contains(err.Error(), "newer than the one pushed") {
		t.Fatalf("stale push treated as confirmed: %v", err)
	}
	fs.newer = ""
	if err := NewRefresher(st, fs, ingress{}, kek{}, Options{}, nil).RefreshRoutes(ctx); err != nil {
		t.Fatalf("no ingress must not fail: %v", err)
	}
}

func TestValidatePassthrough(t *testing.T) {
	if err := ValidatePassthrough([]Passthrough{{Name: "derp", Host: "derp.example.com", Backend: "100.64.0.1:8085"}}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []Passthrough{
		{Name: "a", Host: "x`y", Backend: "127.0.0.1:1"},
		{Name: "b", Host: "derp.example.com", Backend: "127.0.0.1"},
		{Name: "c", Host: "derp.example.com", Backend: "127.0.0.1:0"},
		{Name: "d", Host: "derp.example.com", Backend: "bad host:1"},
	} {
		if err := ValidatePassthrough([]Passthrough{p}); err == nil {
			t.Fatalf("%s accepted", p.Name)
		}
	}
}

// Multi-ingress: the control node gets the passthrough routes and the loopback panel backend;
// other ingress nodes get the panel over the mesh and no passthrough.
func TestRefresherMultiIngress(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	ctl := core.Node{ID: "n_ctl", Ingress: true, Worker: true, BackendIP: "100.64.0.1"}
	ing := core.Node{ID: "n_ing", Ingress: true, Worker: true, BackendIP: "100.64.0.2"}
	_ = st.System().UpsertNode(ctx, &ctl)
	_ = st.System().UpsertNode(ctx, &ing)
	fs := &fakeSender{got: map[string][]*agentpb.ApplyRoutes{}, fail: map[string]string{}, unconf: map[string]bool{}}
	opts := Options{
		PanelBackend: "http://127.0.0.1:7000", RemotePanelPort: 7000,
		Passthrough: []Passthrough{{Name: "derp", Host: "derp.example.com", Backend: "127.0.0.1:8085"}},
	}
	r := NewRefresher(st, fs, ingress{ctl, ing}, kek{}, opts, nil)
	r.SetControl(func(n core.Node) bool { return n.BackendIP == "100.64.0.1" })
	if err := r.RefreshRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	c, o := string(fs.got["n_ctl"][0].TraefikYaml), string(fs.got["n_ing"][0].TraefikYaml)
	if !strings.Contains(c, "HostSNI(`derp.example.com`)") || !strings.Contains(c, "passthrough: true") || !strings.Contains(c, "url: http://127.0.0.1:7000") {
		t.Fatalf("control document:\n%s", c)
	}
	if strings.Contains(o, "HostSNI") || !strings.Contains(o, "url: http://100.64.0.1:7000") {
		t.Fatalf("other ingress document:\n%s", o)
	}
	if fs.got["n_ctl"][0].Version != fs.got["n_ing"][0].Version {
		t.Fatal("one push, one version")
	}
	// A fixed remote backend (--http on the mesh IP) wins.
	opts.RemotePanelBackend = "http://100.64.0.1:7000"
	opts.PanelBackend = "http://100.64.0.1:7000"
	r2 := NewRefresher(st, fs, ingress{ctl, ing}, kek{}, opts, nil)
	r2.SetControl(func(n core.Node) bool { return n.ID == "n_ctl" })
	if err := r2.RefreshNode(ctx, "n_ing"); err != nil {
		t.Fatal(err)
	}
	if o := string(fs.got["n_ing"][1].TraefikYaml); !strings.Contains(o, "url: http://100.64.0.1:7000") {
		t.Fatalf("other ingress document:\n%s", o)
	}
}
