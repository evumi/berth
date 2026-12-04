package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/cron"
	"github.com/evumi/berth/internal/panel/d2"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/otel"
	"github.com/evumi/berth/internal/panel/otelstore"
	quotapkg "github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/sandboxes"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/panel/uptime"
	"github.com/evumi/berth/internal/testutil/dbtemplate"
)

func init() {
	auth.DefaultParams = auth.Params{Memory: 1024, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}
}

type fakeDeploys struct {
	mu    sync.Mutex
	kicks int
	subs  map[string]chan core.DeployUpdate
}

func (f *fakeDeploys) Kick() { f.mu.Lock(); f.kicks++; f.mu.Unlock() }

func (f *fakeDeploys) Subscribe(orgID, depID string) (<-chan core.DeployUpdate, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.subs == nil {
		f.subs = map[string]chan core.DeployUpdate{}
	}
	ch := make(chan core.DeployUpdate, 16)
	f.subs[orgID+"/"+depID] = ch
	return ch, func() {}
}

func (f *fakeDeploys) sub(t *testing.T, orgID, depID string) chan core.DeployUpdate {
	t.Helper()
	for range 200 {
		f.mu.Lock()
		ch := f.subs[orgID+"/"+depID]
		f.mu.Unlock()
		if ch != nil {
			return ch
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no subscription")
	return nil
}

func (f *fakeDeploys) kickCount() int { f.mu.Lock(); defer f.mu.Unlock(); return f.kicks }

type fakeLogs struct {
	mu   sync.Mutex
	last core.LogOptions
}

func (f *fakeLogs) ServiceLogs(ctx context.Context, orgID, serviceID, envID string, opts core.LogOptions) (<-chan core.LogLine, error) {
	f.mu.Lock()
	f.last = opts
	f.mu.Unlock()
	ch := make(chan core.LogLine, 4)
	ch <- core.LogLine{InstanceID: "ins_1", Line: "hello from " + serviceID}
	ch <- core.LogLine{InstanceID: "ins_1", Stderr: true, Line: "second"}
	if !opts.Follow {
		close(ch)
		return ch, nil
	}
	go func() { <-ctx.Done(); close(ch) }()
	return ch, nil
}

type fakeStopper struct {
	mu      sync.Mutex
	stopped []string
}

func (f *fakeStopper) StopService(_ context.Context, orgID, serviceID string) error {
	f.mu.Lock()
	f.stopped = append(f.stopped, orgID+"/"+serviceID)
	f.mu.Unlock()
	return nil
}

type fakeRoutes struct {
	mu  sync.Mutex
	n   int
	err error // what RefreshRoutes answers
}

func (f *fakeRoutes) RefreshRoutes(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	return f.err
}
func (f *fakeRoutes) DomainsChanged() {}

// recorder keeps every response body so tests can assert a secret never left the server.
type recorder struct {
	mu     sync.Mutex
	bodies bytes.Buffer
}

type teeWriter struct {
	http.ResponseWriter
	rec *recorder
}

func (t *teeWriter) Write(b []byte) (int, error) {
	t.rec.mu.Lock()
	t.rec.bodies.Write(b)
	t.rec.mu.Unlock()
	return t.ResponseWriter.Write(b)
}

func (t *teeWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

func (t *teeWriter) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *recorder) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		h.ServeHTTP(&teeWriter{ResponseWriter: w, rec: r}, req)
	})
}

func (r *recorder) contains(s string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return bytes.Contains(r.bodies.Bytes(), []byte(s))
}

type harness struct {
	t       *testing.T
	db      *sqlite.DB
	dbPath  string
	srv     *httptest.Server
	s       *server
	deploys *fakeDeploys
	logs    *fakeLogs
	stopper *fakeStopper
	routes  *fakeRoutes
	rec     *recorder
	box     *secrets.Box
}

type harnessOpt func(*Deps)

var harnessSchema dbtemplate.Template

func newHarness(t *testing.T, opts ...harnessOpt) *harness {
	t.Helper()
	path := harnessSchema.Clone(t, func(path string) error {
		db, err := sqlite.Open(path)
		if err != nil {
			return err
		}
		return db.Close()
	})
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	kek := make([]byte, 32)
	rand.Read(kek)
	box, err := secrets.New(kek, db.System())
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, db: db, dbPath: path, deploys: &fakeDeploys{}, logs: &fakeLogs{}, stopper: &fakeStopper{}, routes: &fakeRoutes{}, rec: &recorder{}, box: box}
	d := Deps{Store: db, Secrets: box, Deploys: h.deploys, Logs: h.logs, Stopper: h.stopper, Routes: h.routes, Certs: h.routes,
		// Most API tests exercise tenant behavior without enrolling nodes. Capacity tests
		// clear these explicit panel defaults and seed their own worker inventory.
		DefaultQuotas: quotapkg.Builtin, BaseDomain: "berth.test", Cron: &cron.Manager{Store: db, Box: box}}
	otelTS, err := otelstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otelTS.Close() })
	otelMgr := otel.New(otel.Config{Store: db, Telemetry: otelTS, Box: box, DataDir: t.TempDir()})
	capMgr := &capabilities.Manager{
		Store: db,
		Box:   box,
		OTelAvailable: func(ctx context.Context) bool {
			st, err := otelMgr.Settings(ctx)
			return err == nil && st.Enabled
		},
	}
	d.Capabilities, d.Queues = capMgr, capMgr
	d.OTel = otelMgr
	d.D2 = &d2.Manager{Store: db, Databases: &databases.Manager{Store: db, Secrets: box}}
	d.Alerts = alerts.New(alerts.Config{Store: db})
	d.Uptime = uptime.New(uptime.Config{Store: db, Lookup: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil // never the network in tests
	}})
	d.Sandboxes = sandboxes.New(sandboxes.Config{
		Store:      db,
		Secrets:    box,
		Routes:     h.routes,
		Certs:      h.routes,
		BaseDomain: d.BaseDomain,
		PublicIP:   "127.0.0.1",
	})
	for _, o := range opts {
		o(&d)
	}
	h.s = newServer(d)
	h.s.heartbeat = 50 * time.Millisecond
	// Hijacked (WebSocket) requests outlive srv.Close, and a terminal handler that is still ending
	// its session writes to the store. Wait for every handler before closing the database, or the
	// temp dir is removed while SQLite recreates its -wal file.
	var inflight sync.WaitGroup
	routes := h.rec.wrap(h.s.routes())
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inflight.Add(1)
		defer inflight.Done()
		routes.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		h.srv.Close()
		done := make(chan struct{})
		go func() { inflight.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Log("handlers still running 10s after the server closed")
		}
		db.Close()
	})
	return h
}

