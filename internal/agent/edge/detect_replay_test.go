package edge

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// What the edge cannot tell apart from an ordinary client is part of the contract: these are the
// levels a slow visitor reaches when parts of the attack are missing. docs/WAF.md quotes them.
func TestSlowScanWithoutTheGiveaways(t *testing.T) {
	for _, tt := range []struct {
		name string
		call func(i int) call
		want string // the highest level
	}{
		{"no scanner files", func(i int) call {
			if c := slowScan(i); i%9 != 6 {
				return c
			}
			return call{host: hostA.host, client: attacker, path: fmt.Sprintf("/v1/keys/k%c", 'a'+i%26)}
		}, core.WAFLevelBan},
		// Twenty colleagues with an expired session look the same.
		{"only refused and unknown routes", func(i int) call {
			if i%2 == 0 {
				return call{host: hostA.host, client: attacker, path: fmt.Sprintf("/v1/orgs/%d/invitations", 1000+i)}
			}
			return call{host: hostA.host, client: attacker, path: fmt.Sprintf("/internal/r%c%c", 'a'+i%26, 'a'+i/26%26)}
		}, core.WAFLevelObserve},
		{"only a paid model that is refused", func(int) call {
			return call{host: hostA.host, client: attacker, path: "/v1/chat/completions", method: http.MethodPost, hdr: map[string]string{"X-Model": "paid"}}
		}, core.WAFLevelObserve},
		// Accounts abused through requests that succeed need the application's own report.
		{"only requests that succeed", func(i int) call {
			return call{host: hostA.host, client: attacker, path: []string{"/signup", "/v1/chat/completions", "/v1/models"}[i%3], method: http.MethodPost}
		}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a"})
			got := ""
			for i := range 243 {
				f.send(tt.call(i))
				for _, d := range f.reports() {
					if core.WAFLevelRank(d.Level) > core.WAFLevelRank(got) {
						got = d.Level
						t.Logf("%s at request %d, score %d: %+v", got, i, d.Score, d.Signals)
					}
					f.srv.confirm([]string{d.ID})
				}
				f.clk.Advance(22 * time.Second)
			}
			if got != tt.want {
				t.Errorf("highest level = %q, want %q", got, tt.want)
			}
		})
	}
}

// An open WebSocket outlives a ban; the next one is refused before the upgrade.
func TestWebSocketAndBan(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws" {
			apiApp(w, r)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		_, _ = io.Copy(conn, rw) // an echo
	}))
	defer up.Close()
	f := newDetFixture(t, Config{Transport: http.DefaultTransport}, detHost{rateHost: hostA, project: "prj_a", policy: enforce, mod: func(h *agentpb.EdgeHost) { h.Backends[0].Url = up.URL }})
	front := httptest.NewServer(f.srv)
	defer front.Close()
	dial := func() (net.Conn, *bufio.Reader, int) {
		t.Helper()
		c, err := net.Dial("tcp", front.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: %s\r\nX-Forwarded-For: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n", hostA.host, attacker)
		br := bufio.NewReader(c)
		res, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		return c, br, res.StatusCode
	}
	c, br, code := dial()
	defer c.Close()
	if code != 101 {
		t.Fatalf("upgrade = %d", code)
	}
	burst(f, hostA.host, attacker, nil)
	if !banned(f, hostA.host, attacker) {
		t.Fatal("not banned")
	}
	_, _ = io.WriteString(c, "still here\n")
	if s, err := br.ReadString('\n'); err != nil || s != "still here\n" {
		t.Fatalf("the open socket broke: %q %v", s, err)
	}
	c2, _, code := dial()
	defer c2.Close()
	if code != 403 {
		t.Fatalf("a banned client's new socket = %d", code)
	}
}

// Attack Mode's challenge stays what it is for everyone else, and a banned client does not get
// one: solving it must not be a way out.
func TestBanComesBeforeTheChallenge(t *testing.T) {
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce})
	burst(f, hostA.host, attacker, nil)
	f.apply(detHost{rateHost: hostA, project: "prj_a", policy: enforce, mod: func(h *agentpb.EdgeHost) {
		h.AttackModeJson = []byte(`{"enabled":true,"difficulty":14,"ttl_seconds":1800}`)
	}})
	html := map[string]string{"Accept": "text/html"}
	if w := f.send(call{host: hostA.host, client: attacker, path: "/v1/models", hdr: html}); w.Code != 403 || strings.Contains(w.Body.String(), "<script") {
		t.Fatalf("banned client: %d %s", w.Code, w.Body)
	}
	if w := f.send(call{host: hostA.host, client: "198.51.100.9", path: "/v1/models", hdr: html}); w.Code == 200 {
		t.Fatal("attack mode no longer challenges")
	}
}

