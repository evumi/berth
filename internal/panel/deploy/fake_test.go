package deploy

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

var errOffline = errors.New("node is not connected")

type sent struct {
	node string
	msg  *agentpb.PanelMessage
}

// fakeAgents simulates agents: every command succeeds unless hook says otherwise.
type fakeAgents struct {
	t *testing.T

	mu      sync.Mutex
	log     []sent
	port    int
	subs    map[string][]chan *agentpb.LogChunk
	running map[string]bool // container id -> running
	// primaries: containers started as or promoted to a database primary.
	primaries   map[string]bool
	tlsPrints   map[string]string // container: BERTH_EXTERNAL_TLS_FINGERPRINT it started with
	legacyBuild map[string]bool   // agents that did not advertise preview cache isolation
	offline     map[string]bool
	notIsolated map[string]string // node -> why its container network isolation is not enforced
	// hook may answer a command itself (handled=true).
	hook func(node string, m *agentpb.PanelMessage) (res *agentpb.CommandResult, err error, handled bool)
	// onRoutes observes the store at each ApplyRoutes.
	onRoutes func()
	// unconfirmed makes ApplyRoutes answer like an agent whose Traefik did not catch up.
	unconfirmed bool
	// nodes, when set, makes a started container publish on its node's backend IP (what an
	// agent started with --backend-ip reports); a node without one publishes on loopback.
	nodes store.SystemStore
	// imageVolumes is what a started container reports as the image's uncovered VOLUME paths;
	// oldUserAgent makes the agent behave like one that predates RunContainer.user.
	imageVolumes []string
	oldUserAgent bool
	// disk is each node's heartbeat disk (total, free MiB); a node not listed reports none.
	disk map[string][2]int
}

func newFakeAgents(t *testing.T) *fakeAgents {
	return &fakeAgents{t: t, port: 32000, subs: map[string][]chan *agentpb.LogChunk{}, running: map[string]bool{}, offline: map[string]bool{}, primaries: map[string]bool{}, tlsPrints: map[string]string{}}
}

func (f *fakeAgents) setHook(h func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool)) {
	f.mu.Lock()
	f.hook = h
	f.mu.Unlock()
}

func (f *fakeAgents) setOnRoutes(h func()) {
	f.mu.Lock()
	f.onRoutes = h
	f.mu.Unlock()
}

func (f *fakeAgents) Subscribe(id string) (<-chan *agentpb.LogChunk, func()) {
	ch := make(chan *agentpb.LogChunk, 100)
	f.mu.Lock()
	f.subs[id] = append(f.subs[id], ch)
	f.mu.Unlock()
	return ch, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		list := f.subs[id]
		for i, c := range list {
			if c == ch {
				f.subs[id] = append(list[:i], list[i+1:]...)
			}
		}
	}
}

func (f *fakeAgents) emit(id string, c *agentpb.LogChunk) {
	c.StreamId = id
	f.mu.Lock()
	subs := append([]chan *agentpb.LogChunk(nil), f.subs[id]...)
	f.mu.Unlock()
	for _, s := range subs {
		s <- c
	}
}

func okRes(m *agentpb.PanelMessage) *agentpb.CommandResult {
	return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true}
}

func (f *fakeAgents) runUser(u string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.oldUserAgent {
		return ""
	}
	return u
}

func (f *fakeAgents) imageVolumesCopy() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.imageVolumes...)
}

