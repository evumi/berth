package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const token = "bcfg_test_secret_token"

type seen struct {
	wait        bool
	ifNoneMatch string
	at          time.Time
}

type failure struct {
	status   int
	header   http.Header
	waitOnly bool
}

// fakeServer implements the Config HTTP contract.
type fakeServer struct {
	*httptest.Server
	mu       sync.Mutex
	doc      map[string]any
	version  int64
	changed  chan struct{} // closed and replaced on each set
	seen     []seen
	failures []failure
}

func newServer(t *testing.T) *fakeServer {
	s := &fakeServer{doc: map[string]any{}, changed: make(chan struct{})}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.Close)
	s.set(map[string]any{"flag": true, "limits": map[string]any{"rpm": 60}})
	return s
}

func (s *fakeServer) etagLocked() string {
	b, _ := json.Marshal(s.doc)
	h := sha256.Sum256(b)
	return `"` + hex.EncodeToString(h[:8]) + `"`
}

func (s *fakeServer) etag() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.etagLocked()
}

func (s *fakeServer) set(doc map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.doc = doc
	s.version++
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *fakeServer) polls() []seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []seen
	for _, x := range s.seen {
		if x.wait {
			out = append(out, x)
		}
	}
	return out
}

func (s *fakeServer) handle(w http.ResponseWriter, r *http.Request) {
	wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	inm := r.Header.Get("If-None-Match")
	s.mu.Lock()
	s.seen = append(s.seen, seen{wait: wait > 0, ifNoneMatch: inm, at: time.Now()})
	if len(s.failures) > 0 && (!s.failures[0].waitOnly || wait > 0) {
		f := s.failures[0]
		s.failures = s.failures[1:]
		s.mu.Unlock()
		for k, v := range f.header {
			w.Header()[k] = v
		}
		w.WriteHeader(f.status)
		w.Write([]byte(`{"error":{"code":"unavailable","message":"down"}}`))
		return
	}
	changed := s.changed
	match := inm != "" && inm == s.etagLocked()
	s.mu.Unlock()

	if r.Header.Get("Authorization") != "Bearer "+token {
		w.WriteHeader(401)
		w.Write([]byte(`{"error":{"code":"unauthorized","message":"bad token"}}`))
		return
	}
	if wait > 0 && match {
		select {
		case <-changed:
		case <-time.After(time.Duration(wait) * time.Second):
		case <-r.Context().Done():
			return
		}
	}
	s.mu.Lock()
	tag, ver := s.etagLocked(), s.version
	b, _ := json.Marshal(s.doc)
	s.mu.Unlock()
	w.Header().Set("ETag", tag)
	w.Header().Set("Berth-Config-Version", strconv.FormatInt(ver, 10))
	if inm == tag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

func newClient(t *testing.T, s *fakeServer, mod func(*Options)) *Client {
	t.Helper()
	o := Options{URL: s.URL, Token: token, Wait: time.Second, MinBackoff: 20 * time.Millisecond, MaxBackoff: 200 * time.Millisecond}
	if mod != nil {
		mod(&o)
	}
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func eventually(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for !cond() {
		if time.Now().After(end) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestReadsAreCached(t *testing.T) {
	s := newServer(t)
	c := newClient(t, s, nil)
	ctx := context.Background()

	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var v bool
			if err := c.Get(ctx, "flag", &v); err != nil || !v {
				t.Errorf("Get = %v, %v", v, err)
			}
		}()
	}
	wg.Wait()
	doc, err := c.All(ctx)
	if err != nil || string(doc["limits"]) != `{"rpm":60}` {
		t.Fatalf("All = %s, %v", doc, err)
	}
	doc["limits"][0] = 'x' // copies: must not touch the cache
	var lim struct{ RPM int }
	if err := c.Get(ctx, "limits", &lim); err != nil || lim.RPM != 60 {
		t.Fatalf("limits = %+v, %v", lim, err)
	}
	if err := c.Get(ctx, "nope", &lim); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing key err = %v", err)
	}
	if c.Version() != 1 || c.Digest() != strings.Trim(s.etag(), `"`) {
		t.Fatalf("version %d digest %q", c.Version(), c.Digest())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, x := range s.seen {
		if !x.wait {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("plain requests = %d, want 1", n)
	}
}

func TestBaseURLForms(t *testing.T) {
	s := newServer(t)
	for _, u := range []string{s.URL + "/", s.URL + "/v1"} {
		c := newClient(t, s, func(o *Options) { o.URL = u; o.NoPoll = true })
		var v bool
		if err := c.Get(context.Background(), "flag", &v); err != nil || !v {
			t.Fatalf("%s: %v %v", u, v, err)
		}
	}
}

func TestLongPoll304KeepsCache(t *testing.T) {
	s := newServer(t)
	c := newClient(t, s, nil)
	calls := 0
	if err := c.Watch(context.Background(), func(Document) { calls++ }); err != nil {
		t.Fatal(err)
	}
	eventually(t, 4*time.Second, func() bool { return len(s.polls()) >= 2 })
	if p := s.polls()[0]; p.ifNoneMatch != s.etag() {
		t.Fatalf("If-None-Match = %q", p.ifNoneMatch)
	}
	if calls != 0 {
		t.Fatalf("watch called %d times on 304", calls)
	}
}

func TestLongPollWakesOnChange(t *testing.T) {
	s := newServer(t)
	c := newClient(t, s, func(o *Options) { o.Wait = 30 * time.Second })
	got := make(chan Document, 1)
	if err := c.Watch(context.Background(), func(d Document) { got <- d }); err != nil {
		t.Fatal(err)
	}
	eventually(t, time.Second, func() bool { return len(s.polls()) == 1 })
	start := time.Now()
	s.set(map[string]any{"flag": false})
	select {
	case d := <-got:
		if string(d["flag"]) != "false" || time.Since(start) > time.Second {
			t.Fatalf("doc %s after %s", d, time.Since(start))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no change notification")
	}
	var v bool
	if err := c.Get(context.Background(), "flag", &v); err != nil || v || c.Version() != 2 {
		t.Fatalf("after change: %v %v v%d", v, err, c.Version())
	}
	if n := len(s.polls()); n > 2 {
		t.Fatalf("%d polls, want at most 2 (one in flight)", n)
	}
}

func TestBackoffAndRecovery(t *testing.T) {
	s := newServer(t)
	var mu sync.Mutex
	var errs []error
	for range 5 {
		s.failures = append(s.failures, failure{status: 503, waitOnly: true})
	}
	c := newClient(t, s, func(o *Options) {
		o.MinBackoff, o.MaxBackoff = 40*time.Millisecond, 120*time.Millisecond
		o.OnError = func(err error) { mu.Lock(); errs = append(errs, err); mu.Unlock() }
	})
	got := make(chan Document, 1)
	c.Watch(context.Background(), func(d Document) { got <- d })
	eventually(t, 3*time.Second, func() bool { return len(s.polls()) >= 6 })
	p := s.polls()
	gaps := make([]time.Duration, 5)
	for i := range gaps {
		gaps[i] = p[i+1].at.Sub(p[i].at)
	}
	// jitter is 50..100% of 40, 80, 120(cap), 120, 120 ms
	if gaps[0] < 15*time.Millisecond || gaps[0] > 80*time.Millisecond || gaps[2] < 55*time.Millisecond {
		t.Fatalf("gaps %v", gaps)
	}
	for _, g := range gaps {
		if g > 250*time.Millisecond {
			t.Fatalf("gap %v above cap", g)
		}
	}
	mu.Lock()
	if len(errs) != 5 || !errors.Is(errs[0], ErrUnavailable) {
		t.Fatalf("errors %v", errs)
	}
	mu.Unlock()
	s.set(map[string]any{"flag": "back"})
	select {
	case <-got:
	case <-time.After(3 * time.Second):
		t.Fatal("did not recover")
	}
}

func TestRetryAfter(t *testing.T) {
	s := newServer(t)
	s.failures = []failure{{status: 429, header: http.Header{"Retry-After": {"1"}}, waitOnly: true}}
	var mu sync.Mutex
	var first error
	c := newClient(t, s, func(o *Options) {
		o.OnError = func(err error) { mu.Lock(); first = err; mu.Unlock() }
	})
	var v bool
	c.Get(context.Background(), "flag", &v)
	eventually(t, 4*time.Second, func() bool { return len(s.polls()) >= 2 })
	p := s.polls()
	if d := p[1].at.Sub(p[0].at); d < 950*time.Millisecond {
		t.Fatalf("retried after %v", d)
	}
	mu.Lock()
	defer mu.Unlock()
	var e *Error
	if !errors.As(first, &e) || e.Code != "rate_limited" || e.RetryAfter != time.Second {
		t.Fatalf("error %#v", first)
	}
}

func TestUnauthorized(t *testing.T) {
	s := newServer(t)
	secret := "bcfg_wrong_secret_value"
	c := newClient(t, s, func(o *Options) { o.Token = secret; o.Fallback = map[string]any{"flag": "local"} })
	var v any
	err := c.Get(context.Background(), "flag", &v)
	var e *Error
	if !errors.As(err, &e) || e.Code != "unauthorized" || e.Status != 401 {
		t.Fatalf("err = %v (401 must not fall back)", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatal("error leaks the token")
	}
}

func TestFirstLoadRetried(t *testing.T) {
	s := newServer(t)
	s.failures = []failure{{status: 503}}
	c := newClient(t, s, nil)
	var v bool
	if err := c.Get(context.Background(), "flag", &v); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("first err = %v", err)
	}
	if err := c.Get(context.Background(), "flag", &v); err != nil || !v {
		t.Fatalf("retry = %v %v", v, err)
	}
}

func TestMissingEnv(t *testing.T) {
	t.Setenv("BERTH_CONFIG_URL", "")
	t.Setenv("BERTH_CONFIG_TOKEN", "")
	if _, err := New(Options{}); !errors.Is(err, ErrMissingEnv) {
		t.Fatalf("err = %v", err)
	}
}

func TestEnvDefaults(t *testing.T) {
	s := newServer(t)
	t.Setenv("BERTH_CONFIG_URL", s.URL)
	t.Setenv("BERTH_CONFIG_TOKEN", token)
	c, err := New(Options{NoPoll: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var v bool
	if err := c.Get(context.Background(), "flag", &v); err != nil || !v {
		t.Fatalf("%v %v", v, err)
	}
}

func TestFallbackFile(t *testing.T) {
	t.Setenv("BERTH_CONFIG_URL", "")
	t.Setenv("BERTH_CONFIG_TOKEN", "")
	f := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(f, []byte(`{"flag":"local"}`), 0o600)
	c, err := New(Options{FallbackFile: f})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var v string
	if err := c.Get(context.Background(), "flag", &v); err != nil || v != "local" || c.Version() != 0 || c.Digest() != "" {
		t.Fatalf("%q %v", v, err)
	}

	bad, _ := New(Options{FallbackFile: f + ".missing"})
	defer bad.Close()
	if err := bad.Get(context.Background(), "flag", &v); err == nil || err.(*Error).Code != "fallback" {
		t.Fatalf("missing file err = %v", err)
	}
}

func TestFallbackWhenUnreachableThenRecovers(t *testing.T) {
	s := newServer(t)
	s.failures = []failure{{status: 503}}
	c := newClient(t, s, func(o *Options) { o.Fallback = map[string]any{"flag": "local"} })
	got := make(chan Document, 1)
	if err := c.Watch(context.Background(), func(d Document) { got <- d }); err != nil {
		t.Fatal(err)
	}
	var v any
	c.Get(context.Background(), "flag", &v)
	if v != "local" {
		t.Fatalf("v = %v", v)
	}
	select {
	case d := <-got:
		if string(d["flag"]) != "true" {
			t.Fatalf("recovered doc %s", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("did not recover from fallback")
	}
	if p := s.polls()[0]; p.ifNoneMatch != "" {
		t.Fatalf("first poll after fallback sent If-None-Match %q", p.ifNoneMatch)
	}
}

func TestWatchStopsWithContext(t *testing.T) {
	s := newServer(t)
	c := newClient(t, s, func(o *Options) { o.Wait = 30 * time.Second })
	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	a, b := 0, make(chan struct{}, 1)
	c.Watch(ctx, func(Document) { mu.Lock(); a++; mu.Unlock() })
	c.Watch(context.Background(), func(Document) { b <- struct{}{} })
	cancel()
	eventually(t, time.Second, func() bool { return len(s.polls()) == 1 })
	s.set(map[string]any{"v": 1})
	<-b
	mu.Lock()
	defer mu.Unlock()
	if a != 0 {
		t.Fatal("cancelled watcher was called")
	}
}

func TestWatchPanicIsReported(t *testing.T) {
	s := newServer(t)
	errs := make(chan error, 1)
	c := newClient(t, s, func(o *Options) { o.Wait = 30 * time.Second; o.OnError = func(e error) { errs <- e } })
	ok := make(chan struct{}, 1)
	c.Watch(context.Background(), func(Document) { panic("boom") })
	c.Watch(context.Background(), func(Document) { ok <- struct{}{} })
	eventually(t, time.Second, func() bool { return len(s.polls()) == 1 })
	s.set(map[string]any{"v": 1})
	<-ok
	if e := <-errs; e.(*Error).Code != "watcher" {
		t.Fatalf("err = %v", e)
	}
}

func TestCloseStopsPolling(t *testing.T) {
	s := newServer(t)
	c := newClient(t, s, func(o *Options) { o.Wait = 30 * time.Second })
	var v bool
	c.Get(context.Background(), "flag", &v)
	eventually(t, time.Second, func() bool { return len(s.polls()) == 1 })
	done := make(chan struct{})
	go func() { c.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not abort the in-flight poll")
	}
	s.set(map[string]any{"flag": false})
	time.Sleep(100 * time.Millisecond)
	if n := len(s.polls()); n != 1 {
		t.Fatalf("%d polls after close", n)
	}
	if err := c.Get(context.Background(), "flag", &v); err != nil || !v {
		t.Fatalf("cached read after close: %v %v", v, err)
	}
}
