package uptime

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/store"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func lookupTable(m map[string][]string) func(context.Context, string) ([]netip.Addr, error) {
	return func(_ context.Context, host string) ([]netip.Addr, error) {
		ips, ok := m[host]
		if !ok {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		var out []netip.Addr
		for _, s := range ips {
			out = append(out, netip.MustParseAddr(s))
		}
		return out, nil
	}
}

func TestCheckURL(t *testing.T) {
	m := New(Config{Store: memstore.New(), Guard: outbound.PublicGuard{
		LocalAddrs: func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("203.0.114.7")} },
	}, Lookup: lookupTable(map[string][]string{
		"public.example.com":  {"93.184.216.34"},
		"rebind.example.com":  {"93.184.216.34", "10.0.0.5"},
		"meta.example.com":    {"169.254.169.254"},
		"panel.example.com":   {"203.0.114.7"},
		"mesh.example.com":    {"100.64.0.3"},
		"v6local.example.com": {"fd7a:115c:a1e0::5"},
	})})
	tests := []struct {
		url string
		ok  bool
	}{
		{"https://public.example.com/health", true},
		{"http://public.example.com:8080/", true},
		{"https://unknown.example.com/", true}, // DNS not set up yet: allowed, probes report dns
		{"https://93.184.216.34/", true},
		{"https://panel.example.com/", true}, // the host's ingress port
		{"https://panel.example.com:7000/", false},
		{"https://rebind.example.com/", false},
		{"http://meta.example.com/latest/meta-data", false},
		{"http://169.254.169.254/", false},
		{"http://127.0.0.1:7000/", false},
		{"http://[::1]/", false},
		{"http://10.0.0.1/", false},
		{"http://100.64.1.1/", false},
		{"https://mesh.example.com/", false},
		{"https://v6local.example.com/", false},
		{"http://localhost/", false},
		{"http://svc.berth.internal/", false},
		{"ftp://public.example.com/", false},
		{"https://user:pw@public.example.com/", false},
		{"https:///nohost", false},
		{"public.example.com", false},
		{"https://public.example.com/a b", false},
		{"https://public.example.com:99999/", false},
		{"https://public.example.com/" + strings.Repeat("a", 2100), false},
	}
	for _, tc := range tests {
		t.Run(tc.url[:min(len(tc.url), 60)], func(t *testing.T) {
			_, err := m.checkURL(context.Background(), tc.url)
			if tc.ok && err != nil {
				t.Fatalf("refused: %v", err)
			}
			var ie *InputError
			if !tc.ok && !errors.As(err, &ie) {
				t.Fatalf("accepted (err %v)", err)
			}
		})
	}
}

