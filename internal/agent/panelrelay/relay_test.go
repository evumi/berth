package panelrelay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

const testHealth = "/api/v1/healthz"

// fakePanel answers the health path with health and everything else with handle (or "ok").
type fakePanel struct {
	srv        *httptest.Server
	URL        string
	health     atomic.Int32
	healthHits atomic.Int32
	hits       atomic.Int32 // proxied requests
}

func newFakePanel(t *testing.T, health int32, handle http.HandlerFunc) *fakePanel {
	t.Helper()
	p := &fakePanel{}
	p.health.Store(health)
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == testHealth {
			p.healthHits.Add(1)
			w.WriteHeader(int(p.health.Load()))
			return
		}
		p.hits.Add(1)
		if handle == nil {
			_, _ = io.WriteString(w, "ok")
			return
		}
		handle(w, r)
	}))
	t.Cleanup(p.srv.Close)
	p.URL = p.srv.URL
	return p
}

// startRelay applies origins and serves on a free loopback port. It returns the relay and the
// base URL.
func startRelay(t *testing.T, cfg Config, origins ...string) (*Relay, string) {
	t.Helper()
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.ProbeInterval == 0 {
		cfg.ProbeInterval = 10 * time.Millisecond
	}
	r := New(cfg)
	if err := r.Apply(&agentpb.PanelRelay{Backends: origins, HealthPath: testHealth}); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = r.Serve(ctx, ln) }()
	return r, "http://" + ln.Addr().String()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// fetch makes one request with a fresh connection and reads the whole body.
