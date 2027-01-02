package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

// budgetWAF records each inspection's body size and how long it was given.
type budgetWAF struct {
	fakeWAF
	mu      sync.Mutex
	budgets map[int]time.Duration
	calls   int
}

func (f *budgetWAF) Capacity() int { return 1 }
func (f *budgetWAF) Inspect(ctx context.Context, r wafwire.Request) (wafwire.Verdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if d, ok := ctx.Deadline(); ok {
		f.budgets[len(r.Body)] = time.Until(d)
	}
	return wafwire.Verdict{Action: "allow"}, nil
}

func wafHost(t *testing.T, f WAF, failMode string) (*Server, *hostEntry, *core.WAFProfile) {
	t.Helper()
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled = true
	s.Production.FailMode = failMode
	profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
	b, _ := json.Marshal(profile)
	srv := New(Config{WAF: f})
	if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", WafProfileJson: b}}}); err != nil {
		t.Fatal(err)
	}
	return srv, srv.tab.Load().hosts["example.com"], profile
}

// A client that trickles its body used to hold one of the node's few inspection slots while
// the edge waited for the body: two slow uploads left every other request of the node
// uninspected (fail-open) or refused (fail-closed). The slot is taken once the body is here.
func TestSlowBodiesDoNotHoldInspectionSlots(t *testing.T) {
	f := &budgetWAF{budgets: map[int]time.Duration{}}
	srv, host, _ := wafHost(t, f, "closed") // closed: a request refused for capacity is visible
	// More slow uploads than the engine has slots (capacity 1), none of them finishing.
	var writers []*io.PipeWriter
	var wg sync.WaitGroup
	for range 4 {
		pr, pw := io.Pipe()
		writers = append(writers, pw)
		wg.Go(func() {
			srv.inspectWAF(httptest.NewRecorder(), httptest.NewRequest("POST", "http://example.com/upload", pr), host, "slow")
		})
	}
	deadline := time.Now().Add(5 * time.Second)
	for srv.wafBuffering.Load() < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if srv.wafBuffering.Load() != 4 || srv.wafSlots.inFlight.Load() != 0 {
		t.Fatalf("buffering %d, holding inspection slots %d", srv.wafBuffering.Load(), srv.wafSlots.inFlight.Load())
	}
	// Another request is inspected as if they were not there.
	rec := httptest.NewRecorder()
	if !srv.inspectWAF(rec, httptest.NewRequest("GET", "http://example.com/?q=1", nil), host, "other") {
		t.Fatalf("a request was refused while slow uploads were buffering: %d", rec.Code)
	}
	f.mu.Lock()
	calls := f.calls
	f.mu.Unlock()
	if calls != 1 {
		t.Fatalf("the engine saw %d requests, want the one that was complete", calls)
	}
	for _, w := range writers {
		_ = w.Close()
	}
	wg.Wait()
	if srv.wafBuffering.Load() != 0 || srv.wafSlots.inFlight.Load() != 0 {
		t.Fatalf("counters after the uploads ended: buffering %d, in flight %d", srv.wafBuffering.Load(), srv.wafSlots.inFlight.Load())
	}
}

