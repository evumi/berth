package edge

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

// stalledGet requests path, reads read bytes of the answer and then stops reading.
func (f *fixture) stalledGet(path string, read int64) net.Conn {
	f.t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { c.Close() })
	_ = c.(*net.TCPConn).SetReadBuffer(128 << 10)
	_, _ = io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
	if _, err := io.CopyN(io.Discard, c, read); err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (s *cacheStore) transferBytes() int64 {
	return s.transfersAtomic.Load()
}

func (f *fixture) waitNoTransfers() {
	f.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); f.edge.cache.st.transferBytes() != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			f.t.Fatalf("%d bytes still reserved", f.edge.cache.st.transferBytes())
		}
	}
}

// A background revalidation whose body breaks off used to replace the entry with the part that
// arrived.
func TestCacheBrokenRevalidationKeepsTheEntry(t *testing.T) {
	for _, declared := range []bool{true, false} {
		t.Run("content-length="+strconv.FormatBool(declared), func(t *testing.T) {
			app := publicApp("public, max-age=1, stale-while-revalidate=60")
			f := cacheFixture(t, app, nil)
			f.get("/s", nil)
			f.advance(2 * time.Second)
			app.mu.Lock()
			app.hook = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Cache-Control", "public, max-age=3600")
				if declared {
					w.Header().Set("Content-Length", "1000")
				}
				_, _ = io.WriteString(w, "half")
				_ = http.NewResponseController(w).Flush()
				panic(http.ErrAbortHandler)
			}
			app.mu.Unlock()
			f.get("/s", nil)
			r, body := f.get("/s", nil)
			if body != "hello" || r.Header.Get(CacheHeader) != cacheStale || app.count.Load() < 2 {
				t.Fatalf("after a broken revalidation: %s %q origin=%d", r.Header.Get(CacheHeader), body, app.count.Load())
			}
			f.waitNoTransfers()
		})
	}
}

// The first client of a miss used to set the pace for everybody waiting for the entry.
func TestCacheStalledLeaderDoesNotHoldFollowers(t *testing.T) {
	app := publicApp("public, max-age=60")
	app.body = strings.Repeat("x", 7<<20)
	f := cacheFixture(t, app, nil)
	stalled := f.stalledGet("/big", 1<<10)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.url+"/big", nil)
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("a request behind a stalled leader: %v", err)
	}
	defer resp.Body.Close()
	if body, err := io.ReadAll(resp.Body); err != nil || string(body) != app.body {
		t.Fatalf("follower got %d bytes, err %v", len(body), err)
	}
	if n := app.count.Load(); n != 1 {
		t.Fatalf("origin asked %d times, want 1", n)
	}
	// The leader still gets the rest when it reads on, or gives everything back when it leaves.
	stalled.Close()
	f.waitNoTransfers()
}

// The same when the response turns out not to be stored (here: purged while it was fetched).
func TestCacheStalledLeaderOfAnUnstoredResponse(t *testing.T) {
	app := publicApp("public, max-age=60")
	app.body = strings.Repeat("x", 7<<20)
	release := make(chan struct{})
	app.hook = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("Content-Length", strconv.Itoa(len(app.body)))
		_, _ = io.WriteString(w, app.body[:1<<20])
		_ = http.NewResponseController(w).Flush()
		<-release
		_, _ = io.WriteString(w, app.body[1<<20:])
	}
	f := cacheFixture(t, app, nil)
	stalled := f.stalledGet("/big", 1<<10)
	c := f.edge.cache
	c.fmu.Lock()
	for m := range c.fetches {
		m.purged = true // the flight stays joinable, as for a follower that came before the purge
	}
	c.fmu.Unlock()
	close(release)
	f.settle()
	stalled.Close()
	f.waitNoTransfers()
}

// A slow leader that reads on gets every byte.
func TestCacheSlowLeaderGetsTheWholeBody(t *testing.T) {
	app := publicApp("public, max-age=60")
	app.body = strings.Repeat("0123456789abcdef", 6<<16)
	f := cacheFixture(t, app, nil)
	resp := f.do("GET", "/big", nil, nil)
	f.settle() // stored before the client has read the body
	if body := readAll(t, resp.Body); body != app.body {
		t.Fatalf("leader got %d bytes, want %d", len(body), len(app.body))
	}
	f.waitNoTransfers()
}

// Response buffers count against the cache's memory: past half of it responses are proxied
// without being stored, whole.
func TestCacheTransferBudget(t *testing.T) {
	app := publicApp("public, max-age=60")
	app.body = strings.Repeat("x", 8<<20-1)
	f := cacheFixture(t, app, nil)
	f.reapply(nil, func(ae *agentpb.ApplyEdge) {
		ae.Cache = &agentpb.EdgeCacheConfig{Enabled: true, MemoryMb: 32, DiskMb: 256, MaxObjectMb: 8}
	})
	var conns []net.Conn
	for i := range 12 {
		conns = append(conns, f.stalledGet("/big?x="+strconv.Itoa(i), 1<<20))
		if n := f.edge.cache.st.transferBytes(); n > 16<<20 {
			t.Fatalf("%d bytes reserved, over half of memory_mb", n)
		}
	}
	if _, body := f.do2("/other"); body != app.body {
		t.Fatalf("response beyond the budget: %d bytes", len(body))
	}
	for _, c := range conns {
		c.Close()
	}
	f.waitNoTransfers()
}

func (f *fixture) do2(path string) (*http.Response, string) {
	f.t.Helper()
	resp := f.do("GET", path, nil, nil)
	return resp, readAll(f.t, resp.Body)
}

