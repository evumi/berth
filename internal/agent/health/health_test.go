package health

import (
	"context"
	"errors"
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

type fakeState struct {
	running atomic.Bool
	calls   atomic.Int32
	env     map[string]string
}

func (f *fakeState) ContainerRunning(context.Context, string) (bool, string, error) {
	f.calls.Add(1)
	return f.running.Load(), "exited with code 1", nil
}

func (f *fakeState) ContainerEnv(_ context.Context, _, key string) (string, bool, error) {
	v, ok := f.env[key]
	return v, ok, nil
}

func running() *fakeState {
	f := &fakeState{}
	f.running.Store(true)
	return f
}

func addrOf(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }

func TestHTTP(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(204)
		case "/redirect":
			http.Redirect(w, r, "http://203.0.113.1/", http.StatusFound)
		case "/flaky":
			// fails the first two probes, then succeeds
			if calls.Add(1) <= 2 {
				w.WriteHeader(503)
				return
			}
			w.WriteHeader(200)
		default:
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()

	c := &Checker{Unit: 10 * time.Millisecond}
	tests := []struct {
		path    string
		healthy bool
		detail  string
	}{
		{"/ok", true, "healthy"},
		{"redirect", true, "healthy"},
		{"/flaky", true, "healthy"},
		{"/bad", false, "http status 500"},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			res := c.Check(context.Background(), &agentpb.CheckHealth{
				BackendAddr: addrOf(srv), Path: tt.path,
				IntervalSeconds: 1, TimeoutSeconds: 50, HealthyThreshold: 3, StartTimeoutSeconds: 30,
			})
			if res.Healthy != tt.healthy || !strings.Contains(res.Detail, tt.detail) {
				t.Fatalf("got %+v", res)
			}
		})
	}
}

// serve accepts on a loopback port and hands each connection (numbered from 0) to handle,
// which owns it.
func serve(t *testing.T, handle func(n int, c net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for n := 0; ; n++ {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handle(n, c)
		}
	}()
	return ln.Addr().String()
}

// hold keeps a connection open until the client hangs up, like a server waiting for a request.
func hold(c net.Conn) {
	defer c.Close()
	var b [256]byte
	for {
		if _, err := c.Read(b[:]); err != nil {
			return
		}
	}
}

func TestTCP(t *testing.T) {
	c := &Checker{Unit: 10 * time.Millisecond}
	tests := []struct {
		name    string
		handle  func(int, net.Conn)
		healthy bool
		detail  string
	}{
		{"listening", func(_ int, c net.Conn) { hold(c) }, true, "healthy"},
		{"speaks first", func(_ int, c net.Conn) { c.Write([]byte("220 hello\r\n")); c.Close() }, true, "healthy"},
		// Docker's port proxy: accept, then hang up because nothing listens in the container
		{"proxy without backend", func(_ int, c net.Conn) { c.Close() }, false, "closed by the backend"},
		{"backend comes up", func(n int, c net.Conn) {
			if n < 3 {
				c.Close()
				return
			}
			hold(c)
		}, true, "healthy after 5 probes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr := serve(t, tt.handle)
			res := c.Check(context.Background(), &agentpb.CheckHealth{BackendAddr: addr, IntervalSeconds: 1, TimeoutSeconds: 100, StartTimeoutSeconds: 100})
			if res.Healthy != tt.healthy || !strings.Contains(res.Detail, tt.detail) {
				t.Fatalf("got %+v", res)
			}
		})
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	res := c.Check(context.Background(), &agentpb.CheckHealth{BackendAddr: addr, IntervalSeconds: 1, StartTimeoutSeconds: 20})
	// A closed port is refused, or times out on a loaded machine; either way it is unhealthy.
	if res.Healthy || !(strings.Contains(res.Detail, "refused") || strings.Contains(res.Detail, "timeout")) {
		t.Fatalf("got %+v", res)
	}
}

