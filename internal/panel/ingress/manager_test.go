package ingress

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/georouting"
	"github.com/evumi/berth/internal/panel/moe"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/waf"
)

// noIngressNodes simulates the scheduler's view during a promotion: the candidate has
// Ingress=false while preparing, so it is never a member of IngressNodes even though it is
// online and connected.
type noIngressNodes struct{}

func (noIngressNodes) IngressNodes(context.Context) ([]core.Node, error) { return nil, nil }

// passthroughKeys treats the ciphertext as plaintext; route rendering only needs *a* key.
type passthroughKeys struct{}

func (passthroughKeys) OpenCertKey(_ string, c, _ []byte) ([]byte, error) { return c, nil }

// failRoutesSender fails every ApplyRoutes push with a hard error (not ErrUnconfirmed), like an
// agent that rejects the config.
type failRoutesSender struct{ reason string }

func (f failRoutesSender) Send(_ context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if m.GetRoutes() != nil {
		return &agentpb.CommandResult{Ok: false, Error: f.reason}, nil
	}
	return &agentpb.CommandResult{Ok: true}, nil
}

type fakeAgents struct {
	commands      []string
	supported     bool
	commitError   bool
	failResetOnce bool // the next Reset_ send fails once, like a disconnected agent
	commitApplies bool // a commit whose send fails still took effect on the agent
	// committed: the agent applied a commit whose ACK was lost; like the real one it then
	// refuses every reset and says so.
	committed bool
	hb        *agentpb.Heartbeat

	// health answers CheckHealth for a backend address (nil: healthy); dialled records the
	// addresses the candidate's agent was asked to check, in order of arrival.
	hmu     sync.Mutex
	health  func(addr string) (*agentpb.CommandResult, error)
	dialled []string
}

func (f *fakeAgents) dials() []string {
	f.hmu.Lock()
	defer f.hmu.Unlock()
	return append([]string(nil), f.dialled...)
}

