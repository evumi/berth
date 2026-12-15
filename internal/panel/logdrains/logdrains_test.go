package logdrains

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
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

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/runtimelogs"
	"github.com/evumi/berth/internal/panel/store"
)

// fakeBox "seals" by prefixing the AAD, so opening with another org or id fails.
type fakeBox struct{}

func (fakeBox) SealOrgSecret(_ context.Context, org, purpose, id string, v []byte) ([]byte, []byte, error) {
	return append([]byte(org+"|"+purpose+"|"+id+"|"), v...), []byte("n"), nil
}

func (fakeBox) OpenOrgSecret(_ context.Context, org, purpose, id string, c, _ []byte) ([]byte, error) {
	p := []byte(org + "|" + purpose + "|" + id + "|")
	if !bytes.HasPrefix(c, p) {
		return nil, errors.New("aad mismatch")
	}
	return c[len(p):], nil
}

type env struct {
	st      *memstore.Store
	org     string
	project string
	envID   string
	svc     *core.Service
}

func newEnv(t *testing.T, st *memstore.Store, org string) *env {
	t.Helper()
	ctx := context.Background()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: org, Slug: org, Name: org}, "usr_"+org, nil); err != nil {
		t.Fatal(err)
	}
	os := st.Org(org)
	p := &core.Project{ID: "prj_" + org, Slug: "shop", Name: "Shop"}
	e, err := os.CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "svc_" + org, ProjectID: p.ID, Slug: "api", Name: "api", Source: core.Source{Type: core.SourceImage, Image: "x"}}
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateDeployment(ctx, &core.Deployment{ID: "dep_" + org, ServiceID: svc.ID, EnvironmentID: e.ID, Trigger: "manual", CreatedAt: time.Unix(100, 0)}); err != nil {
		t.Fatal(err)
	}
	return &env{st: st, org: org, project: p.ID, envID: e.ID, svc: svc}
}

func (e *env) line(text string, stderr bool) core.RuntimeLogLine {
	return core.RuntimeLogLine{OrgID: e.org, ServiceID: e.svc.ID, EnvironmentID: e.envID, DeploymentID: "dep_" + e.org,
		InstanceID: "ins_1", NodeID: "nod_1", At: time.Unix(1700000000, 123), Stderr: stderr, Line: text}
}

// receiver is an OTLP/HTTP endpoint that records requests.
type receiver struct {
	srv      *httptest.Server
	mu       sync.Mutex
	reqs     []*collogspb.ExportLogsServiceRequest
	headers  []http.Header
	statuses []int // served in order, then 200
	block    chan struct{}
	hits     atomic.Int32
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{}
	r.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n := int(r.hits.Add(1))
		if r.block != nil {
			<-r.block
		}
		r.mu.Lock()
		code := 200
		if n <= len(r.statuses) {
			code = r.statuses[n-1]
		}
		r.mu.Unlock()
		if code != 200 {
			w.WriteHeader(code)
			return
		}
		zr, err := gzip.NewReader(req.Body)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		raw, _ := io.ReadAll(zr)
		var m collogspb.ExportLogsServiceRequest
		if err := proto.Unmarshal(raw, &m); err != nil || req.Header.Get("Content-Type") != "application/x-protobuf" {
			w.WriteHeader(400)
			return
		}
		r.mu.Lock()
		r.reqs = append(r.reqs, &m)
		r.headers = append(r.headers, req.Header.Clone())
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		b, _ := proto.Marshal(&collogspb.ExportLogsServiceResponse{})
		_, _ = w.Write(b)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(r.srv.Certificate())
	return p
}

func (r *receiver) records() []*logspb.ResourceLogs {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*logspb.ResourceLogs
	for _, q := range r.reqs {
		out = append(out, q.ResourceLogs...)
	}
	return out
}

func attrs(rl *logspb.ResourceLogs) map[string]string {
	out := map[string]string{}
	for _, kv := range rl.GetResource().GetAttributes() {
		out[kv.Key] = kv.GetValue().GetStringValue()
	}
	return out
}

func newManager(t *testing.T, st store.Store, pool *x509.CertPool, mod func(*Config)) (*Manager, context.CancelFunc) {
	cfg := Config{Store: st, Box: fakeBox{}, AllowPrivate: true, RootCAs: pool, FlushInterval: 20 * time.Millisecond,
		BackoffBase: time.Millisecond, BackoffMax: 5 * time.Millisecond, Timeout: 5 * time.Second, Version: "test"}
	if mod != nil {
		mod(&cfg)
	}
	m := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cancel)
	return m, cancel
}

