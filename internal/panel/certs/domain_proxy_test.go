package certs

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

const probeHost = "app.example.org"

// testProber routes port 80 to httpSrv and port 443 to httpsSrv, whatever address it is given,
// so the probe sees what a proxy in front of the panel would return.
func testProber(ch *HTTPChallenges, httpSrv, httpsSrv *httptest.Server) *httpProber {
	return &httpProber{challenges: ch, sem: make(chan struct{}, probeConcurrency), timeout: 5 * time.Second,
		dial: func(ctx context.Context, network string, _ netip.Addr, port string) (net.Conn, error) {
			srv := httpSrv
			if port == "443" {
				srv = httpsSrv
			}
			if srv == nil {
				return nil, errProbeDial
			}
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		}}
}

func redirectTo(target string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.ReplaceAll(target, "{path}", r.URL.Path), http.StatusMovedPermanently)
	}
}

func TestHTTPProber(t *testing.T) {
	ch := NewHTTPChallenges(memstore.New())
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { http.Error(w, "blocked", code) }
	}
	var otherHits atomic.Int32
	tests := []struct {
		name       string
		http       http.Handler
		https      http.Handler
		want       ProbeResult
		otherHosts bool
	}{
		{name: "proof served", http: ch, want: ProbeResult{OK: true, Status: 200}},
		{name: "WAF 403", http: status(http.StatusForbidden), want: ProbeResult{Reason: probeBlocked, Status: 403}},
		{name: "challenge page 503", http: status(http.StatusServiceUnavailable), want: ProbeResult{Reason: probeBlocked, Status: 503}},
		{name: "rate limited 429", http: status(http.StatusTooManyRequests), want: ProbeResult{Reason: probeBlocked, Status: 429}},
		{name: "another server", http: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hello from nginx") }),
			want: ProbeResult{Reason: probeWrongResponse, Status: 200}},
		{name: "404", http: http.NotFoundHandler(), want: ProbeResult{Reason: probeWrongResponse, Status: 404}},
		{name: "redirect to https that answers", http: redirectTo("https://" + probeHost + "{path}"), https: ch,
			want: ProbeResult{OK: true, Redirected: true, Status: 200}},
		{name: "redirect to https that loses the path", http: redirectTo("https://" + probeHost + "{path}"), https: http.NotFoundHandler(),
			want: ProbeResult{Reason: probeHTTPSRedirect, Redirected: true, Status: 404}},
		{name: "redirect to https nobody answers", http: redirectTo("https://" + probeHost + "{path}"),
			want: ProbeResult{Reason: probeHTTPSRedirect, Redirected: true}},
		{name: "redirect to another host refused", http: redirectTo("https://evil.example.net{path}"), https: ch, otherHosts: true,
			want: ProbeResult{Reason: probeWrongResponse}},
		{name: "redirect to another path refused", http: redirectTo("https://" + probeHost + "/login"), https: ch, otherHosts: true,
			want: ProbeResult{Reason: probeWrongResponse}},
		{name: "redirect to another port refused", http: redirectTo("https://" + probeHost + ":8443{path}"), https: ch, otherHosts: true,
			want: ProbeResult{Reason: probeWrongResponse}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			httpSrv := httptest.NewServer(tt.http)
			defer httpSrv.Close()
			var httpsSrv *httptest.Server
			if tt.https != nil {
				h := tt.https
				httpsSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					otherHits.Add(1)
					h.ServeHTTP(w, r)
				}))
				defer httpsSrv.Close()
			}
			otherHits.Store(0)
			got := testProber(ch, httpSrv, httpsSrv).Probe(context.Background(), probeHost, addrs("192.0.2.10"))
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
			if tt.otherHosts && otherHits.Load() != 0 {
				t.Fatal("a refused redirect was followed")
			}
			ch.mu.Lock()
			left := len(ch.mem)
			ch.mu.Unlock()
			if left != 0 {
				t.Fatalf("%d probe tokens left in the challenge map", left)
			}
		})
	}
}

