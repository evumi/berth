package wafengine

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

func slotEngine(t *testing.T, slots int) (*Engine, string) {
	t.Helper()
	_, p := routesEngine(t, func(*core.WAFSettings) {})
	e := New("test", slots)
	t.Cleanup(e.Close)
	if failed, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil || len(failed) != 0 {
		t.Fatal(err, failed)
	}
	return e, p.ID
}

func served(t *testing.T, e *Engine) *wafwire.Client {
	t.Helper()
	srv := httptest.NewServer(e.Handler())
	t.Cleanup(srv.Close)
	return &wafwire.Client{HTTP: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}}}}
}

// The engine answers before its caller gives up, and says which wait ended the budget.
func TestEngineSaysWhereTheBudgetWent(t *testing.T) {
	e, id := slotEngine(t, 1)
	c := served(t, e)
	req := wafwire.Request{ProfileID: id, Method: "GET", URI: "/", Protocol: "HTTP/1.1", Headers: http.Header{"Host": {"example.com"}}}
	call := func(d time.Duration, r wafwire.Request) (wafwire.Verdict, string) {
		ctx, cancel := context.WithTimeout(context.Background(), d)
		defer cancel()
		var v wafwire.Verdict
		err := c.Call(ctx, "/inspect", r, &v)
		return v, wafwire.Outcome(ctx, err)
	}
	if v, o := call(5*time.Second, req); o != core.WAFOutcomeOK || v.Timing == nil || v.Timing.RunUS <= 0 {
		t.Fatalf("%+v %s", v, o)
	}
	e.slots <- struct{}{} // an inspection that does not end
	if _, o := call(500*time.Millisecond, req); o != core.WAFOutcomeEngineWait {
		t.Fatalf("no slot: %s", o)
	}
	if s := e.Stats(); s.InUse != 1 || s.Waiting != 0 || s.Slots != 1 {
		t.Fatalf("%+v", s)
	}
	<-e.slots
	other := req
	other.ProfileID = strings.Repeat("0", 64)
	if _, o := call(5*time.Second, other); o != core.WAFOutcomeProfile {
		t.Fatalf("no rules: %s", o)
	}
	var s core.WAFEngineStats
	if err := c.Call(context.Background(), "/stats", nil, &s); err != nil || s.Profiles != 1 || s.HeapBytes == 0 || s.Goroutines == 0 || runtime.GOOS != "windows" && s.CPUSeconds <= 0 {
		t.Fatalf("%+v %v", s, err)
	}
}

// An inspection whose caller is gone keeps its slot until the phase it is in ends, is counted for
// that long, and then gives the slot back: nothing else holds on.
func TestAbandonedInspectionsReleaseTheirSlot(t *testing.T) {
	e, id := slotEngine(t, 2)
	before := runtime.NumGoroutine()
	body := []byte(strings.Repeat("name=a&text=the quick brown fox jumps over&", 400)) // some hundred milliseconds
	for range 12 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
		_, err := e.Inspect(ctx, wafwire.Request{ProfileID: id, Method: "POST", URI: "/", Protocol: "HTTP/1.1", Body: body,
			Headers: http.Header{"Host": {"example.com"}, "Content-Type": {"application/x-www-form-urlencoded"}}})
		cancel()
		var o *outcomeError
		if err != nil && (!errors.As(err, &o) || o.outcome != core.WAFOutcomeEngineRun && o.outcome != core.WAFOutcomeEngineWait) {
			t.Fatal(err)
		}
	}
	s := e.Stats()
	if s.InUse != 0 || s.Abandoned != 0 || s.Waiting != 0 {
		t.Fatalf("held on: %+v", s)
	}
	if s.AbandonedTotal == 0 || s.AbandonedMS <= 0 || s.AbandonedMaxMS <= 0 {
		t.Fatalf("not counted: %+v", s)
	}
	time.Sleep(20 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("%d goroutines, %d before", after, before)
	}
}

// A caller that gave up has sent its release already, or never will: nothing may be kept for it.
func TestLateVerdictsKeepNoTransaction(t *testing.T) {
	_, p := routesEngine(t, func(s *core.WAFSettings) { s.Production.ResponseHeaders, s.Production.Mode = true, "log" })
	e := New("test", 2)
	t.Cleanup(e.Close)
	if failed, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil || len(failed) != 0 {
		t.Fatal(err, failed)
	}
	held := func() int { e.pendingMu.Lock(); defer e.pendingMu.Unlock(); return len(e.pending) }
	req := wafwire.Request{ProfileID: p.ID, Method: "POST", URI: "/", Protocol: "HTTP/1.1", Body: []byte("[" + strings.Repeat("1,", 3900) + "1]"),
		Headers: http.Header{"Host": {"example.com"}, "User-Agent": {"Mozilla/5.0"}, "Accept": {"*/*"}, "Content-Type": {"application/json"}}}
	for i := range 8 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(5+5*i)*time.Millisecond)
		req.Transaction = strings.Repeat(string(rune('a'+i)), 64)
		_, err := e.Inspect(ctx, req)
		late := ctx.Err() != nil
		cancel()
		if n := held(); late && n != 0 {
			t.Fatalf("%d transactions kept for a caller that left (%v)", n, err)
		}
		e.take(req.Transaction, p.ID)
	}
	req.Transaction = strings.Repeat("f", 64)
	if _, err := e.Inspect(context.Background(), req); err != nil || held() != 1 {
		t.Fatalf("%v, %d kept", err, held())
	}
}
