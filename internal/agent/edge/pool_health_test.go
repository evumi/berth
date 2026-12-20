package edge

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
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
	step := func(ok bool) (bool, bool, int) { return p.record(b, ok, "status", 3, now, 10*time.Second, time.Second) }
	for i := 1; i <= 2; i++ {
		if was, is, fails := step(false); !was || !is || fails != i {
			t.Fatalf("failure %d took the backend out: was=%v is=%v fails=%d", i, was, is, fails)
		}
		if want := now.Add(time.Second << (i - 1)); !b.nextCheck.Equal(want) {
			t.Fatalf("failure %d is retried at %v, want the backoff %v", i, b.nextCheck.Sub(now), want.Sub(now))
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
	for round := range 3 {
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
	e, logs := healthEdge(t, Config{HealthInterval: 400 * time.Millisecond, HealthRetry: 20 * time.Millisecond, HealthFailures: 3},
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
	waitFor(t, 4*time.Second, "more failed checks", func() bool { return a.checks.Load() >= seen+5 })
	if out := logs.String(); strings.Count(out, "out of the pool") != 1 || strings.Count(out, "edge: health check failed") != 2 {
		t.Fatalf("want two failures and one outage logged:\n%s", out)
	}
	a.status.Store(200)
	recovered := time.Now()
	waitFor(t, 2*time.Second, "the backend to return", func() bool { return unhealthyCount(p) == 0 })
	// An out backend is retried with a backoff capped at the interval (here 400 ms).
	if took := time.Since(recovered); took > 1500*time.Millisecond {
		t.Fatalf("recovery took %v: an out backend must be retried at least once an interval", took)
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
	for i := range 4 {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest("GET", "http://"+host+"/", nil))
		if rec.Code != 200 {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
}

func TestRetryBackoff(t *testing.T) {
	retry, interval := time.Second, 10*time.Second
	for streak, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 4: 8 * time.Second, 5: 10 * time.Second, 30: 10 * time.Second} {
		if got := retryBackoff(retry, interval, streak); got != want {
			t.Errorf("streak %d: %v, want %v", streak, got, want)
		}
	}
	if got := retryBackoff(time.Second, 500*time.Millisecond, 3); got != time.Second {
		t.Errorf("a retry longer than the interval is not shortened below itself: %v", got)
	}
}

// The edge's own checks decide only what they can see. A backend out because its checks timed
// out (a busy app) still takes requests when no other backend is left, since the app answering
// slowly beats the platform page; one that answered "not ready", or refuses connections, stays
// out, and a host the panel gave no backend answers DEPLOYMENT_NOT_READY.
func TestAllBackendsEjectedFailsOpenOnlyForTimeouts(t *testing.T) {
	_, url := newHealthApp(t)
	for _, tc := range []struct {
		name, reason string
		want         int
		wantErr      string
	}{
		{"timeout fails open", "timeout", 200, ""},
		{"not ready stays out", "status", 503, "DEPLOYMENT_NOT_READY"},
		{"refused stays out", "connect", 503, "DEPLOYMENT_NOT_READY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := New(Config{Log: slog.New(slog.NewTextHandler(&syncBuf{}, nil))})
			if err := e.Apply(&agentpb.ApplyEdge{Version: "1", Hosts: []*agentpb.EdgeHost{{Host: host,
				Backends: []*agentpb.EdgeBackend{{Url: url}}, HealthPath: "/ready"}}}); err != nil {
				t.Fatal(err)
			}
			p := e.tab.Load().hosts[host].pool
			p.record(p.backends[0], false, tc.reason, 1, time.Now(), time.Second, time.Second)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest("GET", "http://"+host+"/", nil))
			if rec.Code != tc.want || rec.Header().Get("X-Berth-Error") != tc.wantErr {
				t.Fatalf("%d %q, want %d %q", rec.Code, rec.Header().Get("X-Berth-Error"), tc.want, tc.wantErr)
			}
		})
	}
	// Nothing routable from the panel: the page, as before.
	e := New(Config{Log: slog.New(slog.NewTextHandler(&syncBuf{}, nil))})
	if err := e.Apply(&agentpb.ApplyEdge{Version: "1", Hosts: []*agentpb.EdgeHost{{Host: host, HealthPath: "/ready"}}}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest("GET", "http://"+host+"/", nil))
	if rec.Code != 503 || rec.Header().Get("X-Berth-Error") != "DEPLOYMENT_NOT_READY" {
		t.Fatalf("no backend: %d %q", rec.Code, rec.Header().Get("X-Berth-Error"))
	}
}

// A backend the panel has just declared healthy serves at once, also when the pool it joins
// has every other backend ejected: it starts in the pool and is checked first.
func TestNewBackendStartsHealthy(t *testing.T) {
	_, url := newHealthApp(t)
	e := New(Config{Log: slog.New(slog.NewTextHandler(&syncBuf{}, nil))})
	apply := func(v string, urls ...string) *pool {
		t.Helper()
		var bs []*agentpb.EdgeBackend
		for _, u := range urls {
			bs = append(bs, &agentpb.EdgeBackend{Url: u})
		}
		if err := e.Apply(&agentpb.ApplyEdge{Version: v, Hosts: []*agentpb.EdgeHost{{Host: host, Backends: bs, HealthPath: "/ready"}}}); err != nil {
			t.Fatal(err)
		}
		return e.tab.Load().hosts[host].pool
	}
	old := apply("1", "http://10.255.255.1:80")
	old.record(old.backends[0], false, "status", 1, time.Now(), time.Second, time.Second)
	p := apply("2", "http://10.255.255.1:80", url)
	if p == old {
		t.Fatal("a new backend kept the old pool")
	}
	if b := p.pick(time.Now(), nil); b == nil || b.addr == "10.255.255.1:80" {
		t.Fatalf("picked %+v: the new backend must serve, the ejected one must stay out", b)
	}
}

func TestCheckSendsTheProbeUserAgent(t *testing.T) {
	var ua atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { ua.Store(r.UserAgent()) }))
	defer srv.Close()
	res := check(context.Background(), http.DefaultClient, strings.TrimPrefix(srv.URL, "http://"), "/ready", time.Second)
	if !res.ok || ua.Load() != core.HealthUserAgent || core.HealthUserAgent != "berth-health/1" {
		t.Fatalf("ok=%v user agent %v", res.ok, ua.Load())
	}
}