func TestNextGap(t *testing.T) {
	const retry, confirm, interval = 100 * time.Millisecond, 200 * time.Millisecond, 2 * time.Second
	ms := func(v float64) time.Duration { return time.Duration(v * float64(time.Millisecond)) }
	fails := func(n int) []bool { return make([]bool, n) }
	tests := []struct {
		name   string
		passes []bool
		gaps   []time.Duration
	}{
		{"failures back off to the interval", fails(16), []time.Duration{
			ms(100), ms(125), ms(156.25), ms(195.3125), ms(244.140625), ms(305.175781), ms(381.469727), ms(476.837158),
			ms(596.046448), ms(745.058060), ms(931.322575), ms(1164.153218), ms(1455.191523), ms(1818.989404), interval, interval}},
		{"a pass is confirmed after the confirm gap", []bool{true, true}, []time.Duration{confirm, confirm}},
		{"a pass keeps the backoff for the next failure", []bool{false, false, true, false}, []time.Duration{ms(100), ms(125), confirm, ms(156.25)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fail time.Duration
			for i, p := range tt.passes {
				var gap time.Duration
				gap, fail = nextGap(p, fail, retry, confirm, interval)
				if d := gap - tt.gaps[i]; d < -time.Millisecond || d > time.Millisecond {
					t.Fatalf("probe %d: gap %s, want %s", i, gap, tt.gaps[i])
				}
			}
		})
	}
	// an interval shorter than the start-up gaps caps them
	if g, _ := nextGap(true, 0, retry, confirm, 50*time.Millisecond); g != 50*time.Millisecond {
		t.Fatalf("pass gap %s", g)
	}
	if g, _ := nextGap(false, 0, retry, confirm, 50*time.Millisecond); g != 50*time.Millisecond {
		t.Fatalf("fail gap %s", g)
	}
}

