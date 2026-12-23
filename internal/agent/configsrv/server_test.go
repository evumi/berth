package configsrv

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
)

type fakeDocker struct {
	mu   sync.Mutex
	nets map[string]Net
}

func (f *fakeDocker) EnvNetworks(ctx context.Context) ([]Net, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Net
	for _, n := range f.nets {
		out = append(out, n)
	}
	return out, nil
}

func (f *fakeDocker) EnvNetwork(ctx context.Context, name string) (Net, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.nets[name]
	return n, ok, nil
}

// macOS only configures one IPv4 loopback address by default. Use the
// IPv6 loopback for the second bridge there, keeping real listeners for both.
func twoBridges(t *testing.T, envA, envB string) (*fakeDocker, string, string) {
	t.Helper()
	a, b := "127.0.0.1", "127.0.0.2"
	ln, err := net.Listen("tcp4", b+":0")
	if errors.Is(err, syscall.EADDRNOTAVAIL) {
		b = "::1"
	} else if err != nil {
		t.Fatal(err)
	} else {
		ln.Close()
	}
	d := &fakeDocker{nets: map[string]Net{
		"berth-" + envA: {Name: "berth-" + envA, Gateways: []netip.Addr{netip.MustParseAddr(a)}},
		"berth-" + envB: {Name: "berth-" + envB, Gateways: []netip.Addr{netip.MustParseAddr(b)}},
	}}
	return d, a, b
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func envCfg(env, doc string, v int64, tokens ...*agentpb.ConfigTokenHash) *agentpb.EnvConfig {
	b, _ := configdoc.Canonical([]byte(doc), "d")
	return &agentpb.EnvConfig{OrgId: "org_" + env, ProjectId: "prj", EnvId: env, Network: "berth-" + env, Version: v,
		Digest: configdoc.Digest(b), Document: b, Tokens: tokens}
}

func th(tok string, exp time.Time) *agentpb.ConfigTokenHash {
	h := &agentpb.ConfigTokenHash{Sha256: configdoc.HashToken(tok)}
	if !exp.IsZero() {
		h.ExpiresUnix = exp.Unix()
	}
	return h
}

// Two environments on two "bridges" (loopback aliases stand in for the gateways). Requests are
// answered for the environment whose gateway they arrived on, with that environment's token.
func TestServerIsolation(t *testing.T) {
	ctx := context.Background()
	port := freePort(t)
	d, gwA, gwB := twoBridges(t, "enva", "envb")
	refreshed := 0
	now := time.Now()
	s := New(Config{Port: port, Docker: d, OnListen: func(context.Context) error { refreshed++; return nil },
		Now: func() time.Time { return now }})
	defer s.Close()
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if refreshed != 1 {
		t.Fatalf("isolation refreshed %d times", refreshed)
	}
	if u := s.URL("berth-enva"); u != "http://"+net.JoinHostPort(gwA, strconv.Itoa(port)) {
		t.Fatalf("url %s", u)
	}
	ta, _ := configdoc.NewToken()
	tb, _ := configdoc.NewToken()
	old, _ := configdoc.NewToken()
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{
		envCfg("enva", `{"who":"a"}`, 3, th(ta, time.Time{}), th(old, now.Add(10*time.Minute))),
		envCfg("envb", `{"who":"b"}`, 1, th(tb, time.Time{})),
	}}))

	get := func(gw, tok, path string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", "http://"+net.JoinHostPort(gw, strconv.Itoa(port))+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if c, b := get(gwA, ta, "/v1/config"); c != 200 || b != `{"who":"a"}` {
		t.Fatalf("A: %d %s", c, b)
	}
	if c, b := get(gwB, tb, "/v1/config/who"); c != 200 || b != `"b"` {
		t.Fatalf("B: %d %s", c, b)
	}
	// B's token on A's bridge (spoofing another environment) and A's token on B's: refused
	if c, _ := get(gwA, tb, "/v1/config"); c != 401 {
		t.Fatalf("B's token on A's gateway: %d", c)
	}
	if c, _ := get(gwB, ta, "/v1/config"); c != 401 {
		t.Fatalf("A's token on B's gateway: %d", c)
	}
	// the rotated token works until it expires
	if c, _ := get(gwA, old, "/v1/config"); c != 200 {
		t.Fatalf("previous token in its grace period: %d", c)
	}
	now = now.Add(11 * time.Minute)
	if c, _ := get(gwA, old, "/v1/config"); c != 401 {
		t.Fatalf("previous token after expiry: %d", c)
	}
	if c, _ := get(gwA, ta, "/v1/config"); c != 200 {
		t.Fatalf("current token: %d", c)
	}

	// a full sync without B drops it: B's apps get 503 (nothing cached), A keeps working
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, KeepEnvIds: []string{"enva"}}))
	if got := s.Cached(); len(got) != 1 || got[0] != "enva" {
		t.Fatalf("cached after prune: %v", got)
	}
	if c, _ := get(gwB, tb, "/v1/config"); c != 503 {
		t.Fatalf("pruned env: %d", c)
	}
	if c, _ := get(gwA, ta, "/v1/config"); c != 200 {
		t.Fatalf("kept env: %d", c)
	}

	// invalid pushes are refused whole
	bad := envCfg("enva", `{"who":"x"}`, 4, th(ta, time.Time{}))
	bad.Digest = "00"
	if err := s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{envCfg("envb", `{}`, 1), bad}}); err == nil {
		t.Fatal("bad digest accepted")
	}
	wrongNet := envCfg("enva", `{}`, 4)
	wrongNet.Network = "berth-envb"
	if err := s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{wrongNet}}); err == nil {
		t.Fatal("an entry claiming another environment's network accepted")
	}
	if got := s.Cached(); len(got) != 1 {
		t.Fatalf("a refused push changed the cache: %v", got)
	}

	// the network goes away: its listener closes
	d.mu.Lock()
	delete(d.nets, "berth-envb")
	d.mu.Unlock()
	must(t, s.Reconcile(ctx))
	if _, err := net.DialTimeout("tcp", net.JoinHostPort(gwB, strconv.Itoa(port)), time.Second); err == nil {
		t.Fatal("listener of a removed network still open")
	}
	if !s.Status().GetRunning() || s.Status().GetPort() != int32(port) {
		t.Fatalf("status %+v", s.Status())
	}
}

