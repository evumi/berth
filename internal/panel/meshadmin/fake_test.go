package meshadmin

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/headscale"
	"github.com/evumi/berth/internal/panel/maintenance"
	"github.com/evumi/berth/internal/panel/mesh"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeStore struct {
	mu    sync.Mutex
	kv    map[string][]byte
	nodes []core.Node
	onPut func(key string) // called before a value is stored
}

func (s *fakeStore) SystemSetting(_ context.Context, k string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.kv[k]
	if !ok {
		return nil, core.ErrNotFound
	}
	return slices.Clone(v), nil
}
func (s *fakeStore) PutSystemSetting(_ context.Context, k string, v []byte) error {
	if s.onPut != nil {
		s.onPut(k)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kv[k] = slices.Clone(v)
	return nil
}
func (s *fakeStore) DeleteSystemSetting(_ context.Context, k string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.kv, k)
	return nil
}
func (s *fakeStore) ListNodes(context.Context) ([]core.Node, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.nodes), nil
}
func (s *fakeStore) LatestNodeMetrics(context.Context, time.Time) (map[string]store.NodeMetricPoint, error) {
	return map[string]store.NodeMetricPoint{"ctl": {HeadscaleMB: new(41)}}, nil
}

// fakeSealer is no encryption, but shows whether a value went through it.
type fakeSealer struct{}

func (fakeSealer) SealCertKey(id string, p []byte) ([]byte, []byte, error) {
	return []byte("sealed:" + id + ":" + fmt.Sprintf("%x", p)), []byte("n"), nil
}
func (fakeSealer) OpenCertKey(id string, c, _ []byte) ([]byte, error) {
	var out []byte
	_, err := fmt.Sscanf(strings.TrimPrefix(string(c), "sealed:"+id+":"), "%x", &out)
	return out, err
}

// machine is the control node: its agent, and what "berth-panel headscale" does there.
type machine struct {
	mu        sync.Mutex
	offline   bool
	old       bool
	desc      headscale.Description
	setup     headscale.Setup
	journal   *headscale.Journal
	calls     []string
	inputs    map[string]headscale.Input
	fail      map[string]error
	dontStart bool
	// lose: the command is done, but its answer never arrives.
	lose map[string]bool
	// step is called with every status poll of a running operation.
	step func(m *machine)
	key  func() headscale.Key
}

func (f *machine) Connected(string) bool      { f.mu.Lock(); defer f.mu.Unlock(); return !f.offline }
func (f *machine) PanelHeadscale(string) bool { return !f.old }
func (f *machine) PanelMoveIn(string) bool    { return true }

func (f *machine) in(op string) headscale.Input {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inputs[op]
}

func (f *machine) count(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == op {
			n++
		}
	}
	return n
}

func (f *machine) Send(_ context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := cmd.GetPanelHeadscale()
	if node != "ctl" || h.GetBinarySha256() != "sum" || h.GetContainer() != "berth-headscale" {
		return nil, fmt.Errorf("unexpected command %v to %s", h, node)
	}
	op := h.GetOp()
	f.calls = append(f.calls, op)
	var in headscale.Input
	if len(h.GetInput()) > 0 {
		if err := json.Unmarshal(h.GetInput(), &in); err != nil {
			return nil, err
		}
	}
	if f.inputs == nil {
		f.inputs = map[string]headscale.Input{}
	}
	f.inputs[op] = in
	if f.offline {
		return nil, errors.New("the agent is not connected")
	}
	if err := f.fail[op]; err != nil {
		return &agentpb.CommandResult{Error: err.Error()}, nil
	}
	var out any = struct{}{}
	switch op {
	case "describe":
		d := f.desc
		d.Operation = f.journal
		out = d
	case "preflight":
		out = f.setup
	case "status":
		if f.journal != nil && f.journal.State == headscale.StateRunning && f.step != nil {
			f.step(f)
		}
		out = f.journal
	case "apikey":
		out = f.key()
	case "cleanup", "recover":
	default:
		if !f.dontStart {
			f.journal = &headscale.Journal{ID: in.ID, Kind: op, State: headscale.StateRunning, Step: "prepare", Before: f.desc.Fingerprint, StartedAt: time.Now()}
		}
	}
	if f.lose[op] {
		return nil, errors.New("the stream closed")
	}
	raw, err := json.Marshal(out)
	return &agentpb.CommandResult{Ok: err == nil, Result: &agentpb.CommandResult_HeadscaleJson{HeadscaleJson: raw}}, err
}

