package edge

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// syncBuf is a log sink the health loop's goroutines and the test may use together.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// healthApp answers /ready with whatever status the test set last, counting the checks.
type healthApp struct {
	status atomic.Int32
	delay  atomic.Int64 // nanoseconds before answering /ready
	checks atomic.Int32
}

func (a *healthApp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/ready" {
		w.WriteHeader(200)
		return
	}
	a.checks.Add(1)
	if d := time.Duration(a.delay.Load()); d > 0 {
		select {
		case <-time.After(d):
		case <-r.Context().Done():
			return
		}
	}
	w.WriteHeader(int(a.status.Load()))
}

func newHealthApp(t *testing.T) (*healthApp, string) {
	t.Helper()
	a := &healthApp{}
	a.status.Store(200)
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)
	return a, srv.URL
}

func healthEdge(t *testing.T, cfg Config, hosts ...*agentpb.EdgeHost) (*Server, *syncBuf) {
	t.Helper()
	logs := &syncBuf{}
	cfg.Log = slog.New(slog.NewTextHandler(logs, nil))
	e := New(cfg)
	if err := e.Apply(&agentpb.ApplyEdge{Version: "1", Hosts: hosts}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go e.healthLoop(ctx)
	return e, logs
}

func unhealthyCount(p *pool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, b := range p.backends {
		if b.unhealthy {
			n++
		}
	}
	return n
}

func waitFor(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestRecordThresholds(t *testing.T) {
	b := &backend{addr: "a"}
	p := newPool([]*backend{b}, "/ready")
	now := time.Unix(100, 0)
	step := func(ok bool) (bool, bool, int) { return p.record(b, ok, 3, now, 10*time.Second, time.Second) }
	for i := 1; i <= 2; i++ {
		if was, is, fails := step(false); !was || !is || fails != i {
			t.Fatalf("failure %d took the backend out: was=%v is=%v fails=%d", i, was, is, fails)
		}
		if !b.nextCheck.Equal(now.Add(time.Second)) {
			t.Fatal("a failed check is not retried after HealthRetry")
		}
	}
	// One success in between starts the count again: only consecutive failures count.
	if _, is, fails := step(true); !is || fails != 0 || !b.nextCheck.Equal(now.Add(10*time.Second)) {
		t.Fatalf("success did not reset: is=%v fails=%d", is, fails)
	}
	step(false)
	step(false)
	if was, is, fails := step(false); !was || is || fails != 3 {
		t.Fatalf("third consecutive failure kept the backend in: was=%v is=%v fails=%d", was, is, fails)
	}
	if p.pick(now, nil) != nil {
		t.Fatal("an unhealthy backend was picked")
	}
	if was, is, fails := step(false); was || is || fails != 3 {
		t.Fatalf("staying out: was=%v is=%v fails=%d", was, is, fails)
	}
	if was, is, _ := step(true); was || !is || p.pick(now, nil) != b {
		t.Fatal("one success did not put the backend back")
	}
}

func TestHealthTimeoutFromService(t *testing.T) {
	for in, want := range map[int32]time.Duration{0: 2 * time.Second, -1: 2 * time.Second, 1: time.Second, 10: 10 * time.Second, 3600: 60 * time.Second} {
		if got := healthTimeout(in); got != want {
			t.Errorf("healthTimeout(%d) = %v, want %v", in, got, want)
		}
	}
	e := New(Config{Log: slog.New(slog.NewTextHandler(&syncBuf{}, nil))})
	apply := func(v string, secs int32) *pool {
		t.Helper()
		if err := e.Apply(&agentpb.ApplyEdge{Version: v, Hosts: []*agentpb.EdgeHost{{Host: host,
			Backends: []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:80"}}, HealthPath: "/ready", HealthTimeoutSeconds: secs}}}); err != nil {
			t.Fatal(err)
		}
		return e.tab.Load().hosts[host].pool
	}
	p1 := apply("1", 10)
	if d, _ := p1.claim(p1.backends[0], time.Now()); d != 10*time.Second {
		t.Fatalf("timeout %v, want the service's 10s", d)
	}
	p1.release(p1.backends[0])
	p1.setHealthy(p1.backends[0], false)
	// A new timeout alone keeps the pool and what it knows about its backends.
	p2 := apply("2", 0)
	if p2 != p1 || unhealthyCount(p2) != 1 {
		t.Fatal("a timeout change replaced the pool or forgot its health state")
	}
	if d, _ := p2.claim(p2.backends[0], time.Now()); d != 2*time.Second {
		t.Fatalf("an older panel's table (no timeout) got %v, want 2s", d)
	}
}

func TestCheckReasons(t *testing.T) {
	a, url := newHealthApp(t)
	addr := strings.TrimPrefix(url, "http://")
	c := &http.Client{}
	if res := check(context.Background(), c, addr, "/ready", time.Second); !res.ok || res.status != 200 {
		t.Fatalf("healthy: %+v", res)
	}
	a.status.Store(302)
	if res := check(context.Background(), c, addr, "ready", time.Second); !res.ok {
		t.Fatalf("3xx is healthy, and the path gets its slash: %+v", res)
	}
	a.status.Store(503)
	if res := check(context.Background(), c, addr, "/ready", time.Second); res.ok || res.reason != "status" || res.status != 503 {
		t.Fatalf("not ready: %+v", res)
	}
	a.status.Store(200)
	a.delay.Store(int64(300 * time.Millisecond))
	if res := check(context.Background(), c, addr, "/ready", 50*time.Millisecond); res.ok || res.reason != "timeout" {
		t.Fatalf("slow answer with a short timeout: %+v", res)
	}
	// The same answer within the service's own, longer timeout is healthy.
	if res := check(context.Background(), c, addr, "/ready", 2*time.Second); !res.ok {
		t.Fatalf("slow answer within the timeout: %+v", res)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().String()
	ln.Close()
	if res := check(context.Background(), c, closed, "/ready", time.Second); res.ok || res.reason != "connect" {
		t.Fatalf("refused connection: %+v", res)
	}
}

// A single failed check (one slow answer, a restart, a planned writer handoff) keeps the
// backend in the pool; it is checked again after HealthRetry, not a whole interval later.
func TestHealthJitterKeepsBackend(t *testing.T) {
	a, url := newHealthApp(t)
	e, logs := healthEdge(t, Config{HealthInterval: 150 * time.Millisecond, HealthRetry: 20 * time.Millisecond, HealthFailures: 3},
		&agentpb.EdgeHost{Host: host, Backends: []*agentpb.EdgeBackend{{Url: url}}, HealthPath: "/ready"})
	p := e.tab.Load().hosts[host].pool
	waitFor(t, 2*time.Second, "the first check", func() bool { return a.checks.Load() >= 1 })
	for round := 0; round < 3; round++ {
		before := a.checks.Load()
		a.status.Store(503)
		waitFor(t, 2*time.Second, "a failed check", func() bool { return a.checks.Load() > before })
		a.status.Store(200)
		failedAt := time.Now()
		seen := a.checks.Load()
		waitFor(t, 2*time.Second, "the retry", func() bool { return a.checks.Load() > seen })
		if took := time.Since(failedAt); took > 120*time.Millisecond {
			t.Fatalf("the retry after a failure took %v, a whole interval", took)
		}
		if unhealthyCount(p) != 0 || p.pick(time.Now(), nil) == nil {
			t.Fatalf("round %d: one failed check took the backend out", round)
		}
	}
	out := logs.String()
	if !strings.Contains(out, "edge: health check failed") || !strings.Contains(out, "reason=status") || !strings.Contains(out, "status=503") {
		t.Fatalf("the failed check and its reason are not logged:\n%s", out)
	}
	if strings.Contains(out, "out of the pool") {
		t.Fatalf("jitter was reported as an outage:\n%s", out)
	}
}

// A backend that keeps failing leaves after HealthFailures checks; with every backend out
// the edge answers the platform 503 and never sends traffic to a not-ready instance. It is
// back on the first good check, found by the fast retry.
func TestHealthSustainedFailureAndRecovery(t *testing.T) {
	a, url := newHealthApp(t)
	e, logs := healthEdge(t, Config{HealthInterval: 10 * time.Second, HealthRetry: 20 * time.Millisecond, HealthFailures: 3},
		&agentpb.EdgeHost{Host: host, Backends: []*agentpb.EdgeBackend{{Url: url}}, HealthPath: "/ready"})
	p := e.tab.Load().hosts[host].pool
	// Wait for the first check's result to be recorded, not just for the request: resetting
	// nextCheck before record() runs would be overwritten with now+interval.
	waitFor(t, 2*time.Second, "the first check", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return a.checks.Load() >= 1 && !p.backends[0].nextCheck.IsZero()
	})
	// Healthy backends are checked once an interval: make this one due again.
	p.mu.Lock()
	p.backends[0].nextCheck = time.Time{}
	p.mu.Unlock()
	a.status.Store(503)
	waitFor(t, 2*time.Second, "the backend to leave", func() bool { return unhealthyCount(p) == 1 })
	if n := a.checks.Load(); n < 4 {
		t.Fatalf("left the pool after %d checks, before 3 consecutive failures", n-1)
	}
	req := httptest.NewRequest("GET", "http://"+host+"/", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != 503 || rec.Header().Get("X-Berth-Error") != "DEPLOYMENT_NOT_READY" {
		t.Fatalf("every backend out: %d %q, want the platform 503", rec.Code, rec.Header().Get("X-Berth-Error"))
	}
	// Staying out is quiet: the outage is logged once, however long it lasts.
	seen := a.checks.Load()
	waitFor(t, 2*time.Second, "more failed checks", func() bool { return a.checks.Load() >= seen+5 })
	if out := logs.String(); strings.Count(out, "out of the pool") != 1 || strings.Count(out, "edge: health check failed") != 2 {
		t.Fatalf("want two failures and one outage logged:\n%s", out)
	}
	a.status.Store(200)
	recovered := time.Now()
	waitFor(t, 2*time.Second, "the backend to return", func() bool { return unhealthyCount(p) == 0 })
	if took := time.Since(recovered); took > 500*time.Millisecond {
		t.Fatalf("recovery took %v: an out backend must be retried fast, not once an interval", took)
	}
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest("GET", "http://"+host+"/", nil))
	if rec.Code != 200 {
		t.Fatalf("after recovery: %d", rec.Code)
	}
	if !strings.Contains(logs.String(), "edge: backend healthy again") {
		t.Fatal("recovery is not logged")
	}
}

// The check uses the service's timeout: an answer slower than 2 s but within the service's
// configured timeout keeps the backend, where the fixed 2 s used to take it out.
func TestHealthHonoursServiceTimeout(t *testing.T) {
	a, url := newHealthApp(t)
	a.delay.Store(int64(2300 * time.Millisecond))
	e, _ := healthEdge(t, Config{HealthInterval: 100 * time.Millisecond, HealthRetry: 20 * time.Millisecond, HealthFailures: 1},
		&agentpb.EdgeHost{Host: host, Backends: []*agentpb.EdgeBackend{{Url: url}}, HealthPath: "/ready", HealthTimeoutSeconds: 10})
	p := e.tab.Load().hosts[host].pool
	waitFor(t, 5*time.Second, "the slow check to finish", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return !p.backends[0].nextCheck.IsZero()
	})
	if unhealthyCount(p) != 0 {
		t.Fatal("a 2.3 s answer failed a check whose service timeout is 10 s")
	}
	if n := a.checks.Load(); n != 1 {
		t.Fatalf("%d checks overlapped on one backend", n)
	}
}

// A backend that uses its whole (long) timeout delays no other host's checks.
func TestHealthSlowCheckDoesNotBlockOthers(t *testing.T) {
	slow, slowURL := newHealthApp(t)
	slow.delay.Store(int64(30 * time.Second))
	bad, badURL := newHealthApp(t)
	bad.status.Store(500)
	e, _ := healthEdge(t, Config{HealthInterval: 100 * time.Millisecond, HealthRetry: 20 * time.Millisecond, HealthFailures: 3},
		&agentpb.EdgeHost{Host: "slow.example.test", Backends: []*agentpb.EdgeBackend{{Url: slowURL}}, HealthPath: "/ready", HealthTimeoutSeconds: 30},
		&agentpb.EdgeHost{Host: host, Backends: []*agentpb.EdgeBackend{{Url: badURL}}, HealthPath: "/ready"})
	p := e.tab.Load().hosts[host].pool
	waitFor(t, 2*time.Second, "the failing host to leave while another check hangs", func() bool { return unhealthyCount(p) == 1 })
	if unhealthyCount(e.tab.Load().hosts["slow.example.test"].pool) != 0 {
		t.Fatal("a check still in flight was counted as failed")
	}
}

// A deployment replaces the pool. What is known about backends that stay must survive, or a
// failing instance takes traffic again whenever another one joins or leaves.
func TestApplyKeepsHealthAcrossDeployments(t *testing.T) {
	e := New(Config{Log: slog.New(slog.NewTextHandler(&syncBuf{}, nil))})
	apply := func(v, path string, urls ...string) *pool {
		t.Helper()
		var bs []*agentpb.EdgeBackend
		for _, u := range urls {
			bs = append(bs, &agentpb.EdgeBackend{Url: u})
		}
		if err := e.Apply(&agentpb.ApplyEdge{Version: v, Hosts: []*agentpb.EdgeHost{{Host: host, Backends: bs, HealthPath: path}}}); err != nil {
			t.Fatal(err)
		}
		return e.tab.Load().hosts[host].pool
	}
	p := apply("1", "/ready", "http://10.0.0.1:80")
	down := time.Now().Add(time.Minute)
	p.mu.Lock()
	p.backends[0].unhealthy, p.backends[0].fails, p.backends[0].downUntil = true, 3, down
	p.backends[0].nextCheck = time.Now().Add(time.Hour)
	p.mu.Unlock()

	// Blue-green: the new instance joins next to the old one.
	p = apply("2", "/ready", "http://10.0.0.1:80", "http://10.0.0.2:80")
	old, fresh := p.backends[0], p.backends[1]
	if !old.unhealthy || old.fails != 3 || !old.downUntil.Equal(down) {
		t.Fatalf("the old backend's state was lost: %+v", old)
	}
	if fresh.unhealthy || fresh.fails != 0 {
		t.Fatal("a backend the deployment just checked must start in the pool")
	}
	if !old.nextCheck.IsZero() || !fresh.nextCheck.IsZero() {
		t.Fatal("a new pool's backends must be checked on the next tick")
	}
	if got := p.pick(time.Now(), nil); got != fresh {
		t.Fatal("traffic did not go to the new instance only")
	}
	// The old instance is drained: only the new one remains, still in the pool.
	p = apply("3", "/ready", "http://10.0.0.2:80")
	if unhealthyCount(p) != 0 || p.pick(time.Now(), nil) == nil {
		t.Fatal("the handover left no backend")
	}
	// Another health path is another check: nothing known applies to it.
	p.setHealthy(p.backends[0], false)
	if p = apply("4", "/other", "http://10.0.0.2:80"); unhealthyCount(p) != 0 {
		t.Fatal("state from another health path was kept")
	}
}

// Passive checks are unchanged: a refused connection moves on to the next backend at once.
func TestRefusedConnectionStillFailsOver(t *testing.T) {
	a, url := newHealthApp(t)
	_ = a
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + ln.Addr().String()
	ln.Close()
	e := New(Config{Log: slog.New(slog.NewTextHandler(&syncBuf{}, nil))})
	if err := e.Apply(&agentpb.ApplyEdge{Version: "1", Hosts: []*agentpb.EdgeHost{{Host: host,
		Backends: []*agentpb.EdgeBackend{{Url: dead}, {Url: url}}, HealthPath: "/ready"}}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest("GET", "http://"+host+"/", nil))
		if rec.Code != 200 {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
}