func TestMonitorValidationAndLimits(t *testing.T) {
	ctx := context.Background()
	ms := memstore.New()
	must(t, ms.System().CreateOrg(ctx, &core.Org{ID: "org_a", Slug: "a", Name: "a"}, "usr", &core.OrgKey{}))
	must(t, ms.System().CreateOrg(ctx, &core.Org{ID: "org_b", Slug: "b", Name: "b"}, "usr", &core.OrgKey{}))
	p := &core.Project{ID: "prj_a", Name: "shop"}
	env, err := ms.Org("org_a").CreateProject(ctx, p)
	must(t, err)
	must(t, ms.Org("org_a").CreateService(ctx, &core.Service{ID: "svc_a", ProjectID: p.ID, Name: "web"}))
	must(t, ms.Org("org_a").CreateDomain(ctx, &core.Domain{ID: "dom_a", ServiceID: "svc_a", EnvironmentID: env.ID, Hostname: "shop.example.com"}))
	m := New(Config{Store: ms, Lookup: lookupTable(map[string][]string{"shop.example.com": {"93.184.216.34"}})})
	s := func(v string) *string { return &v }
	i := func(v int) *int { return &v }
	tests := []struct {
		name  string
		in    Input
		field string
	}{
		{"no url", Input{}, "url"},
		{"method", Input{URL: s("https://shop.example.com/"), Method: s("POST")}, "method"},
		{"interval", Input{URL: s("https://shop.example.com/"), IntervalSeconds: i(10)}, "interval_seconds"},
		{"timeout", Input{URL: s("https://shop.example.com/"), IntervalSeconds: i(30), TimeoutSeconds: i(30)}, "timeout_seconds"},
		{"status range", Input{URL: s("https://shop.example.com/"), StatusMin: i(500), StatusMax: i(400)}, "status_min"},
		{"keyword on head", Input{URL: s("https://shop.example.com/"), Method: s("HEAD"), Keyword: s("ok")}, "keyword"},
		{"failures", Input{URL: s("https://shop.example.com/"), FailuresBeforeAlert: i(0)}, "failures_before_alert"},
		{"half link", Input{URL: s("https://shop.example.com/"), ServiceID: s("svc_a")}, "environment_id"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := m.Create(ctx, "org_a", tc.in, "usr")
			var ie *InputError
			if !errors.As(err, &ie) || ie.Field != tc.field {
				t.Fatalf("want field %s, got %v", tc.field, err)
			}
		})
	}
	mon, err := m.MonitorDomain(ctx, "org_a", "svc_a", "dom_a", "usr")
	must(t, err)
	if mon.URL != "https://shop.example.com/" || mon.ServiceID != "svc_a" || mon.Status != "pending" || mon.IntervalSeconds != 60 || mon.FailuresBeforeAlert != 3 {
		t.Fatalf("one-click monitor %+v", mon)
	}
	if _, err := m.MonitorDomain(ctx, "org_a", "svc_a", "dom_a", "usr"); err == nil {
		t.Fatal("second monitor for the same domain")
	}
	// Another org's service, domain and monitor are not found.
	if _, err := m.MonitorDomain(ctx, "org_b", "svc_a", "dom_a", "usr"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org one-click: %v", err)
	}
	if _, err := m.Create(ctx, "org_b", Input{URL: s("https://other.example.com/"), ServiceID: s("svc_a"), EnvironmentID: s(env.ID)}, "usr"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org link: %v", err)
	}
	if _, err := m.Monitor(ctx, "org_b", mon.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org read: %v", err)
	}
	if _, err := m.Update(ctx, "org_b", mon.ID, Input{Enabled: new(bool)}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org update: %v", err)
	}
	if _, err := m.Delete(ctx, "org_b", mon.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org delete: %v", err)
	}
	list, err := m.ServiceMonitors(ctx, "org_a", "svc_a", env.ID)
	must(t, err)
	if len(list) != 1 || list[0].ID != mon.ID {
		t.Fatalf("service monitors %+v", list)
	}
}

// probeWorld serves "public" from one loopback server; the dial hook refuses every other
// address the way the real guard refuses private ones.
func probeWorld(t *testing.T, public http.Handler) (*Manager, *httptest.Server, *httptest.Server) {
	t.Helper()
	pub := httptest.NewServer(public)
	t.Cleanup(pub.Close)
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("secret admin")) }))
	t.Cleanup(internal.Close)
	allowed := pub.Listener.Addr().String()
	m := New(Config{Store: memstore.New(), Log: slog.New(slog.DiscardHandler)})
	m.cfg.control = func(_, address string, _ syscall.RawConn) error {
		if address != allowed {
			return outbound.ErrPrivateAddress
		}
		return nil
	}
	m.probe = newProber(m.cfg)
	return m, pub, internal
}

