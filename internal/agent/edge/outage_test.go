package edge

import (
	"log/slog"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

type outageClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *outageClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *outageClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func outageEdge(t *testing.T, hosts ...*agentpb.EdgeHost) (*Server, *outageClock) {
	t.Helper()
	clk := &outageClock{t: time.Unix(1_700_000_000, 0)}
	e := New(Config{Log: slog.New(slog.NewTextHandler(&syncBuf{}, nil)), Now: clk.now})
	if err := e.Apply(&agentpb.ApplyEdge{Version: "1", Hosts: hosts}); err != nil {
		t.Fatal(err)
	}
	return e, clk
}

func outageHost(h string, backends ...string) *agentpb.EdgeHost {
	eh := &agentpb.EdgeHost{Host: h, ServiceId: "svc1", EnvId: "env1", HealthPath: "/ready"}
	for _, b := range backends {
		eh.Backends = append(eh.Backends, &agentpb.EdgeBackend{Url: b})
	}
	return eh
}

func failCheck(e *Server, clk *outageClock, h, reason string) {
	p := e.tab.Load().hosts[h].pool
	for _, b := range p.backends {
		p.record(b, false, reason, 1, clk.now(), time.Second, time.Second)
	}
}

func serve503(t *testing.T, e *Server, h string) {
	t.Helper()
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest("GET", "http://"+h+"/", nil))
	if rec.Code != 503 || rec.Header().Get("X-Berth-Error") != "DEPLOYMENT_NOT_READY" {
		t.Fatalf("%d %q, want the platform 503", rec.Code, rec.Header().Get("X-Berth-Error"))
	}
}

func TestBackendOutageLifecycle(t *testing.T) {
	_, url := newHealthApp(t)
	e, clk := outageEdge(t, outageHost(host, url, url+"/"))
	if got := e.BackendOutages(clk.now()); len(got) != 0 {
		t.Fatalf("healthy pool reports %v", got)
	}
	opened := clk.now()
	failCheck(e, clk, host, "connect")
	got := e.BackendOutages(clk.now())
	if len(got) != 1 {
		t.Fatalf("got %d outages, want 1", len(got))
	}
	o := got[0]
	if o.ServiceID != "svc1" || o.EnvironmentID != "env1" || o.Host != host || o.Backends != 2 || !o.Since.Equal(opened) || !o.Until.IsZero() || o.Reason != "connect" {
		t.Fatalf("outage = %+v", o)
	}
	// Requests during the outage get the 503 page and are counted.
	clk.add(5 * time.Second)
	for range 3 {
		serve503(t, e, host)
	}
	if n := e.BackendOutages(clk.now())[0].NoBackendResponses; n != 3 {
		t.Fatalf("counted %d responses, want 3", n)
	}
	// The passive hold expiring is no evidence: still ongoing.
	clk.add(time.Hour)
	if got := e.BackendOutages(clk.now()); len(got) != 1 || !got[0].Until.IsZero() {
		t.Fatalf("outage ended without evidence: %+v", got)
	}
	// A check that passes closes it.
	p := e.tab.Load().hosts[host].pool
	closed := clk.now()
	p.record(p.backends[0], true, "", 1, closed, time.Second, time.Second)
	got = e.BackendOutages(clk.now())
	if len(got) != 1 || !got[0].Until.Equal(closed) || got[0].NoBackendResponses != 3 {
		t.Fatalf("after recovery: %+v", got)
	}
}

func TestBackendOutageEndsOnProxiedRequest(t *testing.T) {
	_, url := newHealthApp(t)
	e, clk := outageEdge(t, outageHost(host, url))
	failCheck(e, clk, host, "status")
	serve503(t, e, host)
	if got := e.BackendOutages(clk.now()); len(got) != 1 || got[0].Reason != "status" || got[0].NoBackendResponses != 1 {
		t.Fatalf("outage = %+v", got)
	}
	// The backend comes back by itself (out of the pool state), and a request reaches it.
	p := e.tab.Load().hosts[host].pool
	p.setHealthy(p.backends[0], true)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest("GET", "http://"+host+"/", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	if got := e.BackendOutages(clk.now()); len(got) != 1 || got[0].Until.IsZero() {
		t.Fatalf("outage not closed by a reached backend: %+v", got)
	}
}

func TestBackendOutageOpensFromRequest(t *testing.T) {
	_, url := newHealthApp(t)
	e, clk := outageEdge(t, outageHost(host, url))
	p := e.tab.Load().hosts[host].pool
	p.markDown(p.backends[0], clk.now().Add(passiveDown)) // a dial failed
	serve503(t, e, host)
	got := e.BackendOutages(clk.now())
	if len(got) != 1 || got[0].Reason != "connect" || got[0].NoBackendResponses != 1 {
		t.Fatalf("outage = %+v", got)
	}
}

func TestBackendOutageNeverReported(t *testing.T) {
	_, url := newHealthApp(t)
	for _, tc := range []struct {
		name   string
		host   *agentpb.EdgeHost
		reason string
	}{
		{"fail-open timeouts", outageHost(host, url), "timeout"},
		{"zero backends", outageHost(host), "connect"},
		{"wake host", func() *agentpb.EdgeHost { h := outageHost(host, url); h.Wake = true; return h }(), "connect"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, clk := outageEdge(t, tc.host)
			failCheck(e, clk, host, tc.reason)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest("GET", "http://"+host+"/", nil))
			if got := e.BackendOutages(clk.now()); len(got) != 0 {
				t.Fatalf("reported %+v", got)
			}
		})
	}
}

