package edge

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

// scriptedWAF fails the way it is told to.
type scriptedWAF struct {
	fakeWAF
	inspect   func(ctx context.Context) (wafwire.Verdict, error)
	reloading bool
}

func (f *scriptedWAF) Capacity() int            { return 1 }
func (f *scriptedWAF) Reloading(time.Time) bool { return f.reloading }
func (f *scriptedWAF) Inspect(ctx context.Context, _ wafwire.Request) (wafwire.Verdict, error) {
	return f.inspect(ctx)
}

func untilDone(ctx context.Context) (wafwire.Verdict, error) {
	<-ctx.Done()
	return wafwire.Verdict{}, ctx.Err()
}

func engineSays(reason string) func(context.Context) (wafwire.Verdict, error) {
	return func(context.Context) (wafwire.Verdict, error) {
		return wafwire.Verdict{}, &wafwire.StatusError{Code: 503, Body: reason + "\n"}
	}
}

// Each way an inspection can end without a verdict has its own name, and what became of the
// request is counted as it happened.
func TestWAFOutcomes(t *testing.T) {
	timing := &wafwire.Timing{WaitUS: 4000, RunUS: 12000}
	for _, c := range []struct {
		name      string
		inspect   func(context.Context) (wafwire.Verdict, error)
		reloading bool
		cancel    bool // the client leaves after 10 ms
		want      string
		timeout   bool
	}{
		{name: "verdict", inspect: func(context.Context) (wafwire.Verdict, error) {
			return wafwire.Verdict{Action: "allow", Timing: timing}, nil
		}, want: core.WAFOutcomeOK},
		{name: "rules too slow", inspect: untilDone, want: core.WAFOutcomeEngineRun, timeout: true},
		{name: "rules too slow, the engine says", inspect: engineSays("engine_run"), want: core.WAFOutcomeEngineRun, timeout: true},
		{name: "no slot in the engine", inspect: engineSays("engine_wait"), want: core.WAFOutcomeEngineWait, timeout: true},
		{name: "while compiling", inspect: untilDone, reloading: true, want: core.WAFOutcomeReload, timeout: true},
		{name: "client gone", inspect: untilDone, cancel: true, want: core.WAFOutcomeCanceled},
		{name: "client gone, the engine answers first", inspect: func(ctx context.Context) (wafwire.Verdict, error) {
			<-ctx.Done()
			return engineSays("engine_error")(ctx)
		}, cancel: true, want: core.WAFOutcomeCanceled},
		{name: "no answer", inspect: func(context.Context) (wafwire.Verdict, error) {
			return wafwire.Verdict{}, errors.New("dial unix: connection refused")
		}, want: core.WAFOutcomeRPC},
		{name: "unknown rules", inspect: engineSays("unknown_profile"), want: core.WAFOutcomeError},
		{name: "no rule set", inspect: engineSays(core.WAFOutcomeProfile), want: core.WAFOutcomeProfile},
		{name: "older engine", inspect: engineSays("inspection unavailable"), want: core.WAFOutcomeError},
	} {
		for _, mode := range []string{"open", "closed"} {
			t.Run(c.name+"/"+mode, func(t *testing.T) {
				srv, host, _ := wafHost(t, &scriptedWAF{inspect: c.inspect, reloading: c.reloading}, mode)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if c.cancel {
					time.AfterFunc(10*time.Millisecond, cancel)
				}
				rec := httptest.NewRecorder()
				ok := srv.inspectWAF(rec, httptest.NewRequest("GET", "http://example.com/", nil).WithContext(ctx), host, "r")
				h := srv.WAFHealth()
				if len(h) != 1 || h[0].Requests != 1 || h[0].Outcomes[c.want] != 1 || len(h[0].Outcomes) != 1 {
					t.Fatalf("%+v, want %s", h, c.want)
				}
				open, closed := uint64(0), uint64(0)
				if c.want != core.WAFOutcomeOK && c.want != core.WAFOutcomeCanceled {
					if mode == "open" {
						open = 1
					} else {
						closed = 1
					}
				}
				if h[0].Open != open || h[0].Closed != closed {
					t.Fatalf("passed %d refused %d, want %d %d", h[0].Open, h[0].Closed, open, closed)
				}
				if got := h[0].Summary().Timeouts == 1; got != c.timeout {
					t.Fatalf("timeout %v", got)
				}
				if wantOK := c.want == core.WAFOutcomeOK || mode == "open"; ok != wantOK {
					t.Fatalf("went on: %v, want %v (%d)", ok, wantOK, rec.Code)
				}
				if c.want == core.WAFOutcomeOK && (h[0].Run.Quantile(0.5) < 10 || h[0].Run.Quantile(0.5) > 20 || h[0].Wait.Quantile(0.5) > 5) {
					t.Fatalf("run %v wait %v", h[0].Run, h[0].Wait)
				}
				if q := srv.WAFQueue(); q.InFlight != 0 || q.Queued != 0 || srv.wafLarge.inFlight.Load() != 0 {
					t.Fatalf("slots left: %+v", q)
				}
			})
		}
	}
}