//go:fix inline
func ptr(s string) *string { return new(s) }

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestHTTPExportPayload(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	e := newEnv(t, st, "org_a")
	rcv := newReceiver(t)
	m, _ := newManager(t, st, rcv.pool(), nil)
	v, err := m.Create(ctx, st.Org(e.org), Input{Name: "otel", Endpoint: rcv.srv.URL, IncludeBuildLogs: true,
		Headers: []HeaderInput{{Name: "Authorization", Value: new("Bearer s3cr3t-token-value")}}}, "usr")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(v.Endpoint, "/v1/logs") || len(v.Headers) != 1 || v.Headers[0].Last4 != "alue" {
		t.Fatalf("view %+v", v)
	}
	m.PublishRuntime(e.line(`{"level":"warn","msg":"slow query"}`, false))
	m.PublishRuntime(e.line("Traceback (most recent call last):", true))
	m.PublishBuild(e.org, "dep_"+e.org, []byte("Step 1/3\nnpm ERR! boom\n"))
	waitFor(t, "4 records", func() bool {
		n := 0
		for _, rl := range rcv.records() {
			for _, sl := range rl.ScopeLogs {
				n += len(sl.LogRecords)
			}
		}
		return n == 4
	})
	rcv.mu.Lock()
	if got := rcv.headers[0].Get("Authorization"); got != "Bearer s3cr3t-token-value" {
		t.Fatalf("auth header %q", got)
	}
	rcv.mu.Unlock()
	var runtimeRL, buildRL *logspb.ResourceLogs
	for _, rl := range rcv.records() {
		if attrs(rl)["berth.instance"] != "" {
			runtimeRL = rl
		} else {
			buildRL = rl
		}
	}
	a := attrs(runtimeRL)
	want := map[string]string{"service.name": "api", "berth.org": e.org, "berth.project": e.project, "berth.project.name": "Shop",
		"berth.environment": e.envID, "berth.environment.name": "production", "berth.deployment": "dep_" + e.org,
		"berth.node": "nod_1", "berth.service": e.svc.ID, "service.instance.id": "ins_1"}
	for k, v := range want {
		if a[k] != v {
			t.Errorf("resource %s = %q, want %q", k, a[k], v)
		}
	}
	recs := runtimeRL.ScopeLogs[0].LogRecords
	if recs[0].TimeUnixNano != uint64(time.Unix(1700000000, 123).UnixNano()) || recs[0].SeverityText != "WARN" ||
		recs[0].Body.GetStringValue() != `{"level":"warn","msg":"slow query"}` {
		t.Fatalf("record 0 %+v", recs[0])
	}
	if recs[1].SeverityText != "ERROR" || recs[1].Attributes[1].GetValue().GetStringValue() != "stderr" {
		t.Fatalf("record 1 %+v", recs[1])
	}
	ba := attrs(buildRL)
	if ba["berth.deployment"] != "dep_"+e.org || ba["service.name"] != "api" {
		t.Fatalf("build resource %v", ba)
	}
	if b := buildRL.ScopeLogs[0].LogRecords; len(b) != 2 || b[1].Body.GetStringValue() != "npm ERR! boom" || b[1].Attributes[0].GetValue().GetStringValue() != "build" {
		t.Fatalf("build records %+v", b)
	}
	waitFor(t, "status", func() bool {
		v, _ := m.List(ctx, st.Org(e.org))
		return v[0].Status.Sent == 4
	})
	views, _ := m.List(ctx, st.Org(e.org))
	if views[0].Status.Sent != 4 || views[0].Status.LastSuccessAt.IsZero() {
		t.Fatalf("status %+v", views[0].Status)
	}
}

func TestProjectScopeAndBuildOptOut(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	e := newEnv(t, st, "org_a")
	rcv := newReceiver(t)
	m, _ := newManager(t, st, rcv.pool(), nil)
	if _, err := m.Create(ctx, st.Org(e.org), Input{Name: "other", Endpoint: rcv.srv.URL, ProjectIDs: []string{"prj_missing"}}, "usr"); !errors.As(err, new(*InputError)) {
		t.Fatalf("unknown project: %v", err)
	}
	// A second project that the drain is not scoped to.
	p2 := &core.Project{ID: "prj_two", Slug: "two", Name: "Two"}
	if _, err := st.Org(e.org).CreateProject(ctx, p2); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(ctx, st.Org(e.org), Input{Name: "scoped", Endpoint: rcv.srv.URL, ProjectIDs: []string{p2.ID}}, "usr"); err != nil {
		t.Fatal(err)
	}
	m.PublishRuntime(e.line("not in scope", false))
	m.PublishBuild(e.org, "dep_"+e.org, []byte("build line"))
	time.Sleep(100 * time.Millisecond)
	if rcv.hits.Load() != 0 {
		t.Fatal("exported a line outside the drain's projects")
	}
}