func TestHTTPProberRefusesBadInput(t *testing.T) {
	ch := NewHTTPChallenges(memstore.New())
	dialed := false
	p := &httpProber{challenges: ch, sem: make(chan struct{}, 1), timeout: time.Second,
		dial: func(context.Context, string, netip.Addr, string) (net.Conn, error) {
			dialed = true
			return nil, errProbeDial
		}}
	many := make([]netip.Addr, probeMaxPinnedAddrs+1)
	for i := range many {
		many[i] = netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)})
	}
	for name, tc := range map[string]struct {
		host string
		ips  []netip.Addr
	}{
		"no addresses":       {probeHost, nil},
		"too many addresses": {probeHost, many},
		"not a hostname":     {"app.example.org/../x", addrs("192.0.2.1")},
		"single label":       {"localhost", addrs("192.0.2.1")},
	} {
		if got := p.Probe(context.Background(), tc.host, tc.ips); got.OK || got.Reason != probeUnreachable {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if dialed {
		t.Fatal("dialed for invalid input")
	}
}

// The production dial never connects to loopback, private, link-local or mesh addresses, even
// when DNS (controlled by whoever owns the domain) points there.
func TestHTTPProberProductionDialRefusesNonPublic(t *testing.T) {
	p := newHTTPProber(NewHTTPChallenges(memstore.New()))
	for _, ip := range []string{"127.0.0.1", "10.0.0.5", "192.168.1.1", "169.254.169.254", "100.64.0.1", "::1", "fd7a:115c:a1e0::1", "fe80::1", "0.0.0.0"} {
		if conn, err := p.dial(context.Background(), "tcp", netip.MustParseAddr(ip), "80"); err == nil {
			conn.Close()
			t.Errorf("dialed %s", ip)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if got := p.Probe(ctx, probeHost, addrs("127.0.0.1", "::1", "10.0.0.5")); got.OK || got.Reason != probeUnreachable {
		t.Fatalf("probe of non-public addresses = %+v", got)
	}
}

// More probes than slots wait for one; none fails because others are running.
func TestHTTPProberConcurrencyWaits(t *testing.T) {
	ch := NewHTTPChallenges(memstore.New())
	srv := httptest.NewServer(ch)
	defer srv.Close()
	release := make(chan struct{})
	var mu sync.Mutex
	inFlight, maxInFlight := 0, 0
	p := &httpProber{challenges: ch, sem: make(chan struct{}, probeConcurrency), timeout: 10 * time.Second,
		dial: func(ctx context.Context, network string, _ netip.Addr, _ string) (net.Conn, error) {
			mu.Lock()
			inFlight++
			maxInFlight = max(maxInFlight, inFlight)
			mu.Unlock()
			defer func() { mu.Lock(); inFlight--; mu.Unlock() }()
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		}}
	const n = 6
	results := make(chan ProbeResult, n)
	for range n {
		go func() { results <- p.Probe(context.Background(), probeHost, addrs("192.0.2.10")) }()
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		cur := inFlight
		mu.Unlock()
		if cur == probeConcurrency {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("in flight = %d, want %d", cur, probeConcurrency)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The other two are queued, not failed.
	time.Sleep(100 * time.Millisecond)
	select {
	case r := <-results:
		t.Fatalf("a probe returned while all slots were busy: %+v", r)
	default:
	}
	close(release)
	for range n {
		if r := <-results; !r.OK {
			t.Fatalf("probe failed: %+v", r)
		}
	}
	if maxInFlight != probeConcurrency {
		t.Fatalf("max in flight = %d", maxInFlight)
	}
}

// A queued probe whose caller gives up returns without taking a slot.
func TestHTTPProberQueuedProbeHonorsContext(t *testing.T) {
	p := &httpProber{challenges: NewHTTPChallenges(memstore.New()), sem: make(chan struct{}, 1), timeout: time.Second}
	p.sem <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if got := p.Probe(ctx, probeHost, addrs("192.0.2.10")); got.OK || got.Reason != probeUnreachable {
		t.Fatalf("%+v", got)
	}
}
