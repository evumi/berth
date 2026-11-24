package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

type fakeWAF struct {
	err       error
	request   wafwire.Request
	sawCtxErr error // ctx.Err() observed synchronously inside Inspect, before the caller's defer cancel()
	called    bool
	action    string
	events    []core.WAFEvent
}

func (f *fakeWAF) Configure(context.Context, []core.WAFProfile) error { return nil }
func (f *fakeWAF) Inspect(ctx context.Context, r wafwire.Request) (wafwire.Verdict, error) {
	f.request = r
	f.called = true
	f.sawCtxErr = ctx.Err()
	return wafwire.Verdict{Action: f.action, Matches: []core.WAFMatch{{RuleID: 942100}}}, f.err
}
func (f *fakeWAF) Event(e core.WAFEvent) { f.events = append(f.events, e) }
func TestWAFUnavailableAndReplay(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(map[bool]string{false: "open", true: "closed"}[closed], func(t *testing.T) {
			p := core.DefaultWAFPlatform()
			p.Enabled = true
			s := core.DefaultWAFSettings()
			s.Production.Enabled = true
			if closed {
				s.Production.FailMode = "closed"
			}
			profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
			b, _ := json.Marshal(profile)
			srv := New(Config{})
			if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", WafProfileJson: b}}}); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("GET", "http://example.com/", nil)
			w := httptest.NewRecorder()
			ok := srv.inspectWAF(w, r, srv.tab.Load().hosts["example.com"], "req")
			if ok == closed {
				t.Fatalf("allowed=%v closed=%v", ok, closed)
			}
			if closed && w.Code != 503 {
				t.Fatalf("status=%d", w.Code)
			}
		})
	}
	f := &fakeWAF{action: "allow"}
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled = true
	s.BodyLimitKB = 1
	profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
	b, _ := json.Marshal(profile)
	srv := New(Config{WAF: f})
	_ = srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", WafProfileJson: b}}})
	body := strings.Repeat("x", 4096)
	r := httptest.NewRequest("POST", "http://example.com/upload", strings.NewReader(body))
	r.Header.Set("Upgrade", "websocket")
	w := httptest.NewRecorder()
	if !srv.inspectWAF(w, r, srv.tab.Load().hosts["example.com"], "r") {
		t.Fatal("blocked")
	}
	got, _ := io.ReadAll(r.Body)
	if string(got) != body || len(f.request.Body) != 1024 || !f.request.Truncated {
		t.Fatal("body replay or limit failed")
	}
	f.err = errors.New("down")
	profile.FailClosed = true
	b, _ = json.Marshal(profile)
	_ = srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", WafProfileJson: b}}})
	if srv.inspectWAF(httptest.NewRecorder(), httptest.NewRequest("GET", "http://example.com/", nil), srv.tab.Load().hosts["example.com"], "r") {
		t.Fatal("RPC failure bypassed closed")
	}
}

// slowBody delivers one byte after delay, then EOF. It simulates a client whose upload takes
// longer than the (short) inspection timeout but well within the generous body-receive budget.
type slowBody struct {
	delay time.Duration
	sent  bool
}

func (s *slowBody) Read(p []byte) (int, error) {
	if s.sent {
		return 0, io.EOF
	}
	time.Sleep(s.delay)
	s.sent = true
	p[0] = 'x'
	return 1, nil
}

// The inspection timeout (profile default: 50 ms) must budget only the engine call, not the
// time spent buffering the client's upload. Before the fix, the same context was created
// before the (potentially slow) body read and passed to Inspect, so a slow upload could hand
// the engine an already-expired context — and, with fail_mode: open, the request would then be
// forwarded uninspected.
func TestWAFBodyBufferingDoesNotBorrowInspectionTimeout(t *testing.T) {
	f := &fakeWAF{action: "allow"}
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled = true
	profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
	if profile.TimeoutMS >= 120 {
		t.Fatalf("test assumes a short default inspection timeout, got %dms", profile.TimeoutMS)
	}
	b, _ := json.Marshal(profile)
	srv := New(Config{WAF: f})
	if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", WafProfileJson: b}}}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "http://example.com/upload", &slowBody{delay: 120 * time.Millisecond})
	w := httptest.NewRecorder()
	if !srv.inspectWAF(w, r, srv.tab.Load().hosts["example.com"], "r") {
		t.Fatal("request rejected")
	}
	if !f.called {
		t.Fatal("engine never invoked")
	}
	if f.sawCtxErr != nil {
		t.Fatalf("inspection context already expired once the body was buffered: %v", f.sawCtxErr)
	}
	if w.Code == http.StatusRequestTimeout {
		t.Fatal("slow body incorrectly rejected with 408")
	}
}