// ends makes the running operation end at its nth poll.
func ends(n int, state, after string, f func(*headscale.Journal)) func(*machine) {
	return func(m *machine) {
		if n--; n > 0 {
			return
		}
		m.journal.State, m.journal.After, m.journal.FinishedAt = state, after, new(time.Now())
		if state == headscale.StateDone && after != "" {
			m.desc.Fingerprint = after
		}
		if f != nil {
			f(m.journal)
		}
	}
}

// hsAPI is a Headscale's REST API.
type hsAPI struct {
	mu      sync.Mutex
	version string
	pub     string
	keys    map[string]time.Time // plain text → expiry
	ids     []string
	nodes   []mesh.Node
	users   []mesh.User
	down    bool
	// apiOnly is a proxy in front that passes nothing but /api/v1.
	apiOnly bool
	expired []string
	// keep makes ending a key fail.
	keep bool
}

func (h *hsAPI) add(plain string, exp time.Time) {
	h.keys[plain] = exp
	h.ids = append(h.ids, plain)
}

func (h *hsAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.down {
		w.WriteHeader(502)
		return
	}
	if h.apiOnly && !strings.HasPrefix(r.URL.Path, "/api/v1/") {
		w.WriteHeader(404)
		return
	}
	answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch r.URL.Path {
	case "/health":
		answer(map[string]string{"status": "pass"})
		return
	case "/version":
		answer(map[string]string{"version": "v" + h.version + "+dirty"})
		return
	case "/key":
		answer(map[string]string{"publicKey": h.pub})
		return
	}
	plain := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if exp, ok := h.keys[plain]; !ok || !exp.After(time.Now()) {
		w.WriteHeader(401)
		_, _ = io.WriteString(w, "Unauthorized")
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/node":
		answer(map[string]any{"nodes": h.nodes})
	case "GET /api/v1/user":
		answer(map[string]any{"users": h.users})
	case "GET /api/v1/apikey":
		var out []map[string]any
		for i, p := range h.ids {
			out = append(out, map[string]any{"id": fmt.Sprint(i + 1), "prefix": p[:22] + "-***", "expiration": h.keys[p]})
		}
		answer(map[string]any{"apiKeys": out})
	case "POST /api/v1/apikey":
		var in struct{ Expiration time.Time }
		_ = json.NewDecoder(r.Body).Decode(&in)
		p := fmt.Sprintf("hskey-api-made%08d-secretsecret", len(h.ids))
		h.add(p, in.Expiration)
		answer(map[string]string{"apiKey": p})
	case "POST /api/v1/apikey/expire":
		if h.keep {
			w.WriteHeader(500)
			return
		}
		var in struct{ ID string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		for i, p := range h.ids {
			if fmt.Sprint(i+1) == in.ID {
				h.keys[p] = time.Now().Add(-time.Second)
				h.expired = append(h.expired, p)
			}
		}
		answer(struct{}{})
	default:
		w.WriteHeader(404)
	}
}

type fakeMesh struct {
	mu      sync.Mutex
	c       *mesh.Client
	control string
	ready   bool
	joinErr string
}

func (f *fakeMesh) Client() *mesh.Client       { return f.c }
func (f *fakeMesh) ControlIP() string          { return f.control }
func (f *fakeMesh) Ready(string) bool          { f.mu.Lock(); defer f.mu.Unlock(); return f.ready }
func (f *fakeMesh) setReady(v bool)            { f.mu.Lock(); f.ready = v; f.mu.Unlock() }
func (f *fakeMesh) Sync(context.Context) error { return nil }
func (f *fakeMesh) JoinError(string) string    { return f.joinErr }

type fakeCerts struct {
	mu      sync.Mutex
	c       certs.MeshCertificate
	retried int
	// next is what an order yields; hosts are the names worth ordering when RetryMesh wakes it.
	next  *certs.MeshCertificate
	hosts func() []string
}

func (f *fakeCerts) MeshCertificate(context.Context, string) (certs.MeshCertificate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.c, nil
}
func (f *fakeCerts) RetryMesh(string) {
	hosts := f.hosts()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retried++
	if f.next != nil && len(hosts) > 0 {
		f.c, f.next = *f.next, nil
	}
}

func testPair(t *testing.T, host string, valid time.Duration) certs.MeshCertificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := rand.Int(rand.Reader, big.NewInt(1<<60))
	tpl := &x509.Certificate{SerialNumber: n, Subject: pkix.Name{CommonName: host}, DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(valid)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalPKCS8PrivateKey(key)
	return certs.MeshCertificate{CertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		KeyPEM: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}), NotAfter: tpl.NotAfter}
}