// The reason a backend left the pool is what decides fail-open, not the last check: a streak
// that included a "not ready" answer stays out even when a later check only times out.
func TestFailOpenDecidedByWholeStreak(t *testing.T) {
	_, url := newHealthApp(t)
	for _, tc := range []struct {
		name    string
		reasons []string
		want    int
	}{
		{"status then timeout stays out", []string{"status", "status", "status", "timeout"}, 503},
		{"status status timeout stays out", []string{"status", "status", "timeout"}, 503},
		{"timeouts only fail open", []string{"timeout", "timeout", "timeout", "timeout"}, 200},
		{"timeouts then status stays out", []string{"timeout", "timeout", "timeout", "status"}, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := New(Config{Log: slog.New(slog.NewTextHandler(&syncBuf{}, nil))})
			if err := e.Apply(&agentpb.ApplyEdge{Version: "1", Hosts: []*agentpb.EdgeHost{{Host: host,
				Backends: []*agentpb.EdgeBackend{{Url: url}}, HealthPath: "/ready"}}}); err != nil {
				t.Fatal(err)
			}
			p := e.tab.Load().hosts[host].pool
			b := p.backends[0]
			now := time.Now()
			for _, r := range tc.reasons {
				p.record(b, false, r, 3, now, time.Second, time.Second)
			}
			if !b.unhealthy {
				t.Fatal("backend still in the pool")
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest("GET", "http://"+host+"/", nil))
			if rec.Code != tc.want {
				t.Fatalf("%d, want %d", rec.Code, tc.want)
			}
		})
	}
}

// A connect that never completes (node down, mesh unreachable) is "connect", not "timeout".
func TestCheckDialTimeoutIsConnect(t *testing.T) {
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, a string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: n, Err: os.ErrDeadlineExceeded}
	}}}
	res := check(context.Background(), c, "10.255.255.1:80", "/ready", 50*time.Millisecond)
	if res.ok || res.reason != "connect" {
		t.Fatalf("%+v", res)
	}
}

// The same when the check's own deadline ends the connect, which is what happens on a node:
// the health timeout (2 s) is shorter than the dialer's (5 s), so the error is the context's and
// names no dial. Read as "timeout" it made an unreachable backend look like a slow app, and the
// pool kept sending visitors to it (fail open) while nothing reported the host as cut off.
func TestCheckDeadlineDuringConnectIsConnect(t *testing.T) {
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, n, a string) (net.Conn, error) {
		<-ctx.Done() // a SYN nobody answers
		return nil, ctx.Err()
	}}}
	res := check(context.Background(), c, "10.255.255.1:80", "/ready", 50*time.Millisecond)
	if res.ok || res.reason != "connect" {
		t.Fatalf("%+v", res)
	}
	// The check's deadline while a connected app is still thinking stays "timeout".
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer srv.Close()
	res = check(context.Background(), srv.Client(), strings.TrimPrefix(srv.URL, "http://"), "/ready", 50*time.Millisecond)
	if res.ok || res.reason != "timeout" {
		t.Fatalf("slow app: %+v", res)
	}
}