func (f *fakeAgents) Send(ctx context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if m.RequestId == "" {
		m.RequestId = newID("req_")
	}
	f.mu.Lock()
	f.log = append(f.log, sent{node, m})
	if r := m.GetRun(); r != nil && r.GetEnv()["BERTH_ROLE"] == "primary" {
		f.primaries["ctr-"+r.GetInstanceId()] = true
	}
	if r := m.GetRun(); r != nil {
		f.tlsPrints["ctr-"+r.GetInstanceId()] = r.GetEnv()["BERTH_EXTERNAL_TLS_FINGERPRINT"]
	}
	off := f.offline[node]
	hook := f.hook
	f.mu.Unlock()
	if off {
		return nil, fmt.Errorf("node %s: %w", node, errOffline)
	}
	// The registry's refusal for an agent without Hello.service_config.
	if f.runUser("x") == "" && (m.GetRun().GetUser() != "" || m.GetRunJob().GetContainer().GetUser() != "") {
		return nil, errors.New("service config refused: upgrade this node agent to support config files, entrypoint and user overrides")
	}
	if hook != nil {
		if res, err, ok := hook(node, m); ok {
			return res, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res := okRes(m)
	switch c := m.Cmd.(type) {
	case *agentpb.PanelMessage_Run:
		f.mu.Lock()
		f.port++
		port := f.port
		id := "ctr-" + c.Run.InstanceId
		f.running[id] = true
		nodes := f.nodes
		f.mu.Unlock()
		var ext []int32
		for _, p := range c.Run.GetExternalPorts() {
			ext = append(ext, p.GetHostPort())
		}
		ip := "127.0.0.1"
		if nodes != nil {
			if n, err := nodes.Node(ctx, node); err == nil && n.BackendIP != "" {
				ip = n.BackendIP
			}
		}
		var extra []string
		for range c.Run.GetExtraPorts() {
			f.mu.Lock()
			f.port++
			extra = append(extra, fmt.Sprintf("%s:%d", ip, f.port))
			f.mu.Unlock()
		}
		res.Result = &agentpb.CommandResult_Run{Run: &agentpb.RunContainerResult{ContainerId: id, BackendAddr: fmt.Sprintf("%s:%d", ip, port), ExternalHostPorts: ext, ExtraBackendAddrs: extra,
			VerifiedWriter: c.Run.GetRequiredWriter(), ImageVolumes: f.imageVolumesCopy()}}
	case *agentpb.PanelMessage_Health:
		res.Result = &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Healthy: true}}
	case *agentpb.PanelMessage_DatabaseControl:
		// Replicas stream, promotions take; a member's role follows from the last promote.
		r := &agentpb.DatabaseControlResult{Role: "replica", Ready: true, Position: "0/3000060"}
		switch c.DatabaseControl.GetOp() {
		case "promote", "fence":
			r.Role = "primary"
		case "proxy_config":
			r = &agentpb.DatabaseControlResult{Position: databases.ProxyConfigVersion(c.DatabaseControl.GetKind())}
		case "proxy_activity":
			r = &agentpb.DatabaseControlResult{Ready: true, Position: "{}"}
		case "external_tls_config":
			f.mu.Lock()
			r = &agentpb.DatabaseControlResult{Position: f.tlsPrints[c.DatabaseControl.GetContainerId()]}
			f.mu.Unlock()
		case "external_tls_rotate":
			// Mirrors the real agent (agent/dbcontrol.externalTLSRotate): the fingerprint is the
			// sha256 of the leading CERTIFICATE PEM block(s) of the rotated file (redis's
			// server.pem has the private key appended; postgres/mysql's files do not), matching
			// tlsFingerprint(true, certPEM) so ensureProxies sees the hot-reloaded proxy as current.
			var files []*agentpb.ContainerFile
			_ = json.Unmarshal([]byte(c.DatabaseControl.GetPosition()), &files)
			fp := tlsFingerprint(true, string(leadingCertPEMForTest(rotatedCertFileContent(files, c.DatabaseControl.GetKind()))))
			f.mu.Lock()
			f.tlsPrints[c.DatabaseControl.GetContainerId()] = fp
			f.mu.Unlock()
			r = &agentpb.DatabaseControlResult{Position: fp, Ready: true}
		case "status":
			f.mu.Lock()
			if f.primaries[c.DatabaseControl.GetContainerId()] {
				r.Role = "primary"
			}
			f.mu.Unlock()
		}
		if c.DatabaseControl.GetOp() == "promote" {
			f.mu.Lock()
			if c.DatabaseControl.GetKind() == "mongodb" {
				for id := range f.primaries {
					f.primaries[id] = false
				}
			}
			f.primaries[c.DatabaseControl.GetContainerId()] = true
			f.mu.Unlock()
		}
		res.Result = &agentpb.CommandResult_DatabaseControl{DatabaseControl: r}
	case *agentpb.PanelMessage_Stop:
		f.mu.Lock()
		f.running[c.Stop.ContainerId] = false
		f.mu.Unlock()
	case *agentpb.PanelMessage_Remove:
		f.mu.Lock()
		if id := c.Remove.GetInstanceId(); id != "" {
			f.running["ctr-"+id] = false
		}
		if id := c.Remove.GetContainerId(); id != "" {
			f.running[id] = false
		}
		f.mu.Unlock()
	case *agentpb.PanelMessage_Build:
		f.emit(m.RequestId, &agentpb.LogChunk{Kind: agentpb.LogKind_LOG_KIND_BUILD, Data: []byte("step 1/2\n")})
		f.emit(m.RequestId, &agentpb.LogChunk{Kind: agentpb.LogKind_LOG_KIND_BUILD, Data: []byte("step 2/2\n"), Eof: true})
		res.Result = &agentpb.CommandResult_Build{Build: &agentpb.BuildResult{Image: c.Build.Image, CommitSha: "0123456789abcdef", CommitMessage: "fix", Builder: "dockerfile", Platform: c.Build.Platform}}
	case *agentpb.PanelMessage_Routes:
		f.mu.Lock()
		conf := !f.unconfirmed
		onRoutes := f.onRoutes
		f.mu.Unlock()
		if onRoutes != nil {
			onRoutes()
		}
		if !conf {
			res.Error = "Traefik did not show the services within 15s"
		}
		res.Result = &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: c.Routes.Version, Confirmed: conf}}
	case *agentpb.PanelMessage_Logs:
		go func() {
			f.emit(m.RequestId, &agentpb.LogChunk{InstanceId: c.Logs.InstanceId, Data: []byte("hello\nwor")})
			f.emit(m.RequestId, &agentpb.LogChunk{InstanceId: c.Logs.InstanceId, Data: []byte("ld\n"), Stderr: false})
			f.emit(m.RequestId, &agentpb.LogChunk{InstanceId: c.Logs.InstanceId, Data: []byte("oops\n"), Stderr: true, Eof: true})
		}()
	}
	return res, nil
}