func fetch(base string, hdr http.Header) (*http.Response, string, error) {
	req, err := http.NewRequest(http.MethodGet, base+"/x", nil)
	if err != nil {
		return nil, "", err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp, string(b), err
}

func TestHoldsRequestUntilPanelIsHealthy(t *testing.T) {
	p := newFakePanel(t, http.StatusServiceUnavailable, nil)
	r, base := startRelay(t, Config{}, p.URL)
	waitFor(t, "the first probe", func() bool { return p.healthHits.Load() > 0 && !r.Status()[0].Healthy })

	type result struct {
		code int
		body string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, body, err := fetch(base, nil)
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		done <- result{code, body, err}
	}()
	select {
	case res := <-done:
		t.Fatalf("request returned while the panel was draining: %+v", res)
	case <-time.After(150 * time.Millisecond):
	}
	p.health.Store(http.StatusOK)
	select {
	case res := <-done:
		if res.err != nil || res.code != http.StatusOK || res.body != "ok" {
			t.Fatalf("after recovery: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("held request was never delivered")
	}
	if n := p.hits.Load(); n != 1 {
		t.Fatalf("panel saw %d requests, want 1", n)
	}
}

func TestDialFailureMovesToAnotherBackend(t *testing.T) {
	a := newFakePanel(t, http.StatusOK, nil)
	b := newFakePanel(t, http.StatusOK, nil)
	r, base := startRelay(t, Config{ProbeInterval: time.Hour}, a.URL, b.URL)
	waitFor(t, "the first probes", func() bool { return a.healthHits.Load() > 0 && b.healthHits.Load() > 0 })
	// Still listed as healthy (the probe has run once), but refuses connections: the next request
	// goes to a first, and its dial failure must move it on to b.
	a.srv.Close()
	resp, body, err := fetch(base, nil)
	if err != nil || resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("resp=%v body=%q err=%v", resp, body, err)
	}
	if a.hits.Load() != 0 || b.hits.Load() != 1 {
		t.Fatalf("hits a=%d b=%d, want 0 and 1", a.hits.Load(), b.hits.Load())
	}
	if st := r.Status(); st[0].Healthy || !st[1].Healthy {
		t.Fatalf("status after dial failure: %+v", st)
	}
}

// flakyTransport fails the next n dials the way a refused connection does, then delegates.
type flakyTransport struct {
	base http.RoundTripper
	fail atomic.Int32
}

func (f *flakyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if f.fail.Add(-1) >= 0 {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}
	return f.base.RoundTrip(req)
}

// A single refused dial is network noise, not failover: the request is tried on the primary
// again and the standby, another SQLite writer, sees nothing. Only dialFailureThreshold
// consecutive failures move requests on.
func TestDialFailuresBelowThresholdStayOnPrimary(t *testing.T) {
	primary := newFakePanel(t, http.StatusOK, nil)
	standby := newFakePanel(t, http.StatusOK, nil)
	r, base := startRelay(t, Config{ProbeInterval: time.Hour}, primary.URL, standby.URL)
	waitFor(t, "both healthy", func() bool { st := r.Status(); return st[0].Healthy && st[1].Healthy })
	ft := &flakyTransport{base: newTransport()}
	ft.fail.Store(dialFailureThreshold - 1)
	r.proxy.Transport.(*relayTransport).base = ft
	resp, body, err := fetch(base, nil)
	if err != nil || resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("resp=%v body=%q err=%v", resp, body, err)
	}
	if primary.hits.Load() != 1 || standby.hits.Load() != 0 {
		t.Fatalf("hits primary=%d standby=%d, want 1 and 0", primary.hits.Load(), standby.hits.Load())
	}
	if st := r.Status(); !st[0].Healthy {
		t.Fatalf("primary taken out of rotation below the threshold: %+v", st)
	}
	// The success reset the count: the same number of failures again still stays home.
	ft.fail.Store(dialFailureThreshold - 1)
	if _, _, err := fetch(base, nil); err != nil || primary.hits.Load() != 2 || standby.hits.Load() != 0 {
		t.Fatalf("after a success: err=%v hits primary=%d standby=%d", err, primary.hits.Load(), standby.hits.Load())
	}
}

func TestDialFailuresAtThresholdFailOver(t *testing.T) {
	primary := newFakePanel(t, http.StatusOK, nil)
	standby := newFakePanel(t, http.StatusOK, nil)
	r, base := startRelay(t, Config{ProbeInterval: time.Hour}, primary.URL, standby.URL)
	waitFor(t, "both healthy", func() bool { st := r.Status(); return st[0].Healthy && st[1].Healthy })
	ft := &flakyTransport{base: newTransport()}
	ft.fail.Store(dialFailureThreshold)
	r.proxy.Transport.(*relayTransport).base = ft
	resp, body, err := fetch(base, nil)
	if err != nil || resp.StatusCode != http.StatusOK || body != "ok" {
		t.Fatalf("resp=%v body=%q err=%v", resp, body, err)
	}
	if primary.hits.Load() != 0 || standby.hits.Load() != 1 {
		t.Fatalf("hits primary=%d standby=%d, want 0 and 1", primary.hits.Load(), standby.hits.Load())
	}
	if st := r.Status(); st[0].Healthy || !st[1].Healthy {
		t.Fatalf("status after %d dial failures: %+v", dialFailureThreshold, st)
	}
}

// A probe that gets no answer counts like a failed dial; an explicit 503 (draining, standby)
// takes the panel out at once, because it said so itself.
func TestProbeNoAnswerNeedsThresholdButNotReadyIsImmediate(t *testing.T) {
	p := newFakePanel(t, http.StatusOK, nil)
	r, _ := startRelay(t, Config{ProbeInterval: time.Hour}, p.URL)
	waitFor(t, "healthy", func() bool { return r.Status()[0].Healthy })
	b := r.backends[0]
	for i := 1; i < dialFailureThreshold; i++ {
		r.noteUnreachable(context.Background(), b)
		if !r.Status()[0].Healthy {
			t.Fatalf("unhealthy after %d unanswered probes", i)
		}
	}
	r.noteUnreachable(context.Background(), b)
	if r.Status()[0].Healthy {
		t.Fatalf("still healthy after %d unanswered probes", dialFailureThreshold)
	}
	r.setHealth(context.Background(), b, true)
	r.setHealth(context.Background(), b, false)
	if r.Status()[0].Healthy {
		t.Fatal("an explicit not-ready answer must take effect at once")
	}
}

// Two healthy panels are two writers: the standby gets nothing while the first one is healthy.
func TestHealthyStandbyGetsNoTraffic(t *testing.T) {
	primary := newFakePanel(t, http.StatusOK, nil)
	standby := newFakePanel(t, http.StatusOK, nil)
	r, base := startRelay(t, Config{}, primary.URL, standby.URL)
	waitFor(t, "both healthy", func() bool { st := r.Status(); return st[0].Healthy && st[1].Healthy })
	for i := 0; i < 6; i++ {
		if resp, _, err := fetch(base, nil); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: resp=%v err=%v", i, resp, err)
		}
	}
	if primary.hits.Load() != 6 || standby.hits.Load() != 0 {
		t.Fatalf("hits primary=%d standby=%d, want 6 and 0", primary.hits.Load(), standby.hits.Load())
	}
}