// Inspecting a body takes time in proportion to its size. With one fixed timeout a body padded
// to a few KiB timed out: passed uninspected under fail-open, refused under fail-closed.
func TestInspectionBudgetGrowsWithTheBody(t *testing.T) {
	f := &budgetWAF{budgets: map[int]time.Duration{}}
	srv, host, profile := wafHost(t, f, "open")
	base := time.Duration(profile.TimeoutMS) * time.Millisecond
	for _, size := range []int{0, 16 << 10, 100 << 10} {
		var body io.Reader
		if size > 0 {
			body = bytes.NewReader(make([]byte, size))
		}
		method := "POST"
		if size == 0 {
			method = "GET"
		}
		if !srv.inspectWAF(httptest.NewRecorder(), httptest.NewRequest(method, "http://example.com/", body), host, "r") {
			t.Fatalf("%d bytes refused", size)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for size, got := range f.budgets {
		want := base + time.Duration(size/1024)*wafPerKiB
		if got > want || got < want-200*time.Millisecond {
			t.Errorf("%d bytes: budget %v, want about %v", size, got, want)
		}
	}
	if f.budgets[100<<10] < 10*f.budgets[0] {
		t.Errorf("a 100 KiB body got %v against %v without one", f.budgets[100<<10], f.budgets[0])
	}
}

func TestWAFInspectBudgetRoundsFractionalKiB(t *testing.T) {
	if got, want := wafInspectBudget(50, 0), 50*time.Millisecond; got != want {
		t.Fatalf("0 bytes: got %v, want %v", got, want)
	}
	if got, want := wafInspectBudget(50, 64), 50*time.Millisecond+wafPerKiB; got != want {
		t.Fatalf("64 bytes: got %v, want %v", got, want)
	}
	if got, want := wafInspectBudget(50, 3600), 50*time.Millisecond+4*wafPerKiB; got != want {
		t.Fatalf("3600 bytes: got %v, want %v", got, want)
	}
	if got, want := wafInspectBudget(50, 4096), 50*time.Millisecond+4*wafPerKiB; got != want {
		t.Fatalf("4096 bytes: got %v, want %v", got, want)
	}
}

type timedWAF struct {
	fakeWAF
	capacity int
	delay    time.Duration
	active   atomic.Int64
	maxSeen  atomic.Int64
	calls    atomic.Int64
}

func (f *timedWAF) Capacity() int { return f.capacity }
func (f *timedWAF) Inspect(ctx context.Context, _ wafwire.Request) (wafwire.Verdict, error) {
	cur := f.active.Add(1)
	for {
		prev := f.maxSeen.Load()
		if cur <= prev || f.maxSeen.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer f.active.Add(-1)
	f.calls.Add(1)
	select {
	case <-time.After(f.delay):
		return wafwire.Verdict{Action: "allow"}, nil
	case <-ctx.Done():
		return wafwire.Verdict{}, ctx.Err()
	}
}

// Short concurrency bursts above wafCapacity must wait briefly in FIFO order and get inspected
// rather than failing closed (503) or silently bypassing (fail-open) immediately.
func TestWAFBurstQueuesInsteadOfInstantReject(t *testing.T) {
	f := &timedWAF{capacity: 2, delay: 4 * time.Millisecond}
	srv, host, _ := wafHost(t, f, "closed")
	const burst = 8
	var okCount atomic.Int64
	var wg sync.WaitGroup
	for range burst {
		wg.Go(func() {
			rec := httptest.NewRecorder()
			if srv.inspectWAF(rec, httptest.NewRequest("GET", "http://example.com/", nil), host, "burst") {
				okCount.Add(1)
			}
		})
	}
	wg.Wait()
	if okCount.Load() != burst || f.calls.Load() != burst {
		t.Fatalf("ok=%d calls=%d, want all %d inspected", okCount.Load(), f.calls.Load(), burst)
	}
	if f.maxSeen.Load() > 2 {
		t.Fatalf("concurrent engine calls = %d, exceeded capacity 2", f.maxSeen.Load())
	}
	qs := srv.WAFQueue()
	if qs.InFlight != 0 || qs.Queued != 0 {
		t.Fatalf("residual queue state after burst: %+v", qs)
	}
}

// Default upstream transport must keep enough idle connections per backend so concurrency past 32
// does not churn TCP connections on every request.
func TestDefaultUpstreamTransportPoolSizing(t *testing.T) {
	srv := New(Config{})
	tr, ok := srv.tr.(*http.Transport)
	if !ok {
		t.Fatalf("default transport = %T, want *http.Transport", srv.tr)
	}
	if tr.MaxIdleConns < 1024 || tr.MaxIdleConnsPerHost < 256 {
		t.Fatalf("MaxIdleConns=%d MaxIdleConnsPerHost=%d, want >= 1024 and >= 256", tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	}
	if tr.IdleConnTimeout != defaultUpstreamIdleConnTimeout || tr.IdleConnTimeout >= 5*time.Second {
		t.Fatalf("IdleConnTimeout = %v, want %v (< 5s Node/uvicorn default)", tr.IdleConnTimeout, defaultUpstreamIdleConnTimeout)
	}
	custom := New(Config{IdleConnTimeout: 2 * time.Second})
	if got := custom.tr.(*http.Transport).IdleConnTimeout; got != 2*time.Second {
		t.Fatalf("custom IdleConnTimeout = %v, want 2s", got)
	}
}

func TestWAFQueueTimeoutFullAndMetrics(t *testing.T) {
	f := &capacityWAF{capacity: 1, entered: make(chan struct{}, 2), release: make(chan struct{})}
	srv, host, _ := wafHost(t, f, "closed")

	var activeWG sync.WaitGroup
	activeWG.Go(func() {
		srv.inspectWAF(httptest.NewRecorder(), httptest.NewRequest("GET", "http://example.com/", nil), host, "holder")
	})
	<-f.entered

	// Timeout rejection when the active slot stays busy past the request deadline.
	tctx, tcancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer tcancel()
	if release, refused := srv.acquireWAFSlot(tctx, netip.Addr{}, 0); refused == "" {
		release()
		t.Fatal("expected acquireWAFSlot to time out while capacity 1 is occupied")
	}

	// Queue-full rejection once wafQueueMax waiters are already queued.
	qctx, qcancel := context.WithCancel(context.Background())
	var qWG sync.WaitGroup
	for range wafQueueMax {
		qWG.Go(func() {
			if release, refused := srv.acquireWAFSlot(qctx, netip.Addr{}, 0); refused == "" {
				release()
			}
		})
	}
	deadline := time.Now().Add(5 * time.Second)
	for srv.WAFQueue().Queued < wafQueueMax && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := srv.WAFQueue().Queued; got != wafQueueMax {
		qcancel()
		close(f.release)
		qWG.Wait()
		activeWG.Wait()
		t.Fatalf("queued = %d, want %d", got, wafQueueMax)
	}
	if release, refused := srv.acquireWAFSlot(context.Background(), netip.Addr{}, 0); refused == "" {
		release()
		t.Fatal("expected acquireWAFSlot to reject immediately when queue is full")
	}

	var metricsBuf bytes.Buffer
	srv.writeMetrics(&metricsBuf)
	out := metricsBuf.String()
	for _, want := range []string{
		"edge_waf_in_flight 1\n",
		"edge_waf_capacity 1\n",
		"edge_waf_queued 256\n",
		`edge_waf_queue_rejected_total{reason="full"} 1`,
		`edge_waf_queue_rejected_total{reason="timeout"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %q:\n%s", want, out)
		}
	}

	qcancel()
	qWG.Wait()
	close(f.release)
	activeWG.Wait()

	if qs := srv.WAFQueue(); qs.InFlight != 0 || qs.Queued != 0 {
		t.Fatalf("residual queue state after cleanup: %+v", qs)
	}
}