// rotatedCertFileContent finds the server certificate file in an external_tls_rotate payload
// (tlsProxyFiles' naming per kind).
func rotatedCertFileContent(files []*agentpb.ContainerFile, kind string) []byte {
	name := map[string]string{"postgres": "server.crt", "mysql": "proxysql-cert.pem", "redis": "server.pem"}[kind]
	for _, f := range files {
		if strings.HasSuffix(f.GetPath(), "/"+name) {
			return f.GetContent()
		}
	}
	return nil
}

// leadingCertPEMForTest mirrors agent/dbcontrol.leadingCertPEM (duplicated rather than imported:
// deploy's tests simulate what the agent reports, they do not call into agent code).
func leadingCertPEMForTest(b []byte) []byte {
	rest := b
	for {
		block, r := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			break
		}
		rest = r
	}
	return b[:len(b)-len(rest)]
}

// cmds returns sent commands of one kind, e.g. "run".
func (f *fakeAgents) cmds(kind string) []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sent
	for _, s := range f.log {
		if cmdKind(s.msg) == kind {
			out = append(out, s)
		}
	}
	return out
}

func (f *fakeAgents) kinds() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.log {
		out = append(out, cmdKind(s.msg))
	}
	return out
}

func (f *fakeAgents) reset() {
	f.mu.Lock()
	f.log = nil
	f.mu.Unlock()
}