func TestReserveTransfer(t *testing.T) {
	s := newCacheStore("", nil)
	s.configure(100, cacheDiskDefault, cacheMaxObjectDefault)
	if !s.reserveTransfer(0, 80) || !s.reserveTransfer(80, 40) {
		t.Fatal("a single buffer may exceed the budget")
	}
	if s.reserveTransfer(0, 1) {
		t.Fatal("a second buffer was admitted over the budget")
	}
	s.releaseTransfer(120)
	if !s.reserveTransfer(0, 25) || !s.reserveTransfer(0, 25) || s.reserveTransfer(25, 1) {
		t.Fatal("two buffers share half of the limit")
	}
}

// A response requested before a purge must not be stored after it, nor answer later requests.
func TestCachePurgeCoversFetchesInFlight(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		purged       bool
	}{{"host", "", true}, {"prefix", "/p", true}, {"other prefix", "/q", false}} {
		t.Run(tc.name, func(t *testing.T) {
			app := publicApp("public, max-age=3600")
			entered, release := make(chan struct{}), make(chan struct{})
			app.hook = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Cache-Control", "public, max-age=3600")
				if app.count.Load() == 1 {
					close(entered)
					<-release
					_, _ = io.WriteString(w, "old")
					return
				}
				_, _ = io.WriteString(w, "new")
			}
			f := cacheFixture(t, app, nil)
			done := make(chan struct{})
			go func() {
				defer close(done)
				resp := f.do("GET", "/p", nil, nil)
				_, _ = io.Copy(io.Discard, resp.Body)
			}()
			<-entered
			f.reapply(nil, func(ae *agentpb.ApplyEdge) {
				ae.Purge = []*agentpb.EdgePurge{{Id: "p1", Host: host, Prefix: tc.prefix}}
			})
			if tc.purged {
				// Does not wait for the old fetch.
				if _, body := f.do2("/p"); body != "new" {
					t.Fatalf("while the old fetch runs: %q", body)
				}
			}
			close(release)
			<-done
			f.settle()
			want := "old"
			if tc.purged {
				want = "new"
			}
			if _, body := f.get("/p", nil); body != want {
				t.Fatalf("after the purge: %q, want %q", body, want)
			}
		})
	}
}

func TestCacheKeyKeepsRepeatedPairOrder(t *testing.T) {
	key := func(q string) string { return cacheKey("h", "d", "GET", "/p", q) }
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"sort=name&sort=date", "sort=date&sort=name", false},
		{"a=1&%61=2", "%61=2&a=1", false},
		{"sort=name&sort=date&a=1", "a=1&sort=name&sort=date", true},
		{"b=2&a=1", "a=1&b=2", true},
	} {
		if same := key(tc.a) == key(tc.b); same != tc.same {
			t.Errorf("%q and %q: same key %v, want %v", tc.a, tc.b, same, tc.same)
		}
	}
}

// headerWAF blocks responses that carry X-Leak.
type headerWAF struct{}

func (headerWAF) Configure(context.Context, []core.WAFProfile) error { return nil }
func (headerWAF) Event(core.WAFEvent)                                {}
func (headerWAF) Release(context.Context, wafwire.Release)           {}
func (headerWAF) Inspect(context.Context, wafwire.Request) (wafwire.Verdict, error) {
	return wafwire.Verdict{Action: "allow"}, nil
}
func (headerWAF) InspectResponse(_ context.Context, r wafwire.Response) (wafwire.Verdict, error) {
	if r.Headers.Get("X-Leak") != "" {
		return wafwire.Verdict{Action: "block"}, nil
	}
	return wafwire.Verdict{Action: "allow"}, nil
}

// A background revalidation has no WAF transaction, so it stored responses the WAF would have
// blocked. Hosts with response inspection revalidate in the foreground; only one request waits.
func TestCacheRevalidationPassesTheWAFResponsePhase(t *testing.T) {
	p, s := core.DefaultWAFPlatform(), core.DefaultWAFSettings()
	p.Enabled, s.Production.Enabled, s.Production.ResponseHeaders = true, true, true
	profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
	profile.FailClosed, profile.Block = true, true
	raw, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	app := publicApp("public, max-age=1, stale-while-revalidate=60")
	dir := filepath.Join(t.TempDir(), "edge-cache")
	f := newFixtureCfg(t, app, func(h *agentpb.EdgeHost) {
		h.Protected, h.Toolbar = false, false
		h.Deployment.DeploymentId = "dep_1"
		h.WafProfileJson = raw
	}, func(c *Config) { c.CacheDir, c.WAF = dir, headerWAF{} })
	f.get("/s", nil)
	f.advance(2 * time.Second)

	entered, release := make(chan struct{}), make(chan struct{})
	app.mu.Lock()
	app.hook = func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("X-Leak", "1")
		_, _ = io.WriteString(w, "secret")
	}
	app.mu.Unlock()
	leader := make(chan int)
	go func() {
		resp := f.do("GET", "/s", nil, nil)
		leader <- resp.StatusCode
	}()
	<-entered
	if r, body := f.do2("/s"); body != "hello" || r.Header.Get(CacheHeader) != cacheStale {
		t.Errorf("while revalidating: %s %q", r.Header.Get(CacheHeader), body)
	}
	close(release)
	if code := <-leader; code != http.StatusForbidden {
		t.Fatalf("blocked revalidation answered %d, want 403", code)
	}
	f.settle()
	if n := f.edge.cache.st.stats(); n.memEntries+n.diskEntries != 0 {
		t.Fatalf("%d entries left after a blocked response", n.memEntries+n.diskEntries)
	}
}
