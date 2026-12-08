package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

var update = flag.Bool("update", false, "rewrite golden files")

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	p := filepath.Join("testdata", name+".golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run with -update)", err)
	}
	if string(want) != string(got) {
		t.Fatalf("%s differs from golden:\n%s", name, got)
	}
}

func TestClient(t *testing.T) {
	f, srv := newFakeHeadscale(t)
	c, err := NewClient(srv.URL+"/", testAPIKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	u1, err := c.EnsureUser(ctx, "berth")
	if err != nil {
		t.Fatal(err)
	}
	u2, err := c.EnsureUser(ctx, "berth")
	if err != nil || u2.ID != u1.ID {
		t.Fatalf("second EnsureUser: %v %v", u2, err)
	}
	if users, _, _, _, _ := f.snapshot(); len(users) != 1 {
		t.Fatalf("users = %v", users)
	}

	if p, err := c.Policy(ctx); err != nil || p != "" {
		t.Fatalf("empty policy = %q, %v", p, err)
	}
	if err := c.SetPolicy(ctx, `{"tagOwners":{"tag:berth-worker":["berth@"]},"acls":[]}`); err != nil {
		t.Fatal(err)
	}
	if p, _ := c.Policy(ctx); !strings.Contains(p, "tag:berth-worker") {
		t.Fatalf("policy = %q", p)
	}
	if err := c.SetPolicy(ctx, "{not json"); err == nil {
		t.Fatal("invalid policy accepted")
	}

	exp := time.Now().Add(10 * time.Minute)
	k, err := c.CreatePreAuthKey(ctx, u1.ID, []string{TagWorker}, exp)
	if err != nil {
		t.Fatal(err)
	}
	if k.Key == "" || k.Reusable || k.Ephemeral || len(k.ACLTags) != 1 || k.Expiration.Unix() != exp.Unix() {
		t.Fatalf("key = %+v", k)
	}
	if _, err := c.CreatePreAuthKey(ctx, u1.ID, []string{"tag:unknown"}, exp); err == nil {
		t.Fatal("key with a tag missing from tagOwners")
	}

	ip, err := f.register(k.Key, "n1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.register(k.Key, "again"); err == nil {
		t.Fatal("one-time key reused")
	}
	nodes, err := c.ListNodes(ctx)
	if err != nil || len(nodes) != 1 || !nodes[0].HasIP(ip) || nodes[0].IPv4() != ip || !nodes[0].Online {
		t.Fatalf("nodes = %+v, %v", nodes, err)
	}
	if err := c.DeleteNode(ctx, nodes[0].ID); err != nil {
		t.Fatal(err)
	}
	var ae *APIError
	if err := c.DeleteNode(ctx, nodes[0].ID); !errors.As(err, &ae) || ae.Status != 404 {
		t.Fatalf("delete missing node: %v", err)
	}
	if err := c.DeleteNode(ctx, "../user"); err == nil {
		t.Fatal("path traversal in node id")
	}

	bad, _ := NewClient(srv.URL, "wrong-key", nil)
	_, err = bad.ListNodes(ctx)
	if !errors.As(err, &ae) || ae.Status != 401 || strings.Contains(err.Error(), "wrong-key") {
		t.Fatalf("unauthorized: %v", err)
	}
	if _, err := NewClient("ftp://x", "k", nil); err == nil {
		t.Fatal("ftp URL accepted")
	}
	if _, err := NewClient("https://u:p@x", "k", nil); err == nil {
		t.Fatal("URL with credentials accepted")
	}
}

// Ingress relays reach standby panels on tailnet addresses, and only those, on their port.
func TestRenderPolicyStandbyPanels(t *testing.T) {
	nodes := []PolicyNode{
		{ID: "ctl", IP: "100.64.0.1", Ingress: true, Worker: true, Control: true},
		{ID: "wrk", IP: "100.64.0.3", Worker: true},
	}
	got, err := RenderPolicy(nodes, PolicyOptions{StandbyPanels: []string{
		"http://100.64.0.9:7000", "https://100.64.0.10", "http://100.64.0.9:7000",
		"https://panel.example.com", "http://192.0.2.4:7000",
		"http://[fd7a:115c:a1e0::9]:7000", "http://[fd00::9]:7000",
	}})
	if err != nil {
		t.Fatal(err)
	}
	var doc policyDoc
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatal(err)
	}
	last := doc.ACLs[len(doc.ACLs)-1]
	if strings.Join(last.Src, ",") != "berth-ctl" || strings.Join(last.Dst, ",") != "berth-standby-100-64-0-10:443,berth-standby-100-64-0-9:7000,berth-standby-fd7a-115c-a1e0--9:7000" {
		t.Fatalf("standby rule: %+v", last)
	}
	// The tailnet IPv6 standby is opened too; a ULA outside Headscale's range is not.
	if doc.Hosts["berth-standby-100-64-0-9"] != "100.64.0.9/32" || doc.Hosts["berth-standby-fd7a-115c-a1e0--9"] != "fd7a:115c:a1e0::9/128" || len(doc.Hosts) != 6 {
		t.Fatalf("hosts: %v", doc.Hosts)
	}
}