func TestWAFCloudflareTrust(t *testing.T) {
	c := core.DefaultWAFPlatform().ClientIP
	c.TrustedCIDRs = []string{"173.245.48.0/20", "2606:4700::/32"}
	for _, tt := range []struct {
		name, remote, xff, cf, want string
		trusted                     bool
	}{
		{"trusted", "127.0.0.1:1234", "173.245.48.1", "203.0.113.4", "203.0.113.4", true},
		{"direct", "127.0.0.1:1234", "198.51.100.1", "", "198.51.100.1", false},
		{"direct spoof", "127.0.0.1:1234", "198.51.100.1", "203.0.113.4", "198.51.100.1", false},
		{"untrusted edge caller", "198.51.100.8:1234", "173.245.48.1", "203.0.113.4", "198.51.100.8", false},
		{"forged left chain", "127.0.0.1:1234", "173.245.48.1, 198.51.100.1", "203.0.113.4", "198.51.100.1", false},
		{"invalid header", "127.0.0.1:1234", "173.245.48.1", "evil", "173.245.48.1", false},
		{"IPv6", "127.0.0.1:1234", "2606:4700::1", "2001:db8::1", "2001:db8::1", true},
		{"direct IPv6 spoof", "[::1]:1234", "2001:db8::8", "203.0.113.4", "2001:db8::8", false},
		{"mapped IPv4", "127.0.0.1:1234", "::ffff:173.245.48.1", "::ffff:203.0.113.4", "203.0.113.4", true},
		{"missing CF header", "127.0.0.1:1234", "173.245.48.1", "", "173.245.48.1", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
			r.RemoteAddr = tt.remote
			r.Header.Set("X-Forwarded-For", tt.xff)
			r.Header.Set("CF-Connecting-IP", tt.cf)
			pol := newClientPolicy(c)
			got, trust := resolveClientIP(r, &pol)
			if got != tt.want || trust != tt.trusted {
				t.Fatalf("%s %v", got, trust)
			}
		})
	}
}

func TestWAFCustomProxyTrust(t *testing.T) {
	for _, tt := range []struct{ name, remote, xff, header, value, want string }{
		{"trusted header", "127.0.0.1:1234", "192.0.2.1", "X-Real-IP", "203.0.113.4", "203.0.113.4"},
		{"untrusted header", "127.0.0.1:1234", "198.51.100.1", "X-Real-IP", "203.0.113.4", "198.51.100.1"},
		{"CF not custom proxy", "127.0.0.1:1234", "173.245.48.1", "X-Real-IP", "203.0.113.4", "173.245.48.1"},
		{"trusted chain", "127.0.0.1:1234", "203.0.113.4, 192.0.2.2, 192.0.2.1", "X-Forwarded-For", "", "203.0.113.4"},
		{"forged left chain", "127.0.0.1:1234", "203.0.113.4, 198.51.100.1, 192.0.2.1", "X-Forwarded-For", "", "198.51.100.1"},
		{"external edge caller", "198.51.100.1:1234", "192.0.2.1", "X-Real-IP", "203.0.113.4", "198.51.100.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
			r.RemoteAddr = tt.remote
			r.Header.Set("X-Forwarded-For", tt.xff)
			r.Header.Set("CF-Connecting-IP", "203.0.113.99")
			if tt.header != "X-Forwarded-For" {
				r.Header.Set(tt.header, tt.value)
			}
			c := core.WAFClientIP{Mode: "custom", Header: tt.header, TrustedCIDRs: []string{"192.0.2.0/24"}}
			pol := newClientPolicy(c)
			if ip, cf := resolveClientIP(r, &pol); ip != tt.want || cf {
				t.Fatalf("got %q, CF=%v; want %q", ip, cf, tt.want)
			}
		})
	}
}

type responseFake struct {
	fakeWAF
	response    wafwire.Verdict
	responseErr error
	released    int
}