// A connection cut after the request left must not be retried: the panel may have acted on it.
func TestCutMidResponseIsNotRetried(t *testing.T) {
	cut := newFakePanel(t, http.StatusOK, func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	})
	other := newFakePanel(t, http.StatusOK, nil)
	_, base := startRelay(t, Config{}, cut.URL, other.URL)
	waitFor(t, "the first probes", func() bool { return cut.healthHits.Load() > 0 && other.healthHits.Load() > 0 })
	resp, _, err := fetch(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	if cut.hits.Load() != 1 || other.hits.Load() != 0 {
		t.Fatalf("hits cut=%d other=%d, want 1 and 0", cut.hits.Load(), other.hits.Load())
	}
}

func TestWaitingOverflowReturns503(t *testing.T) {
	p := newFakePanel(t, http.StatusServiceUnavailable, nil)
	r, base := startRelay(t, Config{MaxWaiting: 1, MaxWait: 5 * time.Second}, p.URL)
	waitFor(t, "the first probe", func() bool { return p.healthHits.Load() > 0 && !r.Status()[0].Healthy })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/x", nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	waitFor(t, "the first request to wait", func() bool { return r.waiting.Load() == 1 })

	start := time.Now()
	resp, _, err := fetch(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("overflow took %v; it must answer at once", time.Since(start))
	}
}