// The check sends the service's public hostname as Host; an app that answers it with an error
// is asked again with the backend address, like the agent's probe.
func TestCheckHostHeader(t *testing.T) {
	var hosts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosts = append(hosts, r.Host)
		if r.Header.Get("User-Agent") != core.HealthUserAgent {
			t.Errorf("user agent %q", r.Header.Get("User-Agent"))
		}
		if r.Host != "app.example.org" && r.URL.Query().Get("strict") == "1" {
			w.WriteHeader(400)
		}
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	c := &http.Client{}
	if res := checkHost(context.Background(), c, addr, "/ready?strict=1", "app.example.org", time.Second); !res.ok || len(hosts) != 1 || hosts[0] != "app.example.org" {
		t.Fatalf("host-validating app: %+v hosts %v", res, hosts)
	}
	hosts = nil
	if res := checkHost(context.Background(), c, addr, "/ready", "", time.Second); !res.ok || hosts[0] != addr {
		t.Fatalf("no hostname keeps the backend address: %+v %v", res, hosts)
	}
	// An app that rejects the public name with 400/404/421 but serves the backend address stays healthy.
	for _, code := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusMisdirectedRequest} {
		rej := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host == "app.example.org" {
				w.WriteHeader(code)
			}
		}))
		res := checkHost(context.Background(), c, strings.TrimPrefix(rej.URL, "http://"), "/ready", "app.example.org", time.Second)
		rej.Close()
		if !res.ok {
			t.Fatalf("status %d fallback to backend address failed: %+v", code, res)
		}
	}

	// A 503 on the virtual host must NEVER fall back to the backend IP (even if the IP answers 200).
	var calls atomic.Int32
	unhealthyVhost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Host == "app.example.org" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer unhealthyVhost.Close()
	if res := checkHost(context.Background(), c, strings.TrimPrefix(unhealthyVhost.URL, "http://"), "/ready", "app.example.org", time.Second); res.ok || res.reason != "status" || res.status != 503 {
		t.Fatalf("503 fell back or masked status: %+v", res)
	}
	if calls.Load() != 1 {
		t.Fatalf("503 made %d requests, want 1 (no fallback)", calls.Load())
	}

	// If a 400 triggers fallback and the fallback times out, preserve the original status failure
	// so fail-open never mistakes a status failure for a slow backend.
	slowFallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "app.example.org" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	defer slowFallback.Close()
	if res := checkHost(context.Background(), c, strings.TrimPrefix(slowFallback.URL, "http://"), "/ready", "app.example.org", 80*time.Millisecond); res.ok || res.reason != "status" || res.status != 400 {
		t.Fatalf("fallback timeout overwrote first status result: %+v", res)
	}
}

func TestPickGeoPreservesAffinityInFailOpen(t *testing.T) {
	far := &backend{addr: "10.0.0.1:80", node: "n-far", region: "eu", weight: 1}
	near := &backend{addr: "10.0.0.2:80", node: "n-near", region: "us", weight: 1}
	p := newPool([]*backend{far, near}, "/ready")
	now := time.Now()
	p.record(far, false, "timeout", 1, now, time.Second, time.Second)
	p.record(near, false, "timeout", 1, now, time.Second, time.Second)
	geo := &geoChoice{regions: []string{"us"}, localNode: "n-near"}
	for range 5 {
		if got := p.pickGeo(now, nil, geo); got != near {
			t.Fatalf("fail-open pickGeo = %+v, want near backend %+v", got, near)
		}
	}
}

func TestApplyResetsHealthOnHostChangeAndValidatesHealthHost(t *testing.T) {
	logs := &syncBuf{}
	e := New(Config{Log: slog.New(slog.NewTextHandler(logs, nil))})
	apply := func(v, healthHost string) *pool {
		t.Helper()
		if err := e.Apply(&agentpb.ApplyEdge{Version: v, Hosts: []*agentpb.EdgeHost{{
			Host: host, Backends: []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:80"}},
			HealthPath: "/ready", HealthHost: healthHost,
		}}}); err != nil {
			t.Fatal(err)
		}
		return e.tab.Load().hosts[host].pool
	}
	p1 := apply("1", "old.example.org")
	p1.record(p1.backends[0], false, "status", 1, time.Now(), time.Second, time.Second)
	if unhealthyCount(p1) != 1 {
		t.Fatal("expected backend unhealthy")
	}
	p2 := apply("2", "new.example.org")
	if unhealthyCount(p2) != 0 || p2.host != "new.example.org" {
		t.Fatalf("changing HealthHost kept stale state or wrong host: unhealthy=%d host=%q", unhealthyCount(p2), p2.host)
	}
	p3 := apply("3", "bad host\r\nX-Injected: 1")
	if p3.host != "" {
		t.Fatalf("invalid health host accepted: %q", p3.host)
	}
	if !strings.Contains(logs.String(), "invalid health host skipped") {
		t.Fatalf("expected warning for invalid health host, got %q", logs.String())
	}
}