func (f *fakeAgents) Connected(string) bool { return true }
func (f *fakeAgents) Capabilities(string) agentsrv.Capabilities {
	return agentsrv.Capabilities{IngressUpgrade: f.supported, PanelRelay: true}
}
func (f *fakeAgents) LastHeartbeat(string) (*agentpb.Heartbeat, bool) { return f.hb, true }
func (f *fakeAgents) GeoStatus(string) ([]byte, bool)                 { return nil, false }
func (f *fakeAgents) Send(_ context.Context, _ string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if h := msg.GetHealth(); h != nil {
		f.hmu.Lock()
		f.dialled = append(f.dialled, h.GetBackendAddr())
		health := f.health
		f.hmu.Unlock()
		if health != nil {
			return health(h.GetBackendAddr())
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Healthy: true}}}, nil
	}
	if r := msg.GetConfigureIngress(); r != nil {
		switch {
		case r.GetReset_():
			if f.failResetOnce {
				f.failResetOnce = false
				return nil, errors.New("agent disconnected")
			}
			if f.committed {
				f.commands = append(f.commands, "reset-refused")
				return &agentpb.CommandResult{Error: "committed ingress cannot be reset by a rollback", IngressCommitted: true}, nil
			}
			f.commands = append(f.commands, "reset")
		case r.Commit:
			if f.commitError {
				// The commit reached the agent; only its acknowledgement was lost.
				f.committed = f.committed || f.commitApplies
				return nil, errors.New("commit connection lost")
			}
			f.commands = append(f.commands, "commit")
		case r.Public:
			f.commands = append(f.commands, "open")
		default:
			f.commands = append(f.commands, "prepare")
		}
	}
	return &agentpb.CommandResult{Ok: true}, nil
}
func fixture(t *testing.T) (*Manager, *memstore.Store, *fakeAgents) {
	t.Helper()
	ctx := context.Background()
	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "o1", Slug: "harbor"}, "owner", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "worker", Worker: true, Builder: true, PublicIP: "203.0.113.10", Version: "v0.0.64"}); err != nil {
		t.Fatal(err)
	}
	a := &fakeAgents{supported: true, hb: &agentpb.Heartbeat{Edge: &agentpb.EdgeStatus{Running: true}}}
	w := waf.New(waf.Config{Store: st, Agents: a})
	j := moe.New(moe.Config{Store: st, Agents: a})
	g := georouting.New(georouting.Config{Store: st, Agents: a})
	m := New(Config{Store: st, Agents: a, WAF: w, Moe: j, Geo: g, PanelHosts: func() []string { return []string{"panel.example.com"} }, ProbeHost: func() string { return "panel.example.com" }, BaseDomain: "preview.example.com", MeshSync: func(context.Context) error { a.commands = append(a.commands, "mesh"); return nil }, RefreshNode: func(context.Context, string) error { a.commands = append(a.commands, "routes"); return nil }})
	m.verify = func(_ context.Context, n core.Node) error {
		if n.Ingress || n.IngressPhase != "verifying" {
			t.Fatal("activated before public verification")
		}
		a.commands = append(a.commands, "probe")
		return nil
	}
	return m, st, a
}
func TestPromotionOrderAndRestart(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(map[bool]string{false: "fresh", true: "resume"}[resume], func(t *testing.T) {
			m, st, a := fixture(t)
			ctx := context.Background()
			if err := m.Start(ctx, "worker"); err != nil {
				t.Fatal(err)
			}
			if err := m.Start(ctx, "worker"); !errors.Is(err, core.ErrConflict) {
				t.Fatal("duplicate promotion accepted")
			}
			if resume {
				if err := st.System().SetNodeIngressPhase(ctx, "worker", "preparing", "opening", ""); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.promote(ctx, "worker"); err != nil {
				t.Fatal(err)
			}
			want := []string{"prepare", "mesh", "routes", "open", "routes", "probe", "routes", "commit", "routes"}
			if !reflect.DeepEqual(a.commands, want) {
				t.Fatalf("order %v", a.commands)
			}
			n, _ := st.System().Node(ctx, "worker")
			if !n.Ingress || !n.Worker || !n.Builder || n.IngressPhase != "ready" {
				t.Fatalf("changed roles %+v", n)
			}
		})
	}
}
func TestRouteFailureNeverOpensIngress(t *testing.T) {
	m, st, a := fixture(t)
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	m.c.RefreshNode = func(context.Context, string) error { return errors.New("unconfirmed") }
	if err := m.promote(ctx, "worker"); err == nil {
		t.Fatal("accepted failed routes")
	}
	for _, cmd := range a.commands {
		if cmd == "open" || cmd == "probe" {
			t.Fatal("exposed unprepared ingress")
		}
	}
	n, _ := st.System().Node(ctx, "worker")
	if n.Ingress {
		t.Fatal("activated unprepared node")
	}
	v, err := m.View(ctx, "worker")
	if err != nil || len(v.Records) != 0 {
		t.Fatal("DNS instructions shown before readiness")
	}
}