func (f *responseFake) InspectResponse(context.Context, wafwire.Response) (wafwire.Verdict, error) {
	return f.response, f.responseErr
}
func (f *responseFake) Release(context.Context, wafwire.Release) { f.released++ }
func TestWAFResponseFailureAndCleanup(t *testing.T) {
	for _, tt := range []struct {
		name, action  string
		closed, block bool
		err, want     error
	}{{name: "block", action: "block", block: true, want: errWAFBlocked}, {name: "log", action: "log", block: true}, {name: "closed timeout", closed: true, err: context.DeadlineExceeded, want: errWAFUnavailable}, {name: "open timeout", err: context.DeadlineExceeded}} {
		t.Run(tt.name, func(t *testing.T) {
			f := &responseFake{fakeWAF: fakeWAF{action: "allow"}, response: wafwire.Verdict{Action: tt.action}, responseErr: tt.err}
			srv := New(Config{WAF: f})
			p := core.DefaultWAFPlatform()
			p.Enabled = true
			s := core.DefaultWAFSettings()
			s.Production.Enabled = true
			s.Production.ResponseHeaders = true
			profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
			profile.FailClosed = tt.closed
			profile.Block = tt.block
			b, _ := json.Marshal(profile)
			if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", WafProfileJson: b}}}); err != nil {
				t.Fatal(err)
			}
			e := srv.tab.Load().hosts["example.com"]
			request := httptest.NewRequest("GET", "http://example.com/", nil)
			request.Header.Set("Upgrade", "websocket")
			r, release := srv.prepareWAFResponse(request, e)
			if !srv.inspectWAF(httptest.NewRecorder(), r, e, "rid") {
				t.Fatal("request rejected")
			}
			body := io.NopCloser(strings.NewReader("stream remains untouched"))
			resp := &http.Response{StatusCode: 200, Proto: "HTTP/1.1", Header: http.Header{}, Body: body}
			err := srv.inspectWAFResponse(r, resp, e, "rid")
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v want %v", err, tt.want)
			}
			got, _ := io.ReadAll(resp.Body)
			if string(got) != "stream remains untouched" {
				t.Fatal("response body was consumed")
			}
			release()
			// A response inspection that succeeded ended the engine's transaction itself; one
			// that failed left it there, and it is released once. Either way the slot is free.
			want := 0
			if tt.err != nil {
				want = 1
			}
			if f.released != want || srv.wafResponseHeld.Load() != 0 {
				t.Fatalf("released %d time(s), want %d; %d slot(s) still held", f.released, want, srv.wafResponseHeld.Load())
			}
		})
	}
}

// capacityWAF reports a fixed advertised capacity and blocks each Inspect call until released,
// signaling entered on the way in so a test can wait for several concurrent calls to be in
// flight before checking admission.
type capacityWAF struct {
	fakeWAF
	capacity int
	entered  chan struct{}
	release  chan struct{}
}

func (f *capacityWAF) Capacity() int { return f.capacity }
func (f *capacityWAF) Inspect(context.Context, wafwire.Request) (wafwire.Verdict, error) {
	f.entered <- struct{}{}
	<-f.release
	return wafwire.Verdict{Action: "allow"}, nil
}

// Edge must admit no more concurrent inspections than the plugin's advertised capacity, not a
// fixed guess: too low causes false WAF-busy rejections while slots sit idle (the historical
// default of 32 against an engine sized at 2x CPU), too high causes busy/fail-open storms.
func TestWAFCapacityAlignedWithPlugin(t *testing.T) {
	f := &capacityWAF{capacity: 2, entered: make(chan struct{}, 2), release: make(chan struct{})}
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled = true
	s.Production.FailMode = "closed" // so a rejected admission is observably blocked, not silently fail-open
	profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
	b, _ := json.Marshal(profile)
	srv := New(Config{WAF: f})
	if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "example.com", WafProfileJson: b}}}); err != nil {
		t.Fatal(err)
	}
	host := srv.tab.Load().hosts["example.com"]
	inspect := func(rid string) bool {
		return srv.inspectWAF(httptest.NewRecorder(), httptest.NewRequest("GET", "http://example.com/", nil), host, rid)
	}

	var wg sync.WaitGroup
	results := make([]bool, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = inspect(fmt.Sprintf("in-flight-%d", i))
		}(i)
	}
	<-f.entered
	<-f.entered // both inspections are now in flight, holding an admission slot each

	if inspect("over-capacity") {
		t.Fatal("a third concurrent inspection should have been rejected at capacity 2")
	}

	close(f.release)
	wg.Wait()
	for i, ok := range results {
		if !ok {
			t.Fatalf("in-flight inspection %d unexpectedly rejected", i)
		}
	}

	// Capacity freed up: a new inspection should be admitted again. Inspect itself never
	// blocks again once release is closed, so this call returns immediately.
	if !inspect("after-release") {
		t.Fatal("inspection should be admitted once capacity is free")
	}
}