// TestStartupCadence runs at real speed: an app that is ready 300 ms after its container
// started passes the default check (interval 2 s, threshold 2) in well under a second, where
// probing at the interval took four seconds.
func TestStartupCadence(t *testing.T) {
	ready := time.Now().Add(300 * time.Millisecond)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if time.Now().Before(ready) {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()
	st := running()
	start := time.Now()
	res := (&Checker{State: st}).Check(context.Background(), &agentpb.CheckHealth{
		BackendAddr: addrOf(srv), Path: "/", IntervalSeconds: 2, TimeoutSeconds: 2, HealthyThreshold: 2,
		StartTimeoutSeconds: 30, ContainerId: "c1",
	})
	took := time.Since(start)
	if !res.Healthy || took < 300*time.Millisecond || took > 1200*time.Millisecond {
		t.Fatalf("got %+v after %s", res, took)
	}
	if n := st.calls.Load(); n > 7 {
		t.Fatalf("%d probes", n)
	}
}

// TestSlowStartProbeCount: a backend that never comes up is probed no more often than once per
// interval once the backoff has caught up (a handful of extra probes in the first seconds).
func TestSlowStartProbeCount(t *testing.T) {
	st := running()
	addr := serve(t, func(_ int, c net.Conn) { c.Close() })
	// unit 10 ms: interval 20 ms, start timeout 1 s: 50 probes at the interval, plus the ramp
	res := (&Checker{State: st, Unit: 10 * time.Millisecond}).Check(context.Background(), &agentpb.CheckHealth{
		BackendAddr: addr, IntervalSeconds: 2, TimeoutSeconds: 100, StartTimeoutSeconds: 100, ContainerId: "c1",
	})
	if res.Healthy {
		t.Fatalf("got %+v", res)
	}
	if n := st.calls.Load(); n > 70 {
		t.Fatalf("%d probes in one second at a 20 ms interval", n)
	}
}

func TestFailFastWhenContainerExits(t *testing.T) {
	st := &fakeState{}
	c := &Checker{State: st, Unit: 10 * time.Millisecond}
	start := time.Now()
	res := c.Check(context.Background(), &agentpb.CheckHealth{
		BackendAddr: "127.0.0.1:1", ContainerId: "abc", StartTimeoutSeconds: 1000,
	})
	if res.Healthy || !strings.Contains(res.Detail, "not running") || time.Since(start) > 2*time.Second {
		t.Fatalf("got %+v after %s", res, time.Since(start))
	}
}

func TestInvalidAddr(t *testing.T) {
	res := (&Checker{}).Check(context.Background(), &agentpb.CheckHealth{BackendAddr: "nope"})
	if res.Healthy {
		t.Fatal("expected unhealthy")
	}
}

// TestUnknownProbe: an engine this agent does not know falls back to the HTTP path or TCP.
func TestUnknownProbe(t *testing.T) {
	addr := serve(t, func(_ int, c net.Conn) { hold(c) })
	res := (&Checker{Unit: 10 * time.Millisecond}).Check(context.Background(), &agentpb.CheckHealth{
		BackendAddr: addr, Probe: "libsql", IntervalSeconds: 1, TimeoutSeconds: 100, StartTimeoutSeconds: 100,
	})
	if !res.Healthy {
		t.Fatalf("got %+v", res)
	}
}

// Zero fields fall back to the defaults without overflowing (60s * 1s in ns exceeds int64).
func TestZeroFieldsUseDefaultsWithoutOverflow(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close() // nothing listens: the check must wait for the start timeout, not fail at once
	c := &Checker{}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	begin := time.Now()
	c.check(ctx, &agentpb.CheckHealth{BackendAddr: ln.Addr().String()}, nil)
	if el := time.Since(begin); el < time.Second {
		t.Fatalf("returned after %v: a zero start timeout overflowed to a negative duration", el)
	}
}

// A request's host becomes the HTTP probe's Host header; the connection still goes to the backend
// address. An empty host keeps the backend address, and TCP probes ignore it.
func TestHTTPHostHeader(t *testing.T) {
	var seen atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Host)
		if r.Host != "app.example.com" {
			http.Error(w, "bad host", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	c := &Checker{State: running(), Unit: 10 * time.Millisecond}
	req := func(host string) *agentpb.CheckHealth {
		return &agentpb.CheckHealth{BackendAddr: addrOf(srv), Path: "/", Host: host, HealthyThreshold: 1, StartTimeoutSeconds: 2, TimeoutSeconds: 1}
	}
	if res := c.Check(context.Background(), req("app.example.com")); !res.GetHealthy() {
		t.Fatalf("with host: %+v", res)
	}
	if res := c.Check(context.Background(), req("")); res.GetHealthy() || seen.Load() != addrOf(srv) {
		t.Fatalf("without host: %+v saw %v", res, seen.Load())
	}
	tcp := &agentpb.CheckHealth{BackendAddr: addrOf(srv), Host: "ignored", HealthyThreshold: 1, StartTimeoutSeconds: 2, TimeoutSeconds: 1}
	if res := c.Check(context.Background(), tcp); !res.GetHealthy() {
		t.Fatalf("tcp: %+v", res)
	}
}

// An app that only answers its backend address (it does not serve the name the panel sent,
// e.g. a custom domain added after its last deployment) must stay healthy.
func TestHTTPHostHeaderFallsBackToBackendAddress(t *testing.T) {
	var hosts []string
	var mu sync.Mutex
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hosts = append(hosts, r.Host)
		mu.Unlock()
		if r.Host != addrOf(srv) {
			http.Error(w, "unknown host", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := &Checker{State: running(), Unit: 10 * time.Millisecond}
	res := c.Check(context.Background(), &agentpb.CheckHealth{BackendAddr: addrOf(srv), Path: "/", Host: "new.example.com", HealthyThreshold: 1, StartTimeoutSeconds: 2, TimeoutSeconds: 1})
	if !res.GetHealthy() {
		t.Fatalf("fallback: %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(hosts) < 2 || hosts[0] != "new.example.com" || hosts[1] != addrOf(srv) {
		t.Fatalf("hosts tried = %v, want the name first, then the backend address", hosts)
	}
}

func TestHTTPHostHeaderNeverFallsBackOn5xx(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Host == "app.example.com" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		// Default/IP vhost answers 200; must NOT mask a 503 on the public host.
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := &Checker{State: running(), Unit: 10 * time.Millisecond}
	res := c.Check(context.Background(), &agentpb.CheckHealth{
		BackendAddr: addrOf(srv), Path: "/", Host: "app.example.com",
		HealthyThreshold: 1, StartTimeoutSeconds: 8, TimeoutSeconds: 5, IntervalSeconds: 5,
	})
	if res.GetHealthy() || !strings.Contains(res.GetDetail(), "http status 503") {
		t.Fatalf("expected unhealthy 503 without fallback, got %+v", res)
	}
}

func TestHTTPHostFallbackFailurePreservesFirstStatusAndSharesTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "app.example.com" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	client := &http.Client{Timeout: time.Second}
	start := time.Now()
	err := probeHTTP(context.Background(), client, srv.URL+"/", "app.example.com", 80*time.Millisecond)
	if err == nil || err.Error() != "http status 400" {
		t.Fatalf("probeHTTP err = %v, want http status 400", err)
	}
	if el := time.Since(start); el > 350*time.Millisecond {
		t.Fatalf("fallback did not share per-probe timeout: took %v", el)
	}
}

type failingRestarter struct{ fakeState }

func (f *failingRestarter) RestartCleanExit(context.Context, string) (bool, error) {
	return false, errors.New("engine denied restart")
}

func TestRestartCleanExitErrorIncludedInDetail(t *testing.T) {
	st := &failingRestarter{}
	c := &Checker{State: st, Unit: 10 * time.Millisecond}
	res := c.Check(context.Background(), &agentpb.CheckHealth{
		BackendAddr: "127.0.0.1:1", ContainerId: "c1", RestartExited: true, StartTimeoutSeconds: 100,
	})
	if res.GetHealthy() || !strings.Contains(res.GetDetail(), "restart failed: engine denied restart") {
		t.Fatalf("restart error discarded from detail: %+v", res)
	}
}