// TestRouteFailureWithRealRefresherNeverOpensIngress reproduces the bug where a hard
// ApplyRoutes failure to a candidate node (Ingress still false while preparing) was swallowed
// by Refresher.dropDisconnected as an ordinary disconnect, because the candidate is never a
// member of IngressNodes. RefreshNode must surface the failure so the manager never reaches
// "opening".
func TestRouteFailureWithRealRefresherNeverOpensIngress(t *testing.T) {
	m, st, a := fixture(t)
	ctx := context.Background()
	if err := m.Start(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	r := routing.NewRefresher(st, failRoutesSender{reason: "traefik rejected the config"}, noIngressNodes{}, passthroughKeys{}, routing.Options{}, nil)
	m.c.RefreshNode = r.RefreshNode
	err := m.promote(ctx, "worker")
	if err == nil {
		t.Fatal("accepted a swallowed route failure")
	}
	for _, cmd := range a.commands {
		if cmd == "open" || cmd == "probe" || cmd == "commit" {
			t.Fatal("exposed unprepared ingress after a route failure")
		}
	}
	n, _ := st.System().Node(ctx, "worker")
	if n.Ingress || n.IngressPhase == "opening" {
		t.Fatalf("reached opening despite route failure: %+v", n)
	}
}

// TestWAFNodeErrorSurfacesIntoPhaseMessage reproduces the gap where a disqualifying WAF problem
// (here: the node's agent version does not match the panel release) never reached the operator
// except as the generic "ingress components did not become ready" timeout: plugins() must pull
// the real cause from waf.Manager and persist it as the phase message as soon as it is known.
func TestWAFNodeErrorSurfacesIntoPhaseMessage(t *testing.T) {
	m, st, _ := fixture(t)
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	if err := st.System().SetNodeIngressPhase(ctx, "worker", "preparing", "plugins", ""); err != nil {
		t.Fatal(err)
	}
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	if err := m.c.WAF.Put(ctx, p); err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go m.c.WAF.Run(wctx)
	deadline := time.Now().Add(2 * time.Second)
	for m.c.WAF.NodeError("worker") == "" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if m.c.WAF.NodeError("worker") == "" {
		t.Fatal("WAF never recorded a node error; test setup is stale")
	}
	_, ready, err := m.plugins(ctx, "worker")
	if err != nil || ready {
		t.Fatalf("accepted a disqualified WAF node: ready=%v err=%v", ready, err)
	}
	n, _ := st.System().Node(ctx, "worker")
	if !strings.Contains(n.IngressError, "upgrade this agent") {
		t.Fatalf("WAF node error did not reach the ingress phase message: %+v", n)
	}
}
func TestPromotionWaitsForEnabledPlugins(t *testing.T) {
	m, _, a := fixture(t)
	ctx := context.Background()
	// Use the manager's public settings API so this test follows the persisted key.
	if err := m.c.Moe.Put(ctx, moe.Settings{Enabled: true, CPU: 1, MemoryMB: 128}); err != nil {
		t.Fatal(err)
	}
	a.hb.MoeStatusJson = []byte(`{"state":"running","version":"v0.0.63","isolated":true}`)
	_, ready, err := m.plugins(ctx, "worker")
	if err != nil || ready {
		t.Fatalf("accepted old plugin: %v %v", ready, err)
	}
	a.hb.MoeStatusJson = []byte(`{"state":"running","version":"v0.0.64","isolated":true}`)
	_, ready, err = m.plugins(ctx, "worker")
	if err != nil || !ready {
		t.Fatalf("refused ready plugin: %v %v", ready, err)
	}
}
func TestStartRejectsLegacyAndPrivateAddress(t *testing.T) {
	m, st, a := fixture(t)
	ctx := context.Background()
	a.supported = false
	if err := m.Start(ctx, "worker"); !errors.Is(err, core.ErrInvalid) {
		t.Fatal(err)
	}
	a.supported = true
	n, _ := st.System().Node(ctx, "worker")
	n.PublicIP = "127.0.0.1"
	_ = st.System().UpsertNode(ctx, n)
	if err := m.Start(ctx, "worker"); !errors.Is(err, core.ErrInvalid) {
		t.Fatal(err)
	}
}

// TestStartRejectsProbeHostNotADeclaredPanelHostname covers the gap where ProbeHost could be an
// IP literal or a hostname never issued a panel certificate: Start must fail fast on it instead
// of opening the public listener and only discovering the problem when verification probes it.
func TestStartRejectsProbeHostNotADeclaredPanelHostname(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe string
	}{
		{"ip literal", "203.0.113.10"},
		{"ipv6 literal", "2001:db8::1"},
		{"not a panel hostname", "attacker.example.com"},
		{"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, _ := fixture(t)
			ctx := context.Background()
			m.c.ProbeHost = func() string { return tc.probe }
			if err := m.Start(ctx, "worker"); !errors.Is(err, core.ErrInvalid) {
				t.Fatalf("accepted probe host %q: %v", tc.probe, err)
			}
		})
	}
}