func TestRetryBackoffAndFailures(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	e := newEnv(t, st, "org_a")
	rcv := newReceiver(t)
	rcv.statuses = []int{503, 429, 502}
	m, _ := newManager(t, st, rcv.pool(), nil)
	if _, err := m.Create(ctx, st.Org(e.org), Input{Name: "otel", Endpoint: rcv.srv.URL}, "usr"); err != nil {
		t.Fatal(err)
	}
	m.PublishRuntime(e.line("eventually delivered", false))
	waitFor(t, "delivery after retries", func() bool {
		v, _ := m.List(ctx, st.Org(e.org))
		return len(rcv.records()) == 1 && v[0].Status.Sent == 1
	})
	if rcv.hits.Load() != 4 {
		t.Fatalf("attempts %d, want 4", rcv.hits.Load())
	}
	views, _ := m.List(ctx, st.Org(e.org))
	if views[0].Status.Sent != 1 || views[0].Status.Failed != 0 || views[0].Status.LastErrorClass != ClassUnavailable {
		t.Fatalf("status %+v", views[0].Status)
	}

	// A non-retryable answer fails the batch at once.
	rcv2 := newReceiver(t)
	rcv2.statuses = []int{401}
	e2 := newEnv(t, st, "org_b")
	m2, _ := newManager(t, st, rcv2.pool(), nil)
	if _, err := m2.Create(ctx, st.Org(e2.org), Input{Name: "otel", Endpoint: rcv2.srv.URL}, "usr"); err != nil {
		t.Fatal(err)
	}
	m2.PublishRuntime(e2.line("rejected", false))
	waitFor(t, "failure", func() bool {
		v, _ := m2.List(ctx, st.Org(e2.org))
		return len(v) == 1 && v[0].Status.Failed == 1
	})
	if rcv2.hits.Load() != 1 {
		t.Fatalf("401 retried: %d", rcv2.hits.Load())
	}
	v, _ := m2.List(ctx, st.Org(e2.org))
	if v[0].Status.LastErrorClass != ClassAuth {
		t.Fatalf("class %q", v[0].Status.LastErrorClass)
	}
	// The class is persisted for after a restart.
	d, _ := st.Org(e2.org).LogDrain(ctx, v[0].ID)
	if d.LastErrorClass != ClassAuth {
		t.Fatalf("persisted class %q", d.LastErrorClass)
	}
	// Retries give up after MaxAttempts.
	rcv3 := newReceiver(t)
	rcv3.statuses = []int{503, 503, 503, 503, 503, 503, 503}
	e3 := newEnv(t, st, "org_c")
	m3, _ := newManager(t, st, rcv3.pool(), func(c *Config) { c.MaxAttempts = 3 })
	if _, err := m3.Create(ctx, st.Org(e3.org), Input{Name: "otel", Endpoint: rcv3.srv.URL}, "usr"); err != nil {
		t.Fatal(err)
	}
	m3.PublishRuntime(e3.line("lost", false))
	waitFor(t, "give up", func() bool {
		v, _ := m3.List(ctx, st.Org(e3.org))
		return v[0].Status.Failed == 1
	})
	if rcv3.hits.Load() != 3 {
		t.Fatalf("attempts %d, want 3", rcv3.hits.Load())
	}
}

func TestBackoffIsBoundedJitter(t *testing.T) {
	m := New(Config{BackoffBase: 100 * time.Millisecond, BackoffMax: time.Second})
	for attempt := 1; attempt < 30; attempt++ {
		cap := min(100*time.Millisecond<<min(attempt-1, 20), time.Second)
		for range 50 {
			if d := m.backoff(attempt); d < 0 || d > cap {
				t.Fatalf("attempt %d backoff %v > %v", attempt, d, cap)
			}
		}
	}
}

func TestQueueOverflowDropsAndCounts(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	e := newEnv(t, st, "org_a")
	rcv := newReceiver(t)
	rcv.block = make(chan struct{})
	defer close(rcv.block)
	m, _ := newManager(t, st, rcv.pool(), func(c *Config) { c.QueueSize, c.BatchSize = 5, 1 })
	if _, err := m.Create(ctx, st.Org(e.org), Input{Name: "otel", Endpoint: rcv.srv.URL}, "usr"); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		m.PublishRuntime(e.line("flood", false))
	}
	waitFor(t, "drops", func() bool {
		v, _ := m.List(ctx, st.Org(e.org))
		return v[0].Status.Dropped > 0 && len(m.intake) == 0
	})
	v, _ := m.List(ctx, st.Org(e.org))
	// One in flight, at most QueueSize queued, the rest dropped.
	if v[0].Status.Dropped < 100-1-5 || v[0].Status.Queued > 5 {
		t.Fatalf("status %+v", v[0].Status)
	}
}

func TestEndpointValidation(t *testing.T) {
	cases := []struct {
		proto, url, want, err string
	}{
		{"http", "https://otel.example.com", "https://otel.example.com/v1/logs", ""},
		{"http", "https://otlp-gateway.grafana.net/otlp/v1/logs", "https://otlp-gateway.grafana.net/otlp/v1/logs", ""},
		{"grpc", "https://otel.example.com:4317", "https://otel.example.com:4317", ""},
		{"http", "http://otel.example.com/v1/logs", "", "https"},
		{"http", "https://user:pw@otel.example.com", "", "credentials"},
		{"http", "https://localhost/v1/logs", "", "public"},
		{"http", "https://metadata.google.internal/", "", "public"},
		{"grpc", "https://otel.example.com:4317/v1/logs", "", "without a path"},
		{"http", "https://otel.example.com:99999", "", "port"},
		{"udp", "https://otel.example.com", "", "protocol"},
	}
	for _, c := range cases {
		e, err := parseEndpoint(c.proto, c.url)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s %s: err %v, want %q", c.proto, c.url, err, c.err)
			}
			continue
		}
		if err != nil || e.url.String() != c.want {
			t.Errorf("%s %s: %v %v", c.proto, c.url, e, err)
		}
	}
}