func TestProbe(t *testing.T) {
	var internalURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("all systems operational")) })
	mux.HandleFunc("/fail", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	mux.HandleFunc("/to-internal", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, internalURL, http.StatusFound) })
	mux.HandleFunc("/loop", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/loop", http.StatusFound) })
	mux.HandleFunc("/to-ftp", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "ftp://example.com/", http.StatusFound)
	})
	mux.HandleFunc("/hop", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/ok", http.StatusMovedPermanently) })
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) { time.Sleep(1500 * time.Millisecond) })
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", maxBodyRead)))
		_, _ = w.Write([]byte("needle"))
	})
	m, pub, internal := probeWorld(t, mux)
	internalURL = internal.URL + "/"
	tests := []struct {
		name    string
		path    string
		method  string
		keyword string
		timeout int
		ok      bool
		class   string
		status  int
	}{
		{"up", "/ok", "GET", "", 5, true, "", 200},
		{"keyword found", "/ok", "GET", "operational", 5, true, "", 200},
		{"keyword missing", "/ok", "GET", "outage", 5, false, ErrKeyword, 200},
		{"head", "/ok", "HEAD", "", 5, true, "", 200},
		{"status out of range", "/fail", "GET", "", 5, false, ErrStatus, 503},
		{"redirect followed", "/hop", "GET", "operational", 5, true, "", 200},
		{"redirect to an internal address", "/to-internal", "GET", "", 5, false, ErrBlocked, 0},
		{"redirect loop", "/loop", "GET", "", 5, false, ErrRedirect, 0},
		{"redirect to another scheme", "/to-ftp", "GET", "", 5, false, ErrRedirect, 0},
		{"timeout", "/slow", "GET", "", 1, false, ErrTimeout, 0},
		{"keyword past the read cap", "/big", "GET", "needle", 5, false, ErrKeyword, 200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mon := store.UptimeMonitor{ID: "upm", URL: pub.URL + tc.path, Method: tc.method, Keyword: tc.keyword, TimeoutSeconds: tc.timeout,
				StatusMin: 200, StatusMax: 399}
			c := m.probe.check(context.Background(), mon, time.Now)
			if c.OK != tc.ok || c.ErrorClass != tc.class || c.StatusCode != tc.status {
				t.Fatalf("check %+v", c)
			}
		})
	}
}

func TestProbeDefaultGuardRefusesLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	m := New(Config{Store: memstore.New()})
	c := m.probe.check(context.Background(), store.UptimeMonitor{URL: srv.URL, Method: "GET", TimeoutSeconds: 2, StatusMin: 200, StatusMax: 399}, time.Now)
	if c.OK || c.ErrorClass != ErrBlocked {
		t.Fatalf("loopback probe %+v", c)
	}
	// The development switch lets it through.
	dev := New(Config{Store: memstore.New(), AllowPrivate: true})
	if c := dev.probe.check(context.Background(), store.UptimeMonitor{URL: srv.URL, Method: "GET", TimeoutSeconds: 2, StatusMin: 200, StatusMax: 399}, time.Now); !c.OK {
		t.Fatalf("allow-private probe %+v", c)
	}
}

func TestRunRecordsChecks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer srv.Close()
	ms := memstore.New()
	must(t, ms.System().CreateOrg(ctx, &core.Org{ID: "org_a", Slug: "a", Name: "a"}, "usr", &core.OrgKey{}))
	m := New(Config{Store: ms, AllowPrivate: true, Tick: 10 * time.Millisecond, Log: slog.New(slog.DiscardHandler)})
	u := srv.URL + "/"
	f := 2
	mon, err := m.Create(ctx, "org_a", Input{URL: &u, FailuresBeforeAlert: &f, IntervalSeconds: ptrInt(30), TimeoutSeconds: ptrInt(2)}, "usr")
	must(t, err)
	go m.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := ms.Org("org_a").UptimeMonitor(ctx, mon.ID)
		must(t, err)
		if !got.LastCheckedAt.IsZero() {
			if got.Status != "degraded" || got.ConsecutiveFailures != 1 || got.LastStatusCode != 500 || got.LastError != ErrStatus {
				t.Fatalf("after first probe %+v", got)
			}
			v, err := m.Monitor(ctx, "org_a", mon.ID)
			must(t, err)
			if len(v.Checks) != 1 || v.Uptime24h == nil || *v.Uptime24h != 0 {
				t.Fatalf("view %+v", v)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no probe within 5 s")
}

func ptrInt(v int) *int { return &v }