func TestValidHostRejectsIPLiterals(t *testing.T) {
	for host, want := range map[string]bool{
		"panel.example.com": true,  // ordinary DNS name
		"a.b":               true,  // short but syntactically a DNS name
		"203.0.113.10":      false, // IPv4 literal: every label is numeric, but it parses as an IP
		"198.51.100.0":      false, // same, a different address
	} {
		if got := validHost(host); got != want {
			t.Errorf("validHost(%q) = %v, want %v", host, got, want)
		}
	}
}

type resolver map[string][]netip.Addr

func (r resolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if strings.Contains(host, "preview.example.com") {
		return []netip.Addr{netip.MustParseAddr("203.0.113.11")}, nil
	}
	return r[host], nil
}
func TestDNSIncludesDeployedDomainsAndChecksTarget(t *testing.T) {
	m, st, _ := fixture(t)
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	if err := m.promote(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, org, host string
		public, live  bool
		source        core.SourceType
	}{
		{"app", "o1", "app.example.com", true, true, core.SourceImage},
		{"other", "o2", "shop.example.net", true, true, core.SourceImage},
		{"internal", "o1", "internal.example.com", false, true, core.SourceImage},
		{"db", "o1", "db.example.com", true, true, core.SourceDatabase},
		{"undeployed", "o1", "empty.example.com", true, false, core.SourceImage},
	} {
		os := st.Org(tc.org)
		if err := os.CreateService(ctx, &core.Service{ID: tc.id, Public: tc.public, Port: 8080, Source: core.Source{Type: tc.source}}); err != nil {
			t.Fatal(err)
		}
		if err := os.CreateDomain(ctx, &core.Domain{ID: tc.id, ServiceID: tc.id, EnvironmentID: "prod", Hostname: tc.host}); err != nil {
			t.Fatal(err)
		}
		if tc.live {
			if err := os.CreateDeployment(ctx, &core.Deployment{ID: tc.id, ServiceID: tc.id, EnvironmentID: "prod", Status: core.DeployLive}); err != nil {
				t.Fatal(err)
			}
		}
	}
	v, err := m.CheckDNS(ctx, "worker", resolver{"panel.example.com": {netip.MustParseAddr("203.0.113.10")}, "app.example.com": {netip.MustParseAddr("104.16.1.2")}, "shop.example.net": {netip.MustParseAddr("203.0.113.11")}})
	if err != nil {
		t.Fatal(err)
	}
	got, blocked := map[string]string{}, map[string]string{}
	for _, r := range v.Records {
		got[r.Host] = r.State
	}
	for _, r := range v.Blocked {
		got[r.Host] = r.State
		blocked[r.Host] = r.Backend
	}
	want := map[string]string{"panel.example.com": "points_to_node", "*.harbor.preview.example.com": "other_target", "app.example.com": "cloudflare_proxy", "shop.example.net": "other_target"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("records %+v", got)
	}
	// The deployed hostnames have no routed instance yet, so nothing serves them from this
	// node: they are listed, DNS-checked, but blocked rather than offered.
	if !reflect.DeepEqual(blocked, map[string]string{"app.example.com": core.IngressUnchecked, "shop.example.net": core.IngressUnchecked}) || v.Summary.Blocked != 2 || v.Summary.Switchable != 2 {
		t.Fatalf("blocked %+v summary %+v", blocked, v.Summary)
	}
}

// recorder captures every host a resolver was actually asked to look up, so the test can
// compare it against the host shown in the record's own displayed check_command.
type recorder struct {
	resolver
	mu    sync.Mutex
	hosts map[string][]string
}

func (r *recorder) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	r.mu.Lock()
	if r.hosts == nil {
		r.hosts = map[string][]string{}
	}
	r.hosts[host] = append(r.hosts[host], host)
	r.mu.Unlock()
	return r.resolver.LookupNetIP(ctx, network, host)
}