func TestRenderPolicy(t *testing.T) {
	nodes := []PolicyNode{
		{ID: "node_wrk2", IP: "100.64.0.3", Worker: true},
		{ID: "node_ctl", IP: "100.64.0.1", Ingress: true, Worker: true, Control: true},
		{ID: "node_ing2", IP: "100.64.0.2", Ingress: true, Worker: true},
		{ID: "node_nomesh", IP: "127.0.0.1", Worker: true}, // not in the tailnet: left out
		{ID: "node_v6", IP: "fd7a:115c:a1e0::9", Worker: true},
	}
	opt := PolicyOptions{ControlPorts: []int{7001, 5000, 7001}, IngressControlPorts: []int{7000}}
	got, err := RenderPolicy(nodes, opt)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "policy-full", got)
	// Order of the input does not matter.
	rev := append([]PolicyNode(nil), nodes...)
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	again, _ := RenderPolicy(rev, opt)
	if string(again) != string(got) {
		t.Fatal("policy depends on input order")
	}
	var doc policyDoc
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatal(err)
	}
	// A pure worker reaches other workers' published range (east-west proxies) and the
	// control ports, nothing else: never the panel HTTP port, never a non-worker.
	for _, r := range doc.ACLs {
		for _, s := range r.Src {
			if s != "berth-node-wrk2" {
				continue
			}
			for _, d := range r.Dst {
				if d != "berth-control:5000,7001" && !strings.HasSuffix(d, ":32768-60999") {
					t.Fatalf("worker may reach %s", d)
				}
			}
		}
	}

	empty, err := RenderPolicy(nil, PolicyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "policy-empty", empty)
	if _, err := RenderPolicy(nil, PolicyOptions{PublishedPorts: "1-2,3"}); err == nil {
		t.Fatal("bad port range accepted")
	}
}

// fakeAgents answers JoinMesh like an agent running `tailscale up` against the fake Headscale.
type fakeAgents struct {
	hs *fakeHeadscale

	mu    sync.Mutex
	joins []*agentpb.JoinMesh
	fail  error
}

func (a *fakeAgents) Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	j := cmd.GetMesh()
	if j == nil {
		return &agentpb.CommandResult{Ok: true}, nil
	}
	a.mu.Lock()
	a.joins = append(a.joins, j)
	fail := a.fail
	a.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	ip, err := a.hs.register(j.GetAuthKey(), nodeID)
	if err != nil {
		return &agentpb.CommandResult{Error: "tailscale up: " + err.Error()}, nil
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Mesh{Mesh: &agentpb.MeshResult{MeshIp: ip, Relayed: nodeID == "node_relayed"}}}, nil
}

func (a *fakeAgents) joinCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.joins)
}