func TestBlockedAddresses(t *testing.T) {
	local := []netip.Addr{netip.MustParseAddr("203.0.114.7")}
	for _, s := range []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "100.127.255.254",
		"0.0.0.0", "::1", "fd00::1", "fe80::1", "::ffff:127.0.0.1", "::ffff:169.254.169.254", "64:ff9b::a9fe:a9fe",
		"2002:a9fe:a9fe::1", "224.0.0.1", "198.18.0.1", "203.0.114.7",
	} {
		if !blockedIP(netip.MustParseAddr(s), local) {
			t.Errorf("%s not blocked", s)
		}
	}
	for _, s := range []string{"93.184.216.34", "100.128.0.1", "2606:4700::1111", "8.8.8.8"} {
		if blockedIP(netip.MustParseAddr(s), local) {
			t.Errorf("%s blocked", s)
		}
	}
}

func TestSaveTimeAndDialTimeGuard(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	e := newEnv(t, st, "org_a")
	rcv := newReceiver(t)
	// Save time: a name that resolves to a metadata or mesh address is refused.
	lookups := map[string][]netip.Addr{
		"meta.example.com": {netip.MustParseAddr("169.254.169.254")},
		"mesh.example.com": {netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("100.64.1.2")},
		"ok.example.com":   {netip.MustParseAddr("93.184.216.34")},
	}
	m, _ := newManager(t, st, rcv.pool(), func(c *Config) {
		c.AllowPrivate = false
		c.LookupIP = func(_ context.Context, h string) ([]netip.Addr, error) { return lookups[h], nil }
	})
	var ie *InputError
	for _, u := range []string{"https://meta.example.com", "https://mesh.example.com", "https://127.0.0.1:4318", "https://[::1]/v1/logs", "https://nx.example.com"} {
		if _, err := m.Create(ctx, st.Org(e.org), Input{Name: "x", Endpoint: u}, "usr"); !errors.As(err, &ie) || ie.Field != "endpoint" {
			t.Errorf("%s: %v", u, err)
		}
	}
	// Dial time: a drain whose host now resolves (rebinds) to loopback is refused on connect,
	// although it passed the save-time check.
	v, err := m.Create(ctx, st.Org(e.org), Input{Name: "rebind", Endpoint: "https://ok.example.com"}, "usr")
	if err != nil {
		t.Fatal(err)
	}
	d, _ := st.Org(e.org).LogDrain(ctx, v.ID)
	d.Endpoint = rcv.srv.URL + "/v1/logs" // what the name rebinds to
	if err := st.Org(e.org).UpdateLogDrain(ctx, d, nil); err != nil {
		t.Fatal(err)
	}
	res, err := m.Test(ctx, st.Org(e.org), v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.ErrorClass != ClassBlocked || rcv.hits.Load() != 0 {
		t.Fatalf("dial guard: %+v hits=%d", res, rcv.hits.Load())
	}
	// The guard also covers names: the dialer checks the resolved address, not the name.
	if err := m.control("tcp", "127.0.0.1:443", nil); !errors.Is(err, errBlocked) {
		t.Fatalf("control: %v", err)
	}
	if err := m.control("tcp", "93.184.216.34:443", nil); err != nil {
		t.Fatalf("control public: %v", err)
	}
}

func TestCRUDHeadersNeverReturnedAndOriginBinding(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	a := newEnv(t, st, "org_a")
	b := newEnv(t, st, "org_b")
	rcv := newReceiver(t)
	m, _ := newManager(t, st, rcv.pool(), nil)
	v, err := m.Create(ctx, st.Org(a.org), Input{Name: "otel", Endpoint: rcv.srv.URL,
		Headers: []HeaderInput{{Name: "X-Api-Key", Value: new("key-1234567890abcdef")}, {Name: "X-Scope", Value: new("tenant-a")}}}, "usr")
	if err != nil {
		t.Fatal(err)
	}
	// Bad inputs.
	var ie *InputError
	for _, in := range []Input{
		{Name: "", Endpoint: rcv.srv.URL},
		{Name: "h", Endpoint: rcv.srv.URL, Headers: []HeaderInput{{Name: "Host", Value: new("x")}}},
		{Name: "h", Endpoint: rcv.srv.URL, Headers: []HeaderInput{{Name: "X-A", Value: new("a\r\nInjected: 1")}}},
		{Name: "h", Endpoint: rcv.srv.URL, Headers: []HeaderInput{{Name: "X-A", Value: new("1")}, {Name: "x-a", Value: new("2")}}},
		{Name: "h", Endpoint: rcv.srv.URL, Headers: []HeaderInput{{Name: "X-A"}}},
	} {
		if _, err := m.Create(ctx, st.Org(a.org), in, "usr"); !errors.As(err, &ie) {
			t.Errorf("%+v accepted: %v", in, err)
		}
	}
	// Keep one header, drop the other, rename nothing: values survive without being sent back.
	up, err := m.Update(ctx, st.Org(a.org), v.ID, Input{Name: "otel", Endpoint: rcv.srv.URL, Headers: []HeaderInput{{Name: "X-Api-Key"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(up.Headers) != 1 || up.Headers[0].Last4 != "cdef" {
		t.Fatalf("headers after update %+v", up.Headers)
	}
	res, err := m.Test(ctx, st.Org(a.org), v.ID)
	if err != nil || !res.OK {
		t.Fatalf("test %+v %v", res, err)
	}
	rcv.mu.Lock()
	h := rcv.headers[len(rcv.headers)-1]
	rcv.mu.Unlock()
	if h.Get("X-Api-Key") != "key-1234567890abcdef" || h.Get("X-Scope") != "" {
		t.Fatalf("sent headers %v", h)
	}
	// Moving the endpoint to another origin requires the values again.
	other := strings.Replace(rcv.srv.URL, "127.0.0.1", "localhost.example.com", 1)
	m.cfg.AllowPrivate = true
	if _, err := m.Update(ctx, st.Org(a.org), v.ID, Input{Name: "otel", Endpoint: other, Headers: []HeaderInput{{Name: "X-Api-Key"}}}); !errors.As(err, &ie) || !strings.Contains(ie.Message, "re-enter") {
		t.Fatalf("origin change kept secrets: %v", err)
	}
	// Another org sees nothing and cannot touch or test it.
	if _, err := m.Create(ctx, st.Org(b.org), Input{Name: "x", Endpoint: rcv.srv.URL, ProjectIDs: []string{a.project}}, "usr"); !errors.As(err, &ie) || ie.Field != "project_ids" {
		t.Fatalf("org B scoped a drain to A's project: %v", err)
	}
	if l, _ := m.List(ctx, st.Org(b.org)); len(l) != 0 {
		t.Fatal("org B lists A's drain")
	}
	if _, err := m.Test(ctx, st.Org(b.org), v.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org test: %v", err)
	}
	if _, err := m.Update(ctx, st.Org(b.org), v.ID, Input{Name: "x", Endpoint: rcv.srv.URL}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org update: %v", err)
	}
	if err := m.Delete(ctx, st.Org(b.org), v.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org delete: %v", err)
	}
	// Records of org B never reach org A's drain.
	before := rcv.hits.Load()
	m.PublishRuntime(b.line("bravo only", false))
	time.Sleep(100 * time.Millisecond)
	if rcv.hits.Load() != before {
		t.Fatal("org B's line was exported to org A's drain")
	}
	if err := m.Delete(ctx, st.Org(a.org), v.ID); err != nil {
		t.Fatal(err)
	}
}

// logsServer is an OTLP/gRPC receiver.
type logsServer struct {
	collogspb.UnimplementedLogsServiceServer
	mu   sync.Mutex
	reqs []*collogspb.ExportLogsServiceRequest
	md   []metadata.MD
}

func (s *logsServer) Export(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	s.md = append(s.md, md)
	s.mu.Unlock()
	return &collogspb.ExportLogsServiceResponse{}, nil
}

func TestGRPCExport(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	e := newEnv(t, st, "org_a")
	// Reuse httptest's certificate for the gRPC server.
	cert := httptest.NewUnstartedServer(nil)
	cert.StartTLS()
	tlsCert := cert.TLS.Certificates[0]
	pool := x509.NewCertPool()
	pool.AddCert(cert.Certificate())
	cert.Close()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{tlsCert}})))
	ls := &logsServer{}
	collogspb.RegisterLogsServiceServer(srv, ls)
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()
	m, _ := newManager(t, st, pool, nil)
	v, err := m.Create(ctx, st.Org(e.org), Input{Name: "grpc", Protocol: "grpc", Endpoint: "https://" + lis.Addr().String(),
		Headers: []HeaderInput{{Name: "Authorization", Value: new("Bearer grpc-token")}}}, "usr")
	if err != nil {
		t.Fatal(err)
	}
	m.PublishRuntime(e.line("over grpc", false))
	waitFor(t, "grpc export", func() bool {
		ls.mu.Lock()
		defer ls.mu.Unlock()
		return len(ls.reqs) == 1
	})
	ls.mu.Lock()
	if got := ls.md[0].Get("authorization"); len(got) != 1 || got[0] != "Bearer grpc-token" {
		t.Fatalf("metadata %v", ls.md[0])
	}
	if b := ls.reqs[0].ResourceLogs[0].ScopeLogs[0].LogRecords[0].Body.GetStringValue(); b != "over grpc" {
		t.Fatalf("body %q", b)
	}
	ls.mu.Unlock()
	res, err := m.Test(ctx, st.Org(e.org), v.ID)
	if err != nil || !res.OK {
		t.Fatalf("grpc test %+v %v", res, err)
	}
}

func TestSeverityDetection(t *testing.T) {
	cases := []struct {
		line   string
		stderr bool
		want   string
	}{
		{`{"level":"error","msg":"x"}`, false, "ERROR"},
		{`{"level":30,"msg":"pino"}`, true, "INFO"},
		{`time=1 level=debug msg=x`, false, "DEBUG"},
		{`2026-11-06 12:00:00 WARNING something`, false, "WARN"},
		{`[FATAL] crashed`, false, "FATAL"},
		{`INFO:root:started`, true, "INFO"},
		{`plain output`, false, "INFO"},
		{`plain error output`, true, "ERROR"},
		{`no errors found`, false, "INFO"},
	}
	for _, c := range cases {
		if _, got := severity(c.line, c.stderr); got != c.want {
			t.Errorf("%q stderr=%v: %s, want %s", c.line, c.stderr, got, c.want)
		}
	}
}

// fakeAgentSource stands in for the node agent: it redacts with the agent's own redactor
// before the line leaves "the node", exactly as StreamLogs does.
type fakeAgentSource struct {
	secret string
	inst   core.Instance
	raw    []string
}

func (s *fakeAgentSource) ServiceLogs(ctx context.Context, orgID, serviceID, envID string, opts core.LogOptions) (<-chan core.LogLine, error) {
	red := redact.New([]string{s.secret})
	out := make(chan core.LogLine, len(s.raw))
	for i, l := range s.raw {
		out <- core.LogLine{InstanceID: s.inst.ID, At: s.inst.CreatedAt.Add(time.Duration(i+1) * time.Second), Line: red.String(l)}
	}
	close(out)
	return out, nil
}

func TestRedactionPreservedEndToEnd(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	e := newEnv(t, st, "org_a")
	// A fresh instance: collection without a checkpoint starts at its creation.
	inst := core.Instance{ID: "ins_1", DeploymentID: "dep_" + e.org, ServiceID: e.svc.ID, EnvironmentID: e.envID, NodeID: "nod_1",
		ContainerID: "ctr", State: core.InstanceHealthy, CreatedAt: time.Now().Add(-10 * time.Second).UTC()}
	if err := st.Org(e.org).CreateInstance(ctx, &inst); err != nil {
		t.Fatal(err)
	}
	inst.OrgID = e.org
	secret := "sk_live_51HxAbCdEfGh"
	src := &fakeAgentSource{secret: secret, inst: inst, raw: []string{"connecting with key " + secret, "ok"}}
	rcv := newReceiver(t)
	m, _ := newManager(t, st, rcv.pool(), nil)
	if _, err := m.Create(ctx, st.Org(e.org), Input{Name: "otel", Endpoint: rcv.srv.URL}, "usr"); err != nil {
		t.Fatal(err)
	}
	c := runtimelogs.New(st, src, m, runtimelogs.Config{Scan: 10 * time.Millisecond, Flush: 10 * time.Millisecond})
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { c.Run(cctx); close(done) }()
	waitFor(t, "export", func() bool { return len(rcv.records()) > 0 })
	cancel()
	<-done
	var bodies []string
	for _, rl := range rcv.records() {
		for _, sl := range rl.ScopeLogs {
			for _, r := range sl.LogRecords {
				bodies = append(bodies, r.Body.GetStringValue())
			}
		}
	}
	stored, _ := runtimelogs.Search(ctx, st.Org(e.org), runtimelogs.Query{ServiceID: e.svc.ID, EnvironmentID: e.envID})
	for _, h := range stored.Items {
		bodies = append(bodies, h.Line)
	}
	joined := strings.Join(bodies, "\n")
	if strings.Contains(joined, secret) || !strings.Contains(joined, "connecting with key ***") || len(stored.Items) != 2 {
		t.Fatalf("exported/stored: %q", joined)
	}
}

func TestInvalidUTF8NeverFailsABatch(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	a, b := newEnv(t, st, "org_a"), newEnv(t, st, "org_b")
	// A mixed batch: an invalid byte, a line cut mid-character, a build line with a bad byte
	// and a normal line. Every record must marshal and arrive.
	recs := []*record{
		{res: resource{ServiceName: "a\xff", ServiceID: "1"}, line: "bad \xc3 byte"},
		{res: resource{ServiceName: "b"}, line: strings.Repeat("語", 6000)[:16384]},
		{res: resource{ServiceName: "c"}, build: true, line: "build \xfe"},
		{res: resource{ServiceName: "d"}, line: "fine"},
	}
	raw, err := proto.Marshal(buildRequest(recs, "v"))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back collogspb.ExportLogsServiceRequest
	if err := proto.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, rl := range back.ResourceLogs {
		n += len(rl.ScopeLogs[0].LogRecords)
	}
	if n != 4 {
		t.Fatalf("round trip kept %d records", n)
	}
	if got := back.ResourceLogs[0].ScopeLogs[0].LogRecords[0].Body.GetStringValue(); got != "bad � byte" {
		t.Fatalf("body %q", got)
	}
	// End to end through one drain per org, with lines of both services interleaved.
	rcv := newReceiver(t)
	m, _ := newManager(t, st, rcv.pool(), func(c *Config) { c.BatchSize = 8 })
	for _, e := range []*env{a, b} {
		if _, err := m.Create(ctx, st.Org(e.org), Input{Name: "otel", Endpoint: rcv.srv.URL}, "usr"); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 4 {
		m.PublishRuntime(a.line("ok \xff"+strings.Repeat("x", i), false))
		m.PublishRuntime(b.line("fine", true))
	}
	waitFor(t, "8 records", func() bool {
		n := 0
		for _, rl := range rcv.records() {
			for _, sl := range rl.ScopeLogs {
				n += len(sl.LogRecords)
			}
		}
		return n == 8
	})
	for _, v := range []*env{a, b} {
		l, _ := m.List(ctx, st.Org(v.org))
		if l[0].Status.Failed != 0 {
			t.Fatalf("%s failed %d", v.org, l[0].Status.Failed)
		}
	}
}

type encodeFailSender struct {
	calls  int
	always bool
}

func (s *encodeFailSender) send(context.Context, *collogspb.ExportLogsServiceRequest) (int64, error) {
	s.calls++
	if s.calls == 1 || s.always {
		return 0, &sendError{class: ClassRejected, encode: true, err: errors.New("marshal")}
	}
	return 0, nil
}
func (s *encodeFailSender) close() {}

func TestEncodeErrorDropsRecordsNotTheBatch(t *testing.T) {
	st := memstore.New()
	e := newEnv(t, st, "org_a")
	m, _ := newManager(t, st, nil, nil)
	batch := []*record{{line: "a"}, {line: "b"}, {line: "c"}}
	s := &encodeFailSender{}
	w := &worker{m: m, drain: core.LogDrain{ID: "ldr_x", OrgID: e.org}, c: &counters{}, sender: s}
	w.deliver(context.Background(), batch)
	// Every record encodes on its own, so the batch is resent whole once.
	if s.calls != 2 || w.c.sent.Load() != 3 || w.c.failed.Load() != 0 {
		t.Fatalf("calls %d sent %d failed %d", s.calls, w.c.sent.Load(), w.c.failed.Load())
	}
	s2 := &encodeFailSender{always: true}
	w2 := &worker{m: m, drain: core.LogDrain{ID: "ldr_y", OrgID: e.org}, c: &counters{}, sender: s2}
	w2.deliver(context.Background(), batch)
	if s2.calls != 2 || w2.c.failed.Load() != 3 {
		t.Fatalf("persistent encode error: calls %d failed %d", s2.calls, w2.c.failed.Load())
	}
}

func TestQueuesBoundedByBytes(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	e := newEnv(t, st, "org_a")
	rcv := newReceiver(t)
	rcv.block = make(chan struct{})
	defer close(rcv.block)
	m, _ := newManager(t, st, rcv.pool(), func(c *Config) { c.BatchSize, c.QueueBytes = 1, 64<<10 })
	if _, err := m.Create(ctx, st.Org(e.org), Input{Name: "otel", Endpoint: rcv.srv.URL}, "usr"); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("b", 16<<10)
	for range 40 {
		m.PublishRuntime(e.line(big, false))
	}
	waitFor(t, "drops", func() bool {
		v, _ := m.List(ctx, st.Org(e.org))
		return v[0].Status.Dropped > 0 && len(m.intake) == 0
	})
	v, _ := m.List(ctx, st.Org(e.org))
	// 64 KiB holds 3 records of 16 KiB + overhead; one more is in flight.
	if v[0].Status.Queued > 3 || v[0].Status.Dropped < 40-1-3 {
		t.Fatalf("status %+v", v[0].Status)
	}
	if n := m.intakeBytes.Load(); n != 0 {
		t.Fatalf("intake bytes %d after draining", n)
	}
}

// failingDrains makes LogDrains fail for every org once fail is set.
type failingDrains struct {
	store.Store
	fail *atomic.Bool
}

type failingOrg struct {
	store.OrgStore
	fail *atomic.Bool
}

func (f failingDrains) Org(id string) store.OrgStore { return failingOrg{f.Store.Org(id), f.fail} }
func (f failingOrg) LogDrains(ctx context.Context) ([]core.LogDrain, error) {
	if f.fail.Load() {
		return nil, errors.New("database is locked")
	}
	return f.OrgStore.LogDrains(ctx)
}

func TestDeleteStopsWorkerEvenIfReloadFails(t *testing.T) {
	ctx := context.Background()
	mem := memstore.New()
	e := newEnv(t, mem, "org_a")
	fail := &atomic.Bool{}
	st := failingDrains{Store: mem, fail: fail}
	rcv := newReceiver(t)
	m, _ := newManager(t, st, rcv.pool(), nil)
	v, err := m.Create(ctx, st.Org(e.org), Input{Name: "otel", Endpoint: rcv.srv.URL}, "usr")
	if err != nil {
		t.Fatal(err)
	}
	fail.Store(true)
	if err := m.Delete(ctx, st.Org(e.org), v.ID); err != nil {
		t.Fatal(err)
	}
	m.mu.RLock()
	running, listed := m.workers[v.ID], len(m.byOrg[e.org])
	m.mu.RUnlock()
	if running != nil || listed != 0 {
		t.Fatal("deleted drain still has a worker")
	}
	m.PublishRuntime(e.line("after delete", false))
	time.Sleep(100 * time.Millisecond)
	if len(rcv.records()) != 0 {
		t.Fatal("deleted drain exported")
	}
	// An update whose reload fails reports it.
	fail.Store(false)
	v, err = m.Create(ctx, st.Org(e.org), Input{Name: "otel2", Endpoint: rcv.srv.URL}, "usr")
	if err != nil {
		t.Fatal(err)
	}
	fail.Store(true)
	if _, err := m.Update(ctx, st.Org(e.org), v.ID, Input{Name: "renamed", Endpoint: rcv.srv.URL}); err == nil {
		t.Fatal("update hid the reload error")
	}
}

// slowBox blocks opening headers until release is closed.
type slowBox struct {
	fakeBox
	opening chan struct{}
	release chan struct{}
}

func (b slowBox) OpenOrgSecret(ctx context.Context, org, purpose, id string, c, n []byte) ([]byte, error) {
	select {
	case b.opening <- struct{}{}:
	default:
	}
	<-b.release
	return b.fakeBox.OpenOrgSecret(ctx, org, purpose, id, c, n)
}

func TestReconcileDoesNotBlockPublishing(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	e := newEnv(t, st, "org_a")
	rcv := newReceiver(t)
	box := slowBox{opening: make(chan struct{}, 1), release: make(chan struct{})}
	close(box.release)
	m, _ := newManager(t, st, rcv.pool(), func(c *Config) { c.Box = box })
	v, err := m.Create(ctx, st.Org(e.org), Input{Name: "otel", Endpoint: rcv.srv.URL,
		Headers: []HeaderInput{{Name: "Authorization", Value: new("Bearer x")}}}, "usr")
	if err != nil {
		t.Fatal(err)
	}
	<-box.opening
	// Next reload blocks in OpenOrgSecret.
	box2 := slowBox{opening: make(chan struct{}, 1), release: make(chan struct{})}
	m.cfg.Box = box2
	done := make(chan error, 1)
	go func() {
		_, err := m.Update(ctx, st.Org(e.org), v.ID, Input{Name: "renamed", Endpoint: rcv.srv.URL,
			Headers: []HeaderInput{{Name: "Authorization", Value: new("Bearer y")}}})
		done <- err
	}()
	<-box2.opening
	published := make(chan struct{})
	go func() {
		m.PublishRuntime(e.line("while reloading", false))
		m.PublishBuild(e.org, "dep_"+e.org, []byte("build\n"))
		_ = m.Status(core.LogDrain{ID: v.ID, OrgID: e.org})
		close(published)
	}()
	select {
	case <-published:
	case <-time.After(2 * time.Second):
		t.Fatal("publishing waited for a reconcile's I/O")
	}
	close(box2.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestBuildRequestExtractsTraceAndSpanIDs(t *testing.T) {
	const (
		tidHex = "4bf92f3577b34da6a3ce929d0e0e4736"
		sidHex = "00f067aa0ba902b7"
	)
	now := time.Unix(1700000000, 0)
	cases := []struct {
		name      string
		line      string
		wantTrace string
		wantSpan  string
	}{
		{
			name:      "json snake_case",
			line:      `{"level":"info","msg":"paid","trace_id":"` + tidHex + `","span_id":"` + sidHex + `"}`,
			wantTrace: tidHex,
			wantSpan:  sidHex,
		},
		{
			name:      "json camelCase uppercase",
			line:      `{"level":"error","traceId":"` + strings.ToUpper(tidHex) + `","spanId":"` + strings.ToUpper(sidHex) + `"}`,
			wantTrace: tidHex,
			wantSpan:  sidHex,
		},
		{
			name:      "logfmt unquoted",
			line:      `ts=2026-12-01 level=info msg="ok" trace_id=` + tidHex + ` span_id=` + sidHex,
			wantTrace: tidHex,
			wantSpan:  sidHex,
		},
		{
			name:      "logfmt quoted",
			line:      `level=warn trace_id="` + tidHex + `" span_id='` + sidHex + `'`,
			wantTrace: tidHex,
			wantSpan:  sidHex,
		},
		{
			name:      "all zeros ignored",
			line:      `{"trace_id":"00000000000000000000000000000000","span_id":"0000000000000000"}`,
			wantTrace: "",
			wantSpan:  "",
		},
		{
			name:      "wrong lengths ignored",
			line:      `trace_id=1234 span_id=abcd`,
			wantTrace: "",
			wantSpan:  "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := buildRequest([]*record{{res: resource{OrgID: "org_1", ServiceName: "api"}, at: now, observed: now, line: tc.line}}, "1.0.0")
			lr := req.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
			if got := hex.EncodeToString(lr.TraceId); got != tc.wantTrace {
				t.Fatalf("TraceId = %q (len %d), want %q", got, len(lr.TraceId), tc.wantTrace)
			}
			if got := hex.EncodeToString(lr.SpanId); got != tc.wantSpan {
				t.Fatalf("SpanId = %q (len %d), want %q", got, len(lr.SpanId), tc.wantSpan)
			}
		})
	}
}

func TestParseJSONLogMetaRejectsMismatchedBrackets(t *testing.T) {
	badCases := []string{
		`{"nested":{],"level":"error"}`,
		`{"nested":[},"level":"error"}`,
		`{"nested":[{"a":1}],"level":"warn","bad":{[}]}`,
	}
	for _, line := range badCases {
		if m := parseJSONLogMeta(line); m.valid {
			t.Fatalf("parseJSONLogMeta(%q) = valid, want invalid on mismatched brackets", line)
		}
	}
	// Mismatched JSON falls back to logfmt/word level detection instead of trusting corrupted JSON.
	if _, got := severity(`{"nested":{],"level":"debug"} level=error`, false); got != "ERROR" {
		t.Fatalf("mismatched JSON fallback severity = %q, want ERROR via logfmt", got)
	}
	// Valid nested objects/arrays including brackets inside strings still parse cleanly.
	good := `{"nested":{"arr":[1,{"s":"{][}"}]},"level":"warn"}`
	m := parseJSONLogMeta(good)
	if !m.valid || m.level != "warn" {
		t.Fatalf("parseJSONLogMeta(valid nested) = %+v, want valid level=warn", m)
	}
}
