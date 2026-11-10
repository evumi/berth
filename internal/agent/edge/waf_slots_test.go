package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"sync"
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
	for i := 0; i < 4; i++ {
		pr, pw := io.Pipe()
		writers = append(writers, pw)
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.inspectWAF(httptest.NewRecorder(), httptest.NewRequest("POST", "http://example.com/upload", pr), host, "slow")
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for srv.wafBuffering.Load() < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if srv.wafBuffering.Load() != 4 || srv.wafInFlight.Load() != 0 {
		t.Fatalf("buffering %d, holding inspection slots %d", srv.wafBuffering.Load(), srv.wafInFlight.Load())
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
	if srv.wafBuffering.Load() != 0 || srv.wafInFlight.Load() != 0 {
		t.Fatalf("counters after the uploads ended: buffering %d, in flight %d", srv.wafBuffering.Load(), srv.wafInFlight.Load())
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