// More than 32 distinct profiles must not drop invisibly: the excess ids must be reported so a
// "WAF not inspecting on node X (capacity)" view can be built from them.
func TestWAFDroppedProfilesOverCapacity(t *testing.T) {
	const total = 40
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	hosts := make([]*agentpb.EdgeHost, 0, total)
	ids := make([]string, 0, total)
	for i := 1; i <= total; i++ {
		s := core.DefaultWAFSettings()
		s.Production.Enabled = true
		s.AnomalyThreshold = i // varies the profile hash so every host gets a distinct profile id
		profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
		ids = append(ids, profile.ID)
		b, _ := json.Marshal(profile)
		hosts = append(hosts, &agentpb.EdgeHost{Host: fmt.Sprintf("h%02d.example.com", i), WafProfileJson: b})
	}
	srv := New(Config{WAF: &fakeWAF{action: "allow"}})
	if err := srv.Apply(&agentpb.ApplyEdge{Hosts: hosts}); err != nil {
		t.Fatal(err)
	}

	dropped := srv.DroppedWAFProfiles()
	sort.Strings(dropped)
	sortedIDs := append([]string(nil), ids...)
	sort.Strings(sortedIDs)
	wantDropped := sortedIDs[32:]
	if !slices.Equal(dropped, wantDropped) {
		t.Fatalf("dropped = %v, want %v (deterministic: the 32 lowest ids are kept)", dropped, wantDropped)
	}

	// Back under capacity: nothing should still be reported as dropped.
	if err := srv.Apply(&agentpb.ApplyEdge{Hosts: hosts[:5]}); err != nil {
		t.Fatal(err)
	}
	if got := srv.DroppedWAFProfiles(); len(got) != 0 {
		t.Fatalf("want no dropped profiles under capacity, got %v", got)
	}
}

// A profile this agent rejects (here: past the size limit) must not turn a fail_closed host
// into an unguarded one; a fail-open host keeps being served.
func TestWAFRejectedProfileFollowsFailPolicy(t *testing.T) {
	oversized := func(closed bool) []byte {
		p := core.DefaultWAFPlatform()
		p.Enabled = true
		s := core.DefaultWAFSettings()
		s.Production.Enabled = true
		if closed {
			s.Production.FailMode = "closed"
		}
		prof := core.EffectiveWAF(p, s, core.EnvProduction, nil)
		// 200 exclusions with long paths and targets pass the settings validation (count and
		// per-field limits) yet marshal past the decode limit.
		for range 200 {
			prof.Exclusions = append(prof.Exclusions, core.WAFExclusion{RuleID: 942100, PathPrefix: "/" + strings.Repeat("a", 250), Target: "ARGS:" + strings.Repeat("b", 120)})
		}
		b, _ := json.Marshal(prof)
		if len(b) <= core.WAFMaxProfileBytes {
			t.Fatalf("test profile is %d bytes, not oversized", len(b))
		}
		return b
	}
	f := &fakeWAF{action: "allow"}
	srv := New(Config{WAF: f})
	ok := core.EffectiveWAF(core.WAFPlatform{Enabled: true, MaxParanoia: 2, InspectTimeoutMS: 50, BodyLimitKB: 128, ClientIP: core.WAFClientIP{Mode: "direct"}},
		core.WAFSettings{Production: core.WAFEnvironment{Enabled: true, Mode: "log", Paranoia: 1, FailMode: "open"}, AnomalyThreshold: 5, BodyLimitKB: 128}, core.EnvProduction, nil)
	okJSON, _ := json.Marshal(ok)
	if err := srv.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{
		{Host: "closed.example.com", WafProfileJson: oversized(true)},
		{Host: "open.example.com", WafProfileJson: oversized(false)},
		{Host: "fine.example.com", WafProfileJson: okJSON},
	}}); err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]bool{"closed.example.com": false, "open.example.com": true, "fine.example.com": true} {
		r := httptest.NewRequest("GET", "http://"+host+"/", nil)
		w := httptest.NewRecorder()
		if got := srv.inspectWAF(w, r, srv.tab.Load().hosts[host], "req"); got != want {
			t.Fatalf("%s: allowed=%v, want %v", host, got, want)
		}
		if !want && w.Code != 503 {
			t.Fatalf("%s: status=%d", host, w.Code)
		}
	}
}