func TestWaitTimeoutReturns503WithRetryAfter(t *testing.T) {
	p := newFakePanel(t, http.StatusServiceUnavailable, nil)
	r, base := startRelay(t, Config{MaxWait: 50 * time.Millisecond}, p.URL)
	waitFor(t, "the first probe", func() bool { return p.healthHits.Load() > 0 && !r.Status()[0].Healthy })
	resp, _, err := fetch(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "5" {
		t.Fatalf("status=%d Retry-After=%q, want 503 and 5", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if p.hits.Load() != 0 {
		t.Fatalf("a draining panel received %d requests", p.hits.Load())
	}
}

// Platform pages (tenant 502 pages, unknown hosts) do not wait for a panel or take a slot.
func TestPlatformPageDoesNotWait(t *testing.T) {
	p := newFakePanel(t, http.StatusServiceUnavailable, nil)
	r, base := startRelay(t, Config{MaxWait: 5 * time.Second}, p.URL)
	waitFor(t, "the first probe", func() bool { return p.healthHits.Load() > 0 && !r.Status()[0].Healthy })
	start := time.Now()
	resp, _, err := fetch(base+"/_berth/error", nil) // fetch appends /x
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || time.Since(start) > 2*time.Second {
		t.Fatalf("status=%d after %v, want 503 at once", resp.StatusCode, time.Since(start))
	}
	if r.waiting.Load() != 0 {
		t.Fatalf("%d requests waiting", r.waiting.Load())
	}
}

func TestNoBackendAnswersAtOnce(t *testing.T) {
	_, base := startRelay(t, Config{MaxWait: time.Minute})
	start := time.Now()
	resp, _, err := fetch(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || time.Since(start) > 2*time.Second {
		t.Fatalf("status=%d after %v, want an immediate 503", resp.StatusCode, time.Since(start))
	}
}

func TestClientAddressHeadersArePreserved(t *testing.T) {
	forwarded := map[string]string{
		"Forwarded":         "for=203.0.113.7;proto=https;host=panel.example.com",
		"X-Forwarded-For":   "203.0.113.7, 10.0.0.2",
		"X-Forwarded-Host":  "panel.example.com",
		"X-Forwarded-Proto": "https",
		"X-Forwarded-Port":  "443",
		"X-Real-Ip":         "203.0.113.7",
	}
	p := newFakePanel(t, http.StatusOK, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Seen-Host", r.Host)
		for _, name := range forwardedHeaders {
			w.Header().Set("Seen-"+name, strings.Join(r.Header.Values(name), ","))
		}
	})
	_, base := startRelay(t, Config{}, p.URL)
	hdr := http.Header{}
	for k, v := range forwarded {
		hdr.Set(k, v)
	}
	req, _ := http.NewRequest(http.MethodGet, base+"/x", nil)
	req.Host = "panel.example.com"
	for k, v := range hdr {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Seen-Host"); got != "panel.example.com" {
		t.Fatalf("Host = %q", got)
	}
	for name, want := range forwarded {
		if got := resp.Header.Get("Seen-" + name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestUpgradePassesThrough(t *testing.T) {
	p := newFakePanel(t, http.StatusOK, func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		if line, err := rw.ReadString('\n'); err == nil {
			_, _ = rw.WriteString(line)
			_ = rw.Flush()
		}
	})
	_, base := startRelay(t, Config{}, p.URL)
	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = fmt.Fprint(conn, "GET /ws HTTP/1.1\r\nHost: panel.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}
	_, _ = fmt.Fprint(conn, "ping\n")
	if line, err := br.ReadString('\n'); err != nil || line != "ping\n" {
		t.Fatalf("echo = %q, %v", line, err)
	}
}

func TestApplyRejectsInvalidBackends(t *testing.T) {
	tests := []struct {
		name     string
		backends []string
	}{
		{"ftp scheme", []string{"ftp://10.0.0.1:7000"}},
		{"path", []string{"http://10.0.0.1:7000/api"}},
		{"userinfo", []string{"http://user:pw@10.0.0.1:7000"}},
		{"query", []string{"http://10.0.0.1:7000?x=1"}},
		{"empty query marker", []string{"http://10.0.0.1:7000?"}},
		{"fragment", []string{"http://10.0.0.1:7000#x"}},
		{"no host", []string{"http://:7000"}},
		{"plain http to a public address", []string{"http://203.0.113.9:7000"}},
		{"plain http to a hostname", []string{"http://panel.example.com:7000"}},
		{"not a url", []string{"::not a url"}},
		{"too many", []string{"http://a:1", "http://a:2", "http://a:3", "http://a:4", "http://a:5", "http://a:6", "http://a:7", "http://a:8", "http://a:9", "http://a:10"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := New(Config{Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
			if err := r.Apply(&agentpb.PanelRelay{Backends: tt.backends}); err == nil {
				t.Fatal("Apply accepted an invalid list")
			}
			if n := len(r.Status()); n != 0 {
				t.Fatalf("a rejected list was applied: %d backends", n)
			}
		})
	}
}

func TestApplyPersistsAndNewReloads(t *testing.T) {
	state := filepath.Join(t.TempDir(), "panel-relay.json")
	r := New(Config{StateFile: state, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	pr := &agentpb.PanelRelay{Backends: []string{"http://127.0.0.1:7000", "https://100.64.0.5:7443"}, HealthPath: "/healthz"}
	if err := r.Apply(pr); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(state)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("state mode = %v, want 0600", fi.Mode().Perm())
	}
	again := New(Config{StateFile: state, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	got := again.Status()
	if len(got) != 2 || got[0].Origin != "http://127.0.0.1:7000" || got[1].Origin != "https://100.64.0.5:7443" {
		t.Fatalf("reloaded backends = %+v", got)
	}
	if again.healthPath != "/healthz" {
		t.Fatalf("reloaded health path = %q", again.healthPath)
	}
}

func TestApplyKeepsHealthOfBackendsThatStay(t *testing.T) {
	r := New(Config{Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := r.Apply(&agentpb.PanelRelay{Backends: []string{"http://127.0.0.1:7000", "http://127.0.0.1:7001"}}); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.backends[1].healthy = true
	r.mu.Unlock()
	r.noteDialFailure("http://127.0.0.1:7000")
	if err := r.Apply(&agentpb.PanelRelay{Backends: []string{"http://127.0.0.1:7000", "http://127.0.0.1:7002"}}); err != nil {
		t.Fatal(err)
	}
	got := r.Status()
	if got[0].Healthy || got[1].Healthy {
		t.Fatalf("health after re-push = %+v; the draining backend must stay out of rotation", got)
	}
}

// A state file that cannot be written must not refuse the backend list: the relay serves from
// memory and the Routes command the list belongs to has to apply the tenant routes.
func TestUnwritableStateStillAppliesBackends(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := New(Config{StateFile: filepath.Join(blocker, "panel-relay.json"), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := r.Apply(&agentpb.PanelRelay{Backends: []string{"http://127.0.0.1:7000"}}); err != nil {
		t.Fatalf("unwritable state file refused the backends: %v", err)
	}
	if got := r.Status(); len(got) != 1 || got[0].Origin != "http://127.0.0.1:7000" {
		t.Fatalf("backends = %+v", got)
	}
}