const envKey = "hskey-api-envenvenvenv-secretsecret"

type audited struct {
	actor, action string
	meta          map[string]any
}

// env is a panel around a Manager; restart makes the next one from what is stored.
type env struct {
	t       *testing.T
	st      *fakeStore
	box     *machine
	hs      *hsAPI
	url     string
	mesh    *fakeMesh
	certs   *fakeCerts
	lock    *maintenance.Lock
	cfg     Config
	m       *Manager
	stop    context.CancelFunc
	done    chan struct{}
	mu      sync.Mutex
	audit   []audited
	restart int
	window  bool
	moving  bool
	addrs   []netip.Addr
	dns     []string
	certEnd time.Time
}

func desc(version, fingerprint string) headscale.Description {
	_, known := core.HeadscaleImageIDs(version), true
	return headscale.Description{Container: "berth-headscale", Found: true, Running: true, Version: version, Known: known, Fingerprint: fingerprint, PublicKey: "mkey:aa",
		Endpoint: headscale.Endpoint{ServerName: "mesh.example.com"},
		CertDisk: &headscale.Certificate{SHA256: "disk", NotAfter: time.Now().Add(60 * 24 * time.Hour)}, CertServed: &headscale.Certificate{SHA256: "disk", NotAfter: time.Now().Add(60 * 24 * time.Hour)}}
}

// newEnv is a platform whose operator runs Headscale; bare is one without a mesh.
func newEnv(t *testing.T, bare bool) *env {
	t.Helper()
	e := &env{t: t, st: &fakeStore{kv: map[string][]byte{}}, certs: &fakeCerts{}, lock: &maintenance.Lock{}, certEnd: time.Now().Add(60 * 24 * time.Hour)}
	ip := "100.64.0.1"
	if bare {
		ip = "127.0.0.1"
	}
	e.st.nodes = []core.Node{{ID: "ctl", Name: "control", BackendIP: ip, Status: core.NodeOnline, Ingress: true, PublicIP: "203.0.113.5", ContainerEngine: "docker", TailscaleVersion: "1.104.7"}}
	if !bare {
		e.st.nodes = append(e.st.nodes, core.Node{ID: "n2", Name: "worker", BackendIP: "100.64.0.2", Status: core.NodeOnline, TailscaleVersion: "1.104.7", MeshRelayed: true})
	}
	e.hs = &hsAPI{version: "0.29.6", pub: "mkey:aa", keys: map[string]time.Time{}, users: []mesh.User{{ID: "1", Name: "berth"}},
		nodes: []mesh.Node{{ID: "1", IPAddresses: []string{"100.64.0.1"}, Online: true, User: &mesh.User{Name: "berth"}}, {ID: "2", IPAddresses: []string{"100.64.0.2"}, Online: true, User: &mesh.User{Name: "berth"}}}}
	e.hs.add(envKey, time.Now().Add(200*24*time.Hour))
	srv := httptest.NewServer(e.hs)
	t.Cleanup(srv.Close)
	e.url = srv.URL
	e.box = &machine{desc: desc("0.29.6", "fp1"), setup: headscale.Setup{Blocked: []Reason{}, Tailscale: "1.104.7"}, fail: map[string]error{}}
	e.mesh = &fakeMesh{control: "100.64.0.1", ready: true}
	e.start(bare)
	t.Cleanup(func() { e.stopPanel() })
	return e
}