func TestBackendOutageSurvivesReapplyAndEndsWithHost(t *testing.T) {
	_, url := newHealthApp(t)
	e, clk := outageEdge(t, outageHost(host, url))
	failCheck(e, clk, host, "connect")
	apply := func(hosts ...*agentpb.EdgeHost) {
		t.Helper()
		if err := e.Apply(&agentpb.ApplyEdge{Version: "2", Hosts: hosts}); err != nil {
			t.Fatal(err)
		}
	}
	// A deployment adds a backend: the pool is rebuilt, the outage stays open.
	clk.add(time.Second)
	apply(outageHost(host, url, url+"/"))
	got := e.BackendOutages(clk.now())
	if len(got) != 1 || !got[0].Until.IsZero() || got[0].Backends != 2 {
		t.Fatalf("after re-apply: %+v", got)
	}
	// A backend of the rebuilt pool proves itself and closes it.
	p := e.tab.Load().hosts[host].pool
	p.record(p.backends[1], true, "", 1, clk.now(), time.Second, time.Second)
	if got := e.BackendOutages(clk.now()); got[0].Until.IsZero() {
		t.Fatal("rebuilt pool could not close the outage")
	}
	// Lost again at once (the same outage, rejoined), then the host is removed: it closes at
	// the apply.
	failCheck(e, clk, host, "connect")
	serve503(t, e, host)
	clk.add(time.Second)
	gone := clk.now()
	apply()
	got = e.BackendOutages(clk.now())
	if len(got) != 1 || got[0].Until.IsZero() || !got[0].Until.Equal(gone) || got[0].NoBackendResponses != 1 {
		t.Fatalf("after removal: %+v", got)
	}
	// Losing every backend closes it too.
	apply(outageHost(host, url))
	failCheck(e, clk, host, "connect")
	apply(outageHost(host))
	if got := e.BackendOutages(clk.now()); got[0].Until.IsZero() {
		t.Fatalf("zero backends left it open: %+v", got)
	}
}

func TestBackendOutageForgottenAfterRetention(t *testing.T) {
	_, url := newHealthApp(t)
	e, clk := outageEdge(t, outageHost(host, url))
	failCheck(e, clk, host, "connect")
	p := e.tab.Load().hosts[host].pool
	p.record(p.backends[0], true, "", 1, clk.now(), time.Second, time.Second)
	clk.add(outageRetention)
	if got := e.BackendOutages(clk.now()); len(got) != 1 {
		t.Fatalf("forgotten at exactly the retention: %+v", got)
	}
	clk.add(time.Second)
	if got := e.BackendOutages(clk.now()); len(got) != 0 {
		t.Fatalf("still reported: %+v", got)
	}
}

func TestBackendOutageBoundedAndOrdered(t *testing.T) {
	tr := newOutageTracker()
	base := time.Unix(1_700_000_000, 0)
	p := newPool([]*backend{{addr: "a", unhealthy: true}}, "/ready")
	for i := range 300 {
		host := "h" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".example.com"
		ref := &outageRef{tr: tr, host: host}
		now := base.Add(time.Duration(i) * time.Second)
		ref.down(p, now, false)
		if i%2 == 0 {
			ref.up(now.Add(time.Millisecond))
		}
	}
	s := &Server{outages: tr}
	got := s.BackendOutages(base.Add(300 * time.Second))
	// Every ongoing one, and the newest ended ones.
	if len(got) != 150+maxEndedOutages {
		t.Fatalf("%d records, want %d", len(got), 150+maxEndedOutages)
	}
	seenEnded := false
	for i, o := range got {
		if !o.Until.IsZero() {
			seenEnded = true
		} else if seenEnded {
			t.Fatal("an ongoing outage after an ended one")
		}
		if (i < 150) != o.Until.IsZero() {
			t.Fatalf("record %d: until %v", i, o.Until)
		}
	}
}