func cmdKind(m *agentpb.PanelMessage) string {
	switch m.Cmd.(type) {
	case *agentpb.PanelMessage_Run:
		return "run"
	case *agentpb.PanelMessage_Stop:
		return "stop"
	case *agentpb.PanelMessage_Remove:
		return "remove"
	case *agentpb.PanelMessage_Pull:
		return "pull"
	case *agentpb.PanelMessage_Build:
		return "build"
	case *agentpb.PanelMessage_Health:
		return "health"
	case *agentpb.PanelMessage_Routes:
		return "routes"
	case *agentpb.PanelMessage_Logs:
		return "logs"
	case *agentpb.PanelMessage_StopStream:
		return "stopstream"
	case *agentpb.PanelMessage_Network:
		return "network"
	case *agentpb.PanelMessage_RemoveVolumes:
		return "removevolumes"
	case *agentpb.PanelMessage_RemoveNetwork:
		return "removenetwork"
	case *agentpb.PanelMessage_DatabaseControl:
		return "dbcontrol"
	case *agentpb.PanelMessage_RecoverContainer:
		return "recover"
	}
	return "other"
}

type fakeSecrets struct{}

const secretValue = "hunter2-very-secret"
const buildSecret = "npm-build-secret-42"

func (fakeSecrets) Resolve(ctx context.Context, os store.OrgStore, env, svc string) (map[string]string, []string, error) {
	return map[string]string{"DB_PASSWORD": secretValue}, []string{secretValue}, nil
}
func (fakeSecrets) ResolveBuild(ctx context.Context, os store.OrgStore, env, svc string) (map[string]string, []string, error) {
	return map[string]string{"NPM_TOKEN": buildSecret}, []string{buildSecret}, nil
}
func (fakeSecrets) OpenCertKey(id string, c, n []byte) ([]byte, error) { return c, nil }
func (fakeSecrets) SealCertKey(id string, p []byte) ([]byte, []byte, error) {
	return p, make([]byte, 12), nil
}

type tenv struct {
	t       *testing.T
	st      store.Store
	secrets SecretResolver
	agents  *fakeAgents
	o       *Orchestrator
	cancel  context.CancelFunc
	done    chan struct{}
	reg     ImageRegistry // P1 multi-node tests set it, then restart
	org     string
	proj    string
	env     string
	dir     string
	hooks   Hooks
	tokens  GitTokenSource     // nil: StaticGitToken("ghp_tokenvalue123")
	edge    routing.EdgeSource // nil: no edge routes
	fw      *fakeForwarder     // nil: no agent forwarder information (every Redis keeps proxies)
	reserve bool               // placement holds CPU reservations against the store, as in production
	opts    []envOpt           // of the last start
	setup   []func(*Orchestrator)
	// wrap, when set, replaces the agents and router the orchestrator gets (the production
	// wrapper chain, see connected_chain_test.go).
	wrap func(e *tenv, a Agents, r Router) (Agents, Router)
}

type envOpt func(*Config)

func newTestEnv(t *testing.T, nodes int, opts ...envOpt) *tenv {
	t.Helper()
	st := memstore.New()
	ctx := context.Background()
	for i := 1; i <= nodes; i++ {
		// More than one node: every node is on the mesh and its containers publish on its
		// mesh address (an ingress node never dials a loopback backend of another node).
		ip := ""
		if nodes > 1 {
			ip = fmt.Sprintf("10.0.0.%d", i)
		}
		_ = st.System().UpsertNode(ctx, &core.Node{ID: fmt.Sprintf("node%d", i), Status: core.NodeOnline, Worker: true, Ingress: i == 1, MemoryMB: 8000, Runsc: i == 1, BackendIP: ip})
	}
	_ = st.System().CreateOrg(ctx, &core.Org{ID: "org1"}, "usr1", nil)
	env, _ := st.Org("org1").CreateProject(ctx, &core.Project{ID: "prj1"})
	e := &tenv{t: t, st: st, secrets: fakeSecrets{}, agents: newFakeAgents(t), org: "org1", proj: "prj1", env: env.ID, dir: t.TempDir()}
	e.agents.nodes = st.System()
	e.start(opts...)
	return e
}