func (e *env) stopPanel() {
	if e.stop != nil {
		e.stop()
		<-e.done
		e.stop = nil
	}
}

// start is a start of the panel's process.
func (e *env) start(bare bool) {
	e.t.Helper()
	e.stopPanel()
	e.lock = &maintenance.Lock{}
	flagURL, key := "https://mesh.example.com", envKey
	if bare {
		flagURL, key = "", ""
	}
	set, err := Load(context.Background(), e.st, fakeSealer{}, flagURL, "", flagURL != "", key)
	if err != nil {
		e.t.Fatal(err)
	}
	cfg := Config{Settings: set, Store: e.st, Metrics: e.st, Seal: fakeSealer{}, Agents: e.box, Certs: e.certs, BaseDomain: "example.com",
		IsControlNode: func(n core.Node) bool { return n.ID == "ctl" }, ProgramSHA256: func() (string, error) { return "sum", nil }, Maintenance: e.lock,
		PanelMoving: func(context.Context) bool { e.mu.Lock(); defer e.mu.Unlock(); return e.moving },
		Window:      func(context.Context) bool { e.mu.Lock(); defer e.mu.Unlock(); return e.window },
		Resolve: func(context.Context, string) ([]netip.Addr, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.addrs, nil
		},
		Audit: func(_ context.Context, actor, action, _ string, meta map[string]any) {
			e.mu.Lock()
			e.audit = append(e.audit, audited{actor, action, meta})
			e.mu.Unlock()
		},
		Restart: func() { e.mu.Lock(); e.restart++; e.mu.Unlock() },
		Log:     slog.New(slog.DiscardHandler), Poll: time.Millisecond, Tick: 10 * time.Millisecond,
		ReadCertificate: func(_ context.Context, host string) (Certificate, error) {
			return Certificate{Host: host, NotAfter: new(e.certEnd), Issuer: "Test CA"}, nil
		}}
	if set.URL != "" {
		// The fake answers in the place of the real address.
		cfg.Settings.URL = e.url
		if e.mesh.c, err = mesh.NewClient(e.url, set.APIKey, nil); err != nil {
			e.t.Fatal(err)
		}
		cfg.Mesh = e.mesh
	}
	e.cfg = cfg
	m, err := New(context.Background(), cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.certs.hosts = m.MeshHosts
	e.m = m
}

// run starts the manager's own work.
func (e *env) run() {
	ctx, cancel := context.WithCancel(context.Background())
	e.stop, e.done = cancel, make(chan struct{})
	m, done := e.m, e.done
	go func() { _ = m.Run(ctx); close(done) }()
}

func (e *env) status() *Status {
	e.t.Helper()
	s, err := e.m.Status(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) check() *Status {
	e.t.Helper()
	s, err := e.m.Check(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) adopt() {
	e.t.Helper()
	if _, err := e.m.Adopt(context.Background(), "admin"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) until(what string, ok func() bool) {
	e.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if ok() {
			return
		}
	}
	s := e.status()
	e.t.Fatalf("timed out waiting: %s (operation %+v)", what, s.Operation)
}

// ended waits for the operation's end, including giving the lock back.
func (e *env) ended() *Operation {
	e.t.Helper()
	e.until("the operation ends", func() bool {
		o := e.status().Operation
		return o != nil && o.State != OpRunning && e.lock.Holder() == ""
	})
	return e.status().Operation
}

func (e *env) actions() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, a := range e.audit {
		out = append(out, a.action)
	}
	return out
}

func codes(rs []Reason) []string {
	out := []string{}
	for _, r := range rs {
		out = append(out, r.Code)
	}
	return out
}

func issueCodes(s *Status) []string {
	out := []string{}
	for _, i := range s.Issues {
		out = append(out, i.Code)
	}
	return out
}

func refusedWith(t *testing.T, err error, code string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Reason.Code != code {
		t.Fatalf("want a refusal %q, got %v", code, err)
	}
}