// ---- costs ----

type nullWriter struct{ h http.Header }

func (w *nullWriter) Header() http.Header         { return w.h }
func (w *nullWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *nullWriter) WriteHeader(int)             {}

func benchRequest(path, client string) *http.Request {
	r := httptest.NewRequest("GET", "http://"+hostA.host+path, nil)
	r.RemoteAddr = "127.0.0.1:40000"
	r.Header.Set("X-Forwarded-For", client)
	return r
}

func benchServer(b *testing.B, on bool) *Server {
	t := &testing.T{}
	f := newDetFixture(t, Config{}, detHost{rateHost: hostA, project: "prj_a", policy: enforce, mod: func(h *agentpb.EdgeHost) {
		if !on {
			h.WafDetectionJson = nil
		}
	}})
	return f.srv
}

// BenchmarkDetectionRequest is a whole request through the edge, with an upstream that answers
// from memory: the difference between off and the others is what detection costs.
func BenchmarkDetectionRequest(b *testing.B) {
	for _, tt := range []struct {
		name, path string
		on         bool
		bans       int
	}{{"off", "/v1/models", false, 0}, {"clean client", "/v1/models", true, 0}, {"clean client, 1000 bans", "/v1/models", true, core.WAFMaxOrgBans}, {"client with errors", "/nope", true, 0}} {
		b.Run(tt.name, func(b *testing.B) {
			s := benchServer(b, tt.on)
			if tt.bans > 0 {
				bans := make([]*agentpb.WAFBan, tt.bans)
				for i := range bans {
					bans[i] = wireBan(fmt.Sprint(i), fmt.Sprintf("11.0.%d.%d", i>>8, i&255), 3600)
				}
				if err := s.SetBans(setBans(0, 1, true, bans...)); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				r := benchRequest(tt.path, "198.51.100.9")
				for pb.Next() {
					s.ServeHTTP(&nullWriter{http.Header{}}, r.Clone(r.Context()))
				}
			})
		})
	}
}

// BenchmarkDetectionFlood scores a new address with every request, on every core.
func BenchmarkDetectionFlood(b *testing.B) {
	s := benchServer(b, true)
	h := s.tab.Load().hosts[hostA.host].detect
	var n atomic.Uint32
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			i := n.Add(1)
			s.detect.score(h, ip(fmt.Sprintf("%d.%d.%d.%d", 11+i>>24&63, i>>16&255, i>>8&255, i&255)), detSignal{kind: detNotFound, route: uint64(i)})
		}
	})
}

func BenchmarkDetectionRefusal(b *testing.B) {
	s := benchServer(b, true)
	if err := s.SetBans(setBans(0, 1, true, wireBan("1", attacker, 3600))); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		r := benchRequest("/v1/models", attacker)
		for pb.Next() {
			s.ServeHTTP(&nullWriter{http.Header{}}, r.Clone(r.Context()))
		}
	})
}

// The whole state at its bound: 32,768 clients over eight environments, each with a full history.
func TestDetectionMemoryAtItsBound(t *testing.T) {
	var hosts []detHost
	for i := range 9 {
		hosts = append(hosts, detHost{rateHost: rateHost{fmt.Sprintf("h%d.example", i), fmt.Sprintf("org_%d", i), fmt.Sprintf("env_%d", i), "svc"}, project: "prj"})
	}
	f := newDetFixture(t, Config{}, hosts...)
	d := f.srv.detect
	heap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	for range 12 {
		for i, h := range hosts {
			hd := f.srv.tab.Load().hosts[h.host].detect
			for c := range 5000 {
				d.score(hd, ip(fmt.Sprintf("11.%d.%d.%d", i, c>>8, c&255)), detSignal{kind: detNotFound, route: uint64(c)})
			}
		}
		f.clk.Advance(5 * time.Minute)
	}
	used := heap() - before
	n := d.tracked()
	t.Logf("%d clients use %.1f MiB, %d bytes each", n, float64(used)/(1<<20), used/uint64(n))
	if n > detMaxRecords || n < detMaxRecords/2 {
		t.Fatalf("%d clients tracked", n)
	}
	if used > 48<<20 {
		t.Fatalf("%d bytes for the detection state", used)
	}
	runtime.KeepAlive(f)
}