// Long polls wake on a push; the cache keeps serving with no panel at all (reads never call
// out).
func TestServerLongPollAndOffline(t *testing.T) {
	ctx := context.Background()
	port := freePort(t)
	d := &fakeDocker{nets: map[string]Net{"berth-enva": {Name: "berth-enva", Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}}
	s := New(Config{Port: port, Docker: d})
	defer s.Close()
	tok, _ := configdoc.NewToken()
	// the push arrives before any listener: Apply opens it for an existing network
	must(t, s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{envCfg("enva", `{"v":1}`, 1, th(tok, time.Time{}))}}))
	base := "http://127.0.0.1:" + strconv.Itoa(port) + "/v1/config"
	etag := `"` + configdoc.Digest([]byte(`{"v":1}`)) + `"`
	type result struct {
		code int
		at   time.Time
	}
	done := make(chan result, 1)
	go func() {
		req, _ := http.NewRequest("GET", base+"?wait=20", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("If-None-Match", etag)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- result{}
			return
		}
		res.Body.Close()
		done <- result{res.StatusCode, time.Now()}
	}()
	time.Sleep(200 * time.Millisecond)
	pushed := time.Now()
	must(t, s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{envCfg("enva", `{"v":2}`, 2, th(tok, time.Time{}))}}))
	select {
	case r := <-done:
		if r.code != 200 || r.at.Sub(pushed) > 500*time.Millisecond {
			t.Fatalf("long poll: %d after %v", r.code, r.at.Sub(pushed))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("long poll not woken")
	}
	// many reads with nothing else around
	for i := range 50 {
		req, _ := http.NewRequest("GET", base, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("read %d: %v", i, err)
		}
		res.Body.Close()
	}
}

func TestServerOff(t *testing.T) {
	s := New(Config{Port: -1, Docker: &fakeDocker{}})
	if s.Network(context.Background(), "berth-x") != "" || s.Status().GetRunning() {
		t.Fatal("a disabled server listens")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