// TestWildcardCheckQueriesTheDisplayedCommandsName reproduces the mismatch where the wildcard
// check_command shown to the operator named one random host (underscore stripped) while
// CheckDNS actually queried a different one (underscore kept): an operator who copy-pasted the
// displayed dig command would be verifying a different record than the one the automated check
// just reported on.
func TestWildcardCheckQueriesTheDisplayedCommandsName(t *testing.T) {
	m, _, _ := fixture(t)
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	if err := m.promote(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{resolver: resolver{"panel.example.com": {netip.MustParseAddr("203.0.113.10")}}}
	v, err := m.CheckDNS(ctx, "worker", rec)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range v.Records {
		if r.Host != "*.harbor.preview.example.com" {
			continue
		}
		found = true
		shown := lookupName(r.CheckCommand, r.Host)
		if strings.Contains(shown, "_") {
			t.Fatalf("displayed check name has an underscore: %q", shown)
		}
		if _, queried := rec.hosts[shown]; !queried {
			t.Fatalf("CheckDNS queried a different name than the displayed command %q; queried %v", shown, rec.hosts)
		}
	}
	if !found {
		t.Fatal("wildcard preview record missing")
	}
}

func TestPublicProbeFailureRollsBack(t *testing.T) {
	m, st, a := fixture(t)
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	m.verify = func(context.Context, core.Node) error { return errors.New("probe failed") }
	if err := m.promote(ctx, "worker"); err == nil {
		t.Fatal("accepted failed probe")
	}
	n, _ := st.System().Node(ctx, "worker")
	if n.Ingress || n.IngressPhase != "failed" || n.IngressError != "probe failed" {
		t.Fatalf("stranded public node: %+v", n)
	}
	if a.commands[len(a.commands)-1] != "reset" {
		t.Fatal("did not close public ingress")
	}
}

// TestRollbackRetriesAfterSendFailure covers "disconnected rollback attempts retry"
// (ARCHITECTURE.md): a reset send that fails (a disconnected agent) must leave the node in
// "rolling_back" so the next attempt (Run's dedicated case) retries it, rather than stranding
// the node or forcing it straight to "failed" without closing the agent side.
func TestRollbackRetriesAfterSendFailure(t *testing.T) {
	m, st, a := fixture(t)
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	a.failResetOnce = true
	if err := m.rollback(ctx, "worker", "probe failed"); err == nil {
		t.Fatal("accepted a failed reset send")
	}
	n, _ := st.System().Node(ctx, "worker")
	if n.IngressPhase != "rolling_back" {
		t.Fatalf("did not stay rolling_back for a retry: %+v", n)
	}
	if err := m.rollback(ctx, "worker", "probe failed"); err != nil {
		t.Fatal(err)
	}
	n, _ = st.System().Node(ctx, "worker")
	if n.IngressPhase != "failed" {
		t.Fatalf("rollback did not complete after retry: %+v", n)
	}
}

// slowLookup blocks the first lookup it receives until release closes, signaling started once
// it is in flight, so a test can reliably overlap a second CheckDNS call with it.
type slowLookup struct {
	release <-chan struct{}
	started chan struct{}
}

func (s slowLookup) LookupNetIP(ctx context.Context, _, _ string) ([]netip.Addr, error) {
	select {
	case s.started <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return nil, nil
}

// TestCheckDNSSingleFlight covers the 409 single-flight guard: a second CheckDNS call while one
// is still resolving is rejected instead of running two resolution passes concurrently.
func TestCheckDNSSingleFlight(t *testing.T) {
	m, _, _ := fixture(t)
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	if err := m.promote(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	slow := slowLookup{release: release, started: make(chan struct{}, 1)}
	done := make(chan error, 1)
	go func() { _, err := m.CheckDNS(ctx, "worker", slow); done <- err }()
	select {
	case <-slow.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first check never started resolving")
	}
	if _, err := m.CheckDNS(ctx, "worker", resolver{}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second concurrent check not rejected: %v", err)
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first check never finished")
	}
}

// TestRunResumesPersistedPhases drives the real Run loop (not the inner methods directly) over
// a node resuming mid-promotion ("preparing", as a panel restart would leave it) and a node
// resuming "rolling_back" (an interrupted rollback), checking Run's phase-to-method dispatch
// switch and its error handling end to end.
func TestRunResumesPersistedPhases(t *testing.T) {
	m, st, _ := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := m.Start(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "rb", Worker: true, PublicIP: "203.0.113.20", Version: "v0.0.64"}); err != nil {
		t.Fatal(err)
	}
	if err := st.System().SetNodeIngressPhase(ctx, "rb", "", "preparing", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.System().SetNodeIngressPhase(ctx, "rb", "preparing", "rolling_back", "probe failed before restart"); err != nil {
		t.Fatal(err)
	}
	go m.Run(ctx)
	deadline := time.Now().Add(12 * time.Second)
	for {
		worker, _ := st.System().Node(ctx, "worker")
		rb, _ := st.System().Node(ctx, "rb")
		if worker.IngressPhase == "ready" && rb.IngressPhase == "failed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Run did not resolve both resumed nodes in time: worker=%+v rb=%+v", worker, rb)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
func TestActivationRecoversAfterCommitFailure(t *testing.T) {
	m, st, a := fixture(t)
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	a.commitError = true
	if err := m.promote(ctx, "worker"); err == nil {
		t.Fatal("accepted missing commit ACK")
	}
	n, _ := st.System().Node(ctx, "worker")
	// Not an ingress member yet: the flag waits for the acknowledged commit.
	if n.Ingress || n.IngressPhase != "activating" {
		t.Fatalf("activating node state: %+v", n)
	}
	a.commitError = false
	if err := m.activate(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	n, _ = st.System().Node(ctx, "worker")
	if n.IngressPhase != "ready" || !n.Ingress {
		t.Fatalf("activation did not resume: %+v", n)
	}
}

// TestRunClearsActivationErrorOnSuccess drives the same sequence through Run's per-node
// attempt (m.attempt), not direct method calls: a transient commit failure persists
// ingress_error while staying in "activating" (so the UI's retrying note has something to
// show), and the next successful attempt clears it rather than leaving a stale message behind
// once the node reaches "ready".
func TestRunClearsActivationErrorOnSuccess(t *testing.T) {
	m, st, a := fixture(t)
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	a.commitError = true
	if err := m.promote(ctx, "worker"); err == nil {
		t.Fatal("accepted missing commit ACK")
	}
	n, _ := st.System().Node(ctx, "worker")
	if n.IngressPhase != "activating" || n.Ingress {
		t.Fatalf("expected stuck activating: %+v", n)
	}
	m.attempt(ctx, *n)
	n, _ = st.System().Node(ctx, "worker")
	if n.IngressPhase != "activating" || n.IngressError == "" {
		t.Fatalf("expected a persisted retrying error: %+v", n)
	}
	a.commitError = false
	m.attempt(ctx, *n)
	n, _ = st.System().Node(ctx, "worker")
	if n.IngressPhase != "ready" || n.IngressError != "" || !n.Ingress {
		t.Fatalf("stale error after recovery: %+v", n)
	}
}

// TestActivationRetryBudgetRollsBack reproduces the unbounded retry: a node stuck in
// "activating" (commit never acknowledged) must eventually be rolled back to "failed",
// instead of retrying forever. It never carried the ingress flag meanwhile.
func TestActivationRetryBudgetRollsBack(t *testing.T) {
	m, st, a := fixture(t)
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	a.commitError = true
	if err := m.promote(ctx, "worker"); err == nil {
		t.Fatal("accepted missing commit ACK")
	}
	n, _ := st.System().Node(ctx, "worker")
	if n.IngressPhase != "activating" || n.Ingress {
		t.Fatalf("expected stuck activating: %+v", n)
	}
	fake := time.Now()
	m.now = func() time.Time { return fake }
	for i := 0; i < 100; i++ {
		n, _ = st.System().Node(ctx, "worker")
		if n.IngressPhase != "activating" {
			break
		}
		m.attempt(ctx, *n)
		fake = fake.Add(5 * time.Second)
	}
	n, _ = st.System().Node(ctx, "worker")
	if n.IngressPhase != "failed" || n.Ingress {
		t.Fatalf("did not bound activation retries: %+v", n)
	}
	if n.IngressError == "" {
		t.Fatal("missing rollback reason")
	}
	if a.commands[len(a.commands)-1] != "reset" {
		t.Fatal("did not close the public listener on rollback")
	}
}

func TestPreflightRejectsBeforePreparingAndClosesResumedProbe(t *testing.T) {
	m, st, a := fixture(t)
	ctx := context.Background()
	m.c.Preflight = func(context.Context, core.Node) error { return core.ErrInvalid }
	if err := m.Start(ctx, "worker"); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("start: %v", err)
	}
	n, _ := st.System().Node(ctx, "worker")
	if n.IngressPhase != "" || len(a.commands) != 0 {
		t.Fatal("invalid preflight started preparation")
	}
	_ = st.System().SetNodeIngressPhase(ctx, "worker", "", "verifying", "")
	if err := m.promote(ctx, "worker"); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("resume: %v", err)
	}
	n, _ = st.System().Node(ctx, "worker")
	if n.IngressPhase != "failed" || !reflect.DeepEqual(a.commands, []string{"reset"}) {
		t.Fatalf("public probe left open: %+v %v", n, a.commands)
	}
}

// A commit that took effect on the agent while its acknowledgement was lost for longer than
// the activation budget: the rollback's reset is refused for good, so the promotion must go
// back to activating and finish, not stay "rolling back" with every button disabled.
func TestRollbackOfACommittedAgentFinishesTheActivation(t *testing.T) {
	m, st, a := fixture(t)
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	a.commitError, a.commitApplies = true, true
	if err := m.promote(ctx, "worker"); err == nil {
		t.Fatal("accepted missing commit ACK")
	}
	fake := time.Now()
	m.now = func() time.Time { return fake }
	refused := func() bool { return slices.Contains(a.commands, "reset-refused") }
	for i := 0; i < 60 && !refused(); i++ {
		n, _ := st.System().Node(ctx, "worker")
		m.attempt(ctx, *n)
		fake = fake.Add(5 * time.Second)
	}
	if !refused() {
		t.Fatal("the activation budget never led to a rollback")
	}
	n, _ := st.System().Node(ctx, "worker")
	if n.IngressPhase != "activating" || n.Ingress {
		t.Fatalf("after the refused reset: %+v (commands %v)", n, a.commands)
	}
	// The agent is reachable again: the idempotent commit is acknowledged and the node is ready.
	a.commitError = false
	for i := 0; i < 10 && !n.Ingress; i++ {
		m.attempt(ctx, *n)
		n, _ = st.System().Node(ctx, "worker")
	}
	if !n.Ingress || n.IngressPhase != "ready" {
		t.Fatalf("the committed node never became ready: %+v (commands %v)", n, a.commands)
	}
	if slices.Contains(a.commands, "reset") {
		t.Fatalf("a committed agent was reset: %v", a.commands)
	}
}

type lookupFunc func(ctx context.Context, host string) ([]netip.Addr, error)

func (f lookupFunc) LookupNetIP(ctx context.Context, _, host string) ([]netip.Addr, error) {
	return f(ctx, host)
}

// The overall DNS state comes from every record: a failed lookup or a record the check never
// reached is no answer, so it is neither "missing" nor part of a passing conclusion.
func TestCheckDNSOverallStateFromEveryRecord(t *testing.T) {
	m, _, _ := fixture(t)
	ctx := context.Background()
	_ = m.Start(ctx, "worker")
	if err := m.promote(ctx, "worker"); err != nil {
		t.Fatal(err)
	}
	node := []netip.Addr{netip.MustParseAddr("203.0.113.10")}
	states := func(v *View) map[string]string {
		got := map[string]string{}
		for _, r := range append(append([]Record{}, v.Records...), v.Blocked...) {
			host := r.Host
			if strings.HasPrefix(host, "*.") {
				host = "wildcard"
			}
			got[host] = r.State
		}
		return got
	}
	v, err := m.View(ctx, "worker")
	if err != nil {
		t.Fatal(err)
	}
	if v.DNS.State != DNSOverallUnchecked || v.DNS.Total != 2 || v.DNS.Unchecked != 2 {
		t.Fatalf("view before any check: %+v", v.DNS)
	}
	for _, tc := range []struct {
		name   string
		lookup lookupFunc
		states map[string]string
		want   DNSSummary
	}{
		{"every record points here", func(context.Context, string) ([]netip.Addr, error) { return node, nil },
			map[string]string{"panel.example.com": "points_to_node", "wildcard": "points_to_node"},
			DNSSummary{State: DNSOverallPointing, Total: 2, PointsToNode: 2}},
		{"a failed lookup is not a missing record", func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "panel.example.com" {
				return node, nil
			}
			return nil, &net.DNSError{Err: "server misbehaving", Name: host, IsTemporary: true}
		}, map[string]string{"panel.example.com": "points_to_node", "wildcard": "lookup_failed"},
			DNSSummary{State: DNSOverallIncomplete, Total: 2, PointsToNode: 1, LookupFailed: 1}},
		{"a name that does not exist is missing", func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "panel.example.com" {
				return node, nil
			}
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}, map[string]string{"panel.example.com": "points_to_node", "wildcard": "missing"},
			DNSSummary{State: DNSOverallMismatch, Total: 2, PointsToNode: 1, Missing: 1}},
		{"a proxied record is not proof of the origin", func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "panel.example.com" {
				return node, nil
			}
			return []netip.Addr{netip.MustParseAddr("104.16.1.2")}, nil
		}, map[string]string{"panel.example.com": "points_to_node", "wildcard": "cloudflare_proxy"},
			DNSSummary{State: DNSOverallProxied, Total: 2, PointsToNode: 1, Proxy: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := m.CheckDNS(ctx, "worker", tc.lookup)
			if err != nil {
				t.Fatal(err)
			}
			if got := states(v); !reflect.DeepEqual(got, tc.states) {
				t.Fatalf("states %+v, want %+v", got, tc.states)
			}
			if v.DNS != tc.want {
				t.Fatalf("summary %+v, want %+v", v.DNS, tc.want)
			}
		})
	}
	t.Run("a record the check did not reach stays unchecked", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		v, err := m.CheckDNS(cctx, "worker", lookupFunc(func(context.Context, string) ([]netip.Addr, error) {
			t.Error("looked up after the check ran out of time")
			return node, nil
		}))
		if err != nil {
			t.Fatal(err)
		}
		if want := (DNSSummary{State: DNSOverallUnchecked, Total: 2, Unchecked: 2}); v.DNS != want {
			t.Fatalf("summary %+v, want %+v", v.DNS, want)
		}
	})
	t.Run("checked and unreached records together are incomplete", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		var once sync.Once
		v, err := m.CheckDNS(cctx, "worker", lookupFunc(func(lctx context.Context, _ string) ([]netip.Addr, error) {
			first := false
			once.Do(func() { first = true })
			if first {
				cancel()
				return node, nil
			}
			<-lctx.Done()
			return nil, lctx.Err()
		}))
		if err != nil {
			t.Fatal(err)
		}
		if v.DNS.State != DNSOverallIncomplete || v.DNS.PointsToNode != 1 || v.DNS.LookupFailed+v.DNS.Unchecked != 1 {
			t.Fatalf("summary %+v", v.DNS)
		}
	})
}