// A link goes and every host behind it is out at once, more of them than ended outages are
// kept. None is dropped for another: each keeps the moment it began, however often its checks
// fail again, or none would ever have lasted an alert rule's window.
func TestBackendOutagesOfManyHostsKeepTheirStart(t *testing.T) {
	tr := newOutageTracker()
	base := time.Unix(1_700_000_000, 0)
	const hosts = 200
	pools := make([]*pool, hosts)
	refs := make([]*outageRef, hosts)
	for i := range hosts {
		pools[i] = newPool([]*backend{{addr: "a", unhealthy: true}}, "/ready")
		refs[i] = &outageRef{tr: tr, host: "h" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".example.com", service: "svc", env: "env"}
	}
	for round := range 6 { // a failed check every ten seconds for a minute
		now := base.Add(time.Duration(round) * 10 * time.Second)
		for i := range hosts {
			refs[i].down(pools[i], now, false)
		}
	}
	got := (&Server{outages: tr}).BackendOutages(base.Add(time.Minute))
	if len(got) != hosts {
		t.Fatalf("%d outages, want %d", len(got), hosts)
	}
	for _, o := range got {
		if !o.Since.Equal(base) || !o.Until.IsZero() {
			t.Fatalf("%s began %v, until %v", o.Host, o.Since.Sub(base), o.Until)
		}
	}
}

// A host without an active check has nothing to say the backend is back. Its outage ends when
// the backend may be tried again, and is the same outage if that try fails too.
func TestBackendOutageOfAPassivePoolSettles(t *testing.T) {
	_, url := newHealthApp(t)
	passive := outageHost(host, url)
	passive.HealthPath = ""
	e, clk := outageEdge(t, passive)
	p := e.tab.Load().hosts[host].pool
	opened := clk.now()
	p.markDown(p.backends[0], clk.now().Add(passiveDown)) // a dial failed
	serve503(t, e, host)
	if got := e.BackendOutages(clk.now()); len(got) != 1 || !got[0].Until.IsZero() {
		t.Fatalf("not open: %+v", got)
	}
	// No visitor comes back. Once the hold is over the outage is not ongoing any more.
	clk.add(passiveDown + time.Second)
	got := e.BackendOutages(clk.now())
	if len(got) != 1 || got[0].Until.IsZero() {
		t.Fatalf("still open with nothing to keep it so: %+v", got)
	}
	// The next request fails as well: the same outage, from when it first began.
	p.markDown(p.backends[0], clk.now().Add(passiveDown))
	serve503(t, e, host)
	got = e.BackendOutages(clk.now())
	if len(got) != 1 || !got[0].Since.Equal(opened) || !got[0].Until.IsZero() || got[0].NoBackendResponses != 2 {
		t.Fatalf("rejoined outage = %+v", got)
	}
}

// A lossy link lets a check through now and then. The pieces are one outage: reported apart,
// none of them would last an alert rule's window.
func TestBackendOutageRejoinsAfterAShortRecovery(t *testing.T) {
	_, url := newHealthApp(t)
	e, clk := outageEdge(t, outageHost(host, url))
	p := e.tab.Load().hosts[host].pool
	b := p.backends[0]
	opened := clk.now()
	failCheck(e, clk, host, "connect")
	serve503(t, e, host)
	clk.add(12 * time.Second)
	p.record(b, true, "", 1, clk.now(), time.Second, time.Second) // one check got through
	if got := e.BackendOutages(clk.now()); len(got) != 1 || got[0].Until.IsZero() {
		t.Fatalf("not closed: %+v", got)
	}
	clk.add(8 * time.Second)
	failCheck(e, clk, host, "connect")
	serve503(t, e, host)
	got := e.BackendOutages(clk.now())
	if len(got) != 1 || !got[0].Since.Equal(opened) || !got[0].Until.IsZero() || got[0].NoBackendResponses != 2 {
		t.Fatalf("rejoined outage = %+v", got)
	}
	// Healthy for longer than the rejoin window: the next loss is a new outage.
	p.record(b, true, "", 1, clk.now(), time.Second, time.Second)
	clk.add(outageRejoin + time.Second)
	failCheck(e, clk, host, "connect")
	if got = e.BackendOutages(clk.now()); len(got) != 2 || !got[0].Since.Equal(clk.now()) || got[1].Until.IsZero() {
		t.Fatalf("separate outage = %+v", got)
	}
}