// configure applies f before the orchestrator runs, as cmd/berth-panel does: its setters are not
// for a running one, whose loops read what they set.
func (e *tenv) configure(f func(*Orchestrator)) {
	e.t.Helper()
	e.stop()
	e.setup = append(e.setup, f)
	e.start(e.opts...)
}

func (e *tenv) start(opts ...envOpt) {
	e.opts = opts
	sched := scheduler.New(e.st.System(), e.agents)
	if e.reserve {
		sched.SetReservationStore(e.st)
	}
	router := routing.NewRefresher(e.st, e.agents, sched, e.secrets, routing.Options{}, nil)
	if e.edge != nil {
		router.SetEdge(e.edge)
	}
	cfg := Config{
		// The proxy passes, and the look for paused proxies when a deployment starts, add commands to
		// the ones a test counts: their own tests turn them on.
		ReadRouteInterval:     -1,
		RuntimeHealthInterval: -1, DataDir: e.dir, PollInterval: 20 * time.Millisecond, CancelPoll: 10 * time.Millisecond, RouteRetry: 10 * time.Millisecond,
		Sleep: func(ctx context.Context, d time.Duration) error { return ctx.Err() },
	}
	for _, f := range opts {
		f(&cfg)
	}
	var tokens GitTokenSource = StaticGitToken("ghp_tokenvalue123")
	if e.tokens != nil {
		tokens = e.tokens
	}
	var rt Router = router
	if e.fw != nil {
		rt = fwRouter{router, e.fw}
	}
	var agents Agents = e.agents
	if e.wrap != nil {
		agents, rt = e.wrap(e, agents, router)
	}
	o, err := New(cfg, Deps{Store: e.st, Agents: agents, Placer: sched, Router: rt, Secrets: e.secrets, Hooks: e.hooks, GitTokens: tokens, Registry: e.reg})
	if err != nil {
		e.t.Fatal(err)
	}
	// External access is TLS-only, so every agent here supports the certificate files. No base
	// domain/certificate source by default (platform-issuer tests set their own, see configure).
	o.SetExternalTLSDependencies(filesCapability(true), func(core.Node) string { return "198.51.100.1" }, "", nil)
	for _, f := range e.setup {
		f(o)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.o, e.cancel, e.done = o, cancel, make(chan struct{})
	go func() { _ = o.Run(ctx); close(e.done) }()
	e.t.Cleanup(e.stop)
	<-o.Loaded() // tests queue cleanup right away; Run's load of the persisted queue comes first

}

func (e *tenv) stop() {
	if e.cancel != nil {
		e.cancel()
		<-e.done
		e.cancel = nil
	}
}

func (e *tenv) service(id string, mut func(*core.Service)) *core.Service {
	s := &core.Service{ID: id, ProjectID: e.proj, Slug: strings.TrimPrefix(id, "svc_"), Port: 8080, Public: true,
		Source: core.Source{Type: core.SourceImage, Image: "nginx:1.27"}}
	if mut != nil {
		mut(s)
	}
	if err := e.st.Org(e.org).CreateService(context.Background(), s); err != nil {
		e.t.Fatal(err)
	}
	_ = e.st.Org(e.org).CreateDomain(context.Background(), &core.Domain{ID: "dom_" + id, ServiceID: id, EnvironmentID: e.env, Hostname: s.Slug + ".example.org"})
	return s
}

var (
	depSeq         int
	lastDepCreated time.Time
)

// depCreatedAt is now, nudged past the previous queued deployment so two queued in the same
// clock tick still sort in order. It is never ahead of the clock by more than that nudge: a
// deployment the orchestrator queues right after (stamped time.Now()) must sort as the newest.
func depCreatedAt() time.Time {
	now := time.Now()
	if !now.After(lastDepCreated) {
		now = lastDepCreated.Add(time.Nanosecond)
	}
	lastDepCreated = now
	return now
}

func (e *tenv) queue(svcID string, mut func(*core.Deployment)) *core.Deployment {
	depSeq++
	d := &core.Deployment{ID: fmt.Sprintf("dep_%03d", depSeq), ProjectID: e.proj, ServiceID: svcID, EnvironmentID: e.env,
		Status: core.DeployQueued, Trigger: "manual", CreatedAt: depCreatedAt()}
	if mut != nil {
		mut(d)
	}
	if err := e.st.Org(e.org).CreateDeployment(context.Background(), d); err != nil {
		e.t.Fatal(err)
	}
	e.o.Kick()
	return d
}

func (e *tenv) dep(id string) *core.Deployment {
	d, err := e.st.Org(e.org).Deployment(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return d
}

func (e *tenv) wait(id string, want core.DeployStatus) *core.Deployment {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		d := e.dep(id)
		if d.Status == want {
			// A run records a failed status, then its failure event (run.fail): callers that read
			// the events next would otherwise race it.
			if want == core.DeployFailed {
				for until := time.Now().Add(2 * time.Second); time.Now().Before(until) && !strings.Contains(e.events(id), "["+string(core.DeployFailed)+"]"); {
					time.Sleep(5 * time.Millisecond)
				}
			}
			return d
		}
		if d.Status.Terminal() && d.Status != want {
			e.t.Fatalf("deployment %s ended %s (%s), want %s; events:\n%s", id, d.Status, d.Error, want, e.events(id))
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("deployment %s stuck in %s, want %s; events:\n%s", id, e.dep(id).Status, want, e.events(id))
	return nil
}

// supersededStatus is the status of a deployment that the one which just went live replaces. A
// run marks itself live first and the previous deployment superseded right after, so a caller
// that has only waited for "live" would otherwise race that second write.
func (e *tenv) supersededStatus(id string) core.DeployStatus {
	e.t.Helper()
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
		if e.dep(id).Status == core.DeploySuperseded {
			break
		}
	}
	return e.dep(id).Status
}

// settle waits until no worker or background drain/route sync is running.
func (e *tenv) settle() {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		e.o.bg.Wait()
		e.o.mu.Lock()
		n := len(e.o.active)
		e.o.mu.Unlock()
		if n == 0 && e.o.bg.count() == 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	e.o.bg.Wait()
}

func (e *tenv) events(id string) string {
	evs, _ := e.st.Org(e.org).DeployEvents(context.Background(), id)
	var b strings.Builder
	for _, ev := range evs {
		fmt.Fprintf(&b, "  [%s] %s\n", ev.Status, ev.Message)
	}
	return b.String()
}

func (e *tenv) instances(depID string) []core.Instance {
	is, _ := e.st.Org(e.org).Instances(context.Background(), depID)
	return is
}

func (e *tenv) routed(svcID string) map[string]int {
	is, _ := e.st.Org(e.org).ServiceInstances(context.Background(), svcID, e.env)
	out := map[string]int{}
	for _, i := range is {
		if i.State == core.InstanceHealthy && i.Weight > 0 {
			out[i.DeploymentID] += 1
		}
	}
	return out
}

func (f *fakeAgents) Connected(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.offline[id]
}
func (f *fakeAgents) MemoryUsedMB(string) (int, bool) { return 0, false }
func (f *fakeAgents) DiskMB(id string) (int, int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.disk[id]
	return d[0], d[1], ok
}

func (f *fakeAgents) Isolation(id string) (bool, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	why, off := f.notIsolated[id]
	return !off, why
}
func (f *fakeAgents) PreviewBuildIsolation(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.offline[id] && !f.legacyBuild[id]
}