type client struct {
	h      *harness
	hc     *http.Client
	noCSRF bool
	// bearer, when set, is sent as an OAuth access token.
	bearer string
}

func (h *harness) client() *client {
	jar, _ := cookiejar.New(nil)
	return &client{h: h, hc: &http.Client{Jar: jar, Timeout: 10 * time.Second}}
}

func (c *client) csrf() string {
	u, _ := url.Parse(c.h.srv.URL)
	for _, ck := range c.hc.Jar.Cookies(u) {
		if ck.Name == auth.CSRFCookie {
			return ck.Value
		}
	}
	return ""
}

type resp struct {
	status int
	body   []byte
	header http.Header
}

func (r resp) json(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("decode %q: %v", r.body, err)
	}
}

func (r resp) errCode() string {
	var e errorBody
	_ = json.Unmarshal(r.body, &e)
	return e.Error.Code
}

func (c *client) do(method, path string, body any) resp {
	c.h.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	case []byte:
		rd = bytes.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		rd = bytes.NewReader(j)
	}
	req, err := http.NewRequest(method, c.h.srv.URL+"/api/v1"+path, rd)
	if err != nil {
		c.h.t.Fatal(err)
	}
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	if !c.noCSRF {
		if v := c.csrf(); v != "" {
			req.Header.Set(auth.CSRFHeader, v)
		}
	}
	res, err := c.hc.Do(req)
	if err != nil {
		c.h.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{status: res.StatusCode, body: b, header: res.Header}
}

func (c *client) must(status int, method, path string, body any, out any) resp {
	c.h.t.Helper()
	r := c.do(method, path, body)
	if r.status != status {
		c.h.t.Fatalf("%s %s: status %d, want %d: %s", method, path, r.status, status, r.body)
	}
	if out != nil {
		r.json(c.h.t, out)
	}
	return r
}

// sse opens an SSE stream and returns a reader of (event, data) pairs.
func (c *client) sse(path string) (*http.Response, <-chan [2]string) {
	c.h.t.Helper()
	req, _ := http.NewRequest("GET", c.h.srv.URL+"/api/v1"+path, nil)
	res, err := (&http.Client{Jar: c.hc.Jar}).Do(req)
	if err != nil {
		c.h.t.Fatal(err)
	}
	out := make(chan [2]string, 64)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(res.Body)
		var ev, data string
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				ev = line[7:]
			case strings.HasPrefix(line, "data: "):
				data = line[6:]
			case strings.HasPrefix(line, ": "):
				out <- [2]string{"comment", line[2:]}
			case line == "" && ev != "":
				out <- [2]string{ev, data}
				ev, data = "", ""
			}
		}
	}()
	return res, out
}

func next(t *testing.T, ch <-chan [2]string, skipComments bool) [2]string {
	t.Helper()
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				return [2]string{"closed", ""}
			}
			if skipComments && e[0] == "comment" {
				continue
			}
			return e
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for SSE event")
		}
	}
}

// createUser makes a user directly in the store (there is no sign-up endpoint).
func (h *harness) createUser(email, password string) *core.User {
	h.t.Helper()
	hash, _ := auth.HashPassword(password)
	u := &core.User{Email: email, Name: email, PasswordHash: hash}
	if err := h.db.System().CreateUser(context.Background(), u); err != nil {
		h.t.Fatal(err)
	}
	return u
}

func (h *harness) login(email, password string) *client {
	h.t.Helper()
	c := h.client()
	c.must(200, "POST", "/auth/login", map[string]string{"email": email, "password": password}, nil)
	return c
}

// rawDB returns the database files' bytes (main + WAL) for plaintext checks.
func (h *harness) rawDB() []byte {
	var all []byte
	for _, p := range []string{h.dbPath, h.dbPath + "-wal"} {
		b, _ := os.ReadFile(p)
		all = append(all, b...)
	}
	return all
}

func mustURL(s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		panic(err)
	}
	return u
}