func newTestManager(t *testing.T, hsURL string, st *memstore.Store, agents Sender, local *string) *Manager {
	m, err := New(Config{
		HeadscaleURL: hsURL, APIKey: testAPIKey, LoginServer: "https://hs.example.com",
		ControlPorts: []int{7001, 5000}, IngressControlPorts: []int{7000},
		LocalAddrs: func() ([]netip.Addr, error) {
			if *local == "" {
				return nil, nil
			}
			return []netip.Addr{netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr(*local)}, nil
		},
		SyncInterval: time.Hour,
	}, st.System(), agents)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestJoinFlow(t *testing.T) {
	hs, srv := newFakeHeadscale(t)
	st := memstore.New()
	ctx := context.Background()
	for _, n := range []core.Node{
		{ID: "node_ctl", Status: core.NodeOnline, Ingress: true, Worker: true, BackendIP: "127.0.0.1"},
		{ID: "node_wrk", Status: core.NodeOnline, Worker: true, BackendIP: "10.0.0.7"},
		{ID: "node_notun", Status: core.NodeOnline, Worker: true, BackendIP: "10.0.0.8"},
	} {
		_ = st.System().UpsertNode(ctx, &n)
	}
	agents := &fakeAgents{hs: hs}
	local := "100.64.0.1" // the control node is the first to join
	m := newTestManager(t, srv.URL, st, agents, &local)
	var joined []string
	m.OnJoined(func(id string) { joined = append(joined, id) })

	if m.Ready("node_ctl") {
		t.Fatal("ready before joining")
	}
	m.OnHello(ctx, core.Node{ID: "node_ctl"}, &agentpb.Hello{BackendIp: "127.0.0.1", Tun: true, Ingress: true})
	m.OnHello(ctx, core.Node{ID: "node_wrk"}, &agentpb.Hello{BackendIp: "10.0.0.7", Tun: true})
	m.OnHello(ctx, core.Node{ID: "node_notun"}, &agentpb.Hello{BackendIp: "10.0.0.8", Tun: false})

	users, keys, hsNodes, policy, _ := hs.snapshot()
	if len(users) != 1 || users[0].Name != DefaultUser {
		t.Fatalf("users = %+v", users)
	}
	if len(keys) != 2 || len(hsNodes) != 2 || agents.joinCount() != 2 {
		t.Fatalf("keys %d nodes %d joins %d", len(keys), len(hsNodes), agents.joinCount())
	}
	for _, k := range keys {
		if k.Reusable || k.Ephemeral || !k.Used || time.Until(k.Expiration) > 11*time.Minute || time.Until(k.Expiration) < 5*time.Minute {
			t.Fatalf("key = %+v", k)
		}
	}
	if strings.Join(keys[0].ACLTags, ",") != TagIngress+","+TagWorker || strings.Join(keys[1].ACLTags, ",") != TagWorker {
		t.Fatalf("tags = %v / %v", keys[0].ACLTags, keys[1].ACLTags)
	}
	for _, j := range agents.joins {
		if j.LoginServer != "https://hs.example.com" || len(j.Tags) != 0 {
			t.Fatalf("join = %+v", j)
		}
	}
	ctl, _ := st.System().Node(ctx, "node_ctl")
	wrk, _ := st.System().Node(ctx, "node_wrk")
	if ctl.BackendIP != "100.64.0.1" || wrk.BackendIP != "100.64.0.2" {
		t.Fatalf("backend ips %s %s", ctl.BackendIP, wrk.BackendIP)
	}
	if !m.Ready("node_ctl") || !m.Ready("node_wrk") || m.Ready("node_notun") {
		t.Fatal("ready set")
	}
	if m.ControlIP() != "100.64.0.1" {
		t.Fatalf("control ip %q", m.ControlIP())
	}
	if strings.Join(joined, ",") != "node_ctl,node_wrk" {
		t.Fatalf("joined callbacks %v", joined)
	}
	var doc policyDoc
	if err := json.Unmarshal([]byte(policy), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Hosts["berth-node-ctl"] != "100.64.0.1/32" || doc.Hosts["berth-node-wrk"] != "100.64.0.2/32" || doc.Hosts[controlAlias] != "100.64.0.1/32" {
		t.Fatalf("hosts = %v", doc.Hosts)
	}
	if len(doc.ACLs) != 5 { // ingress→workers, worker↔worker, control ports, panel HTTP, control→ingress:443
		t.Fatalf("acls = %+v", doc.ACLs)
	}

	// A reconnect with the mesh IP as backend does not join again; an unchanged policy is not
	// pushed again.
	_, _, _, _, puts := hs.snapshot()
	m.OnHello(ctx, *ctl, &agentpb.Hello{BackendIp: "100.64.0.1", Tun: true})
	if agents.joinCount() != 2 {
		t.Fatal("joined again")
	}
	if _, _, _, _, p := hs.snapshot(); p != puts {
		t.Fatalf("policy pushed again (%d -> %d)", puts, p)
	}

	// Removal deletes the Headscale node and drops it from the policy.
	m.NodeRemoved(ctx, "node_wrk")
	_, _, hsNodes, policy, _ = hs.snapshot()
	if len(hsNodes) != 1 || strings.Contains(policy, "berth-node-wrk") || m.Ready("node_wrk") {
		t.Fatalf("after removal: nodes %+v policy %s", hsNodes, policy)
	}
}

func TestJoinFailureAndHeadscaleDown(t *testing.T) {
	hs, srv := newFakeHeadscale(t)
	st := memstore.New()
	ctx := context.Background()
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "n1", Status: core.NodeOnline, Worker: true, BackendIP: "127.0.0.1"})
	agents := &fakeAgents{hs: hs, fail: errors.New("node is not connected")}
	local := ""
	m := newTestManager(t, srv.URL, st, agents, &local)
	m.OnHello(ctx, core.Node{ID: "n1"}, &agentpb.Hello{BackendIp: "127.0.0.1", Tun: true})
	if m.Ready("n1") {
		t.Fatal("ready after a failed join")
	}
	// Run retries the join for online, not-ready nodes.
	agents.mu.Lock()
	agents.fail = nil
	agents.mu.Unlock()
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = m.Run(rctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for !m.Ready("n1") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if !m.Ready("n1") {
		t.Fatal("join not retried")
	}

	// Headscale down: a node already reporting a tailnet address stays usable.
	srv.Close()
	m2 := newTestManager(t, srv.URL, st, agents, &local)
	m2.OnHello(ctx, core.Node{ID: "n1"}, &agentpb.Hello{BackendIp: "100.64.0.1", Tun: true})
	m2.OnHello(ctx, core.Node{ID: "n2"}, &agentpb.Hello{BackendIp: "10.1.1.1", Tun: true})
	if !m2.Ready("n1") || m2.Ready("n2") {
		t.Fatal("fallback ready set")
	}
}

func TestNotConfigured(t *testing.T) {
	m, err := New(Config{}, nil, nil)
	if err != nil || m != nil {
		t.Fatalf("New = %v, %v", m, err)
	}
	ctx := context.Background()
	if !m.Ready("any") || m.ControlIP() != "" || m.Sync(ctx) != nil || m.Run(ctx) != nil {
		t.Fatal("nil manager")
	}
	m.OnHello(ctx, core.Node{ID: "x"}, &agentpb.Hello{})
	m.NodeRemoved(ctx, "x")
	m.NodeChanged("x")
	if _, _, err := m.PreAuthKey(ctx, false); err == nil {
		t.Fatal("pre-auth key without a mesh")
	}
	if _, err := New(Config{HeadscaleURL: "http://hs", APIKey: "k", LoginServer: "not a url"}, nil, nil); err == nil {
		t.Fatal("bad login server accepted")
	}
	if _, err := New(Config{HeadscaleURL: "http://hs", LoginServer: "https://hs"}, nil, nil); err == nil {
		t.Fatal("missing API key accepted")
	}
}