// Requests that end in the edge's own queue: too many of them, out of time, or left by the client.
func TestWAFOutcomesInTheQueue(t *testing.T) {
	hold := make(chan struct{})
	entered := make(chan struct{}, 1)
	f := &scriptedWAF{inspect: func(context.Context) (wafwire.Verdict, error) {
		entered <- struct{}{}
		<-hold
		return wafwire.Verdict{Action: "allow"}, nil
	}}
	srv, host, _ := wafHost(t, f, "open")
	var wg sync.WaitGroup
	wg.Go(func() {
		srv.inspectWAF(httptest.NewRecorder(), httptest.NewRequest("GET", "http://example.com/", nil), host, "holder")
	})
	<-entered
	srv.inspectWAF(httptest.NewRecorder(), httptest.NewRequest("GET", "http://example.com/", nil), host, "waits")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(5*time.Millisecond, cancel)
	srv.inspectWAF(httptest.NewRecorder(), httptest.NewRequest("GET", "http://example.com/", nil).WithContext(ctx), host, "leaves")
	close(hold)
	wg.Wait()
	h := srv.WAFHealth()[0]
	if h.Outcomes[core.WAFOutcomeQueueTimeout] != 1 || h.Outcomes[core.WAFOutcomeCanceled] != 1 || h.Outcomes[core.WAFOutcomeOK] != 1 || h.Open != 1 {
		t.Fatalf("%+v", h)
	}
	if q := srv.WAFQueue(); q.RejectedTimeout != 1 || q.RejectedCanceled != 1 || q.InFlight != 0 || q.Queued != 0 {
		t.Fatalf("%+v", q)
	}
}

// Large bodies cannot take the last place: a small request passes next to them.
func TestLargeBodiesLeaveAPlaceForSmallRequests(t *testing.T) {
	f := &capacityWAF{capacity: 2, entered: make(chan struct{}, 8), release: make(chan struct{})}
	srv, _, _ := wafHost(t, f, "closed")
	big, refused := srv.acquireWAFSlot(context.Background(), netip.Addr{}, wafLargeBody)
	if refused != "" {
		t.Fatal(refused)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, refused := srv.acquireWAFSlot(ctx, netip.Addr{}, 100<<10); refused != core.WAFOutcomeQueueTimeout {
		t.Fatalf("a second large body: %q", refused)
	}
	small, refused := srv.acquireWAFSlot(context.Background(), netip.Addr{}, 200)
	if refused != "" {
		t.Fatalf("a small request was kept out: %s", refused)
	}
	small()
	big()
	if srv.wafSlots.inFlight.Load() != 0 || srv.wafLarge.inFlight.Load() != 0 {
		t.Fatal("places left behind")
	}
}

type failingBody struct{ err error }

func (b failingBody) Read([]byte) (int, error) { return 0, b.err }
func (failingBody) Close() error               { return nil }

// A body that does not arrive in time and an upload the client breaks off are two things.
func TestWAFBodyOutcomes(t *testing.T) {
	for _, c := range []struct {
		err     error
		want    string
		refused uint64
	}{{&net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}, core.WAFOutcomeBodyTimeout, 1}, {io.ErrUnexpectedEOF, core.WAFOutcomeCanceled, 0}} {
		srv, host, _ := wafHost(t, &scriptedWAF{inspect: untilDone}, "open")
		r := httptest.NewRequest("POST", "http://example.com/", failingBody{c.err})
		rec := httptest.NewRecorder()
		if srv.inspectWAF(rec, r, host, "r") || rec.Code != http.StatusRequestTimeout {
			t.Fatalf("%d", rec.Code)
		}
		if h := srv.WAFHealth()[0]; h.Outcomes[c.want] != 1 || h.Closed != c.refused || h.Open != 0 {
			t.Fatalf("%+v, want %s", h, c.want)
		}
	}
}

// An hour is kept in slots of five minutes, services are bounded, and idle ones forgotten.
func TestWAFHealthWindow(t *testing.T) {
	clk := newFakeClock()
	srv := New(Config{Now: clk.Now})
	add := func(svc string, n int) {
		for range n {
			srv.wafHealth.add(healthKey{"org", "env", svc}, wafSample{outcome: core.WAFOutcomeOK, timed: true, total: 3 * time.Millisecond, body: 5000}, clk.Now())
		}
	}
	add("a", 3)
	clk.Advance(30 * time.Minute)
	add("a", 2)
	if h := srv.WAFHealth(); h[0].Requests != 5 || h[0].Bodies[core.WAFBodyBucket(5000)] != 5 {
		t.Fatalf("%+v", h)
	}
	clk.Advance(35 * time.Minute)
	if h := srv.WAFHealth(); h[0].Requests != 2 {
		t.Fatalf("the first slot is over: %+v", h)
	}
	for i := range core.WAFMaxHealthScopes + 10 {
		add(strings.Repeat("s", 1+i), 1)
	}
	if n := len(srv.wafHealth.scopes); n != core.WAFMaxHealthScopes || srv.wafHealth.overflowed.Load() == 0 {
		t.Fatalf("%d services kept", n)
	}
	if h := srv.WAFHealth(); len(h) != core.WAFMaxReportedHealthRows || h[0].ServiceID != "a" {
		t.Fatalf("%d rows, first %s", len(h), h[0].ServiceID)
	}
	clk.Advance(2 * time.Hour)
	if h := srv.WAFHealth(); len(h) != 0 || len(srv.wafHealth.scopes) != 0 {
		t.Fatal("idle services stay")
	}
	var b strings.Builder
	srv.wafHealth.writeMetrics(&b)
	if s := b.String(); !strings.Contains(s, `edge_waf_outcomes_total{outcome="ok"}`) || !strings.Contains(s, `edge_waf_inspect_seconds_bucket{le="0.005"}`) || strings.Contains(s, "service") && strings.Contains(s, `service="`) {
		t.Fatal(s)
	}
}
