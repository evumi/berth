package objectstorage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// The member lifecycle runs against the WP2a fake cluster: the test plays the container engine
// (it starts a member's process from the environment PrepareRun hands the container) and the
// operator (it kills members and brings their nodes down), the panel code under test is the real
// Manager reconciling the project's document.

type fakeMember struct {
	*fakeClient
	id string
	f  *FakeCluster
}

func (c *fakeMember) admin() ClusterAdmin { return c.f.Admin(c.id) }
func (c *fakeMember) Verify(ctx context.Context) error {
	_, err := c.admin().ClusterStatus(ctx)
	return err
}
func (c *fakeMember) ClusterStatus(ctx context.Context) (ClusterStatus, error) {
	return c.admin().ClusterStatus(ctx)
}
func (c *fakeMember) Join(ctx context.Context, id, addr string) error {
	return c.admin().Join(ctx, id, addr)
}
func (c *fakeMember) Leave(ctx context.Context, id string) error { return c.admin().Leave(ctx, id) }
func (c *fakeMember) Drain(ctx context.Context, id string) error { return c.admin().Drain(ctx, id) }
func (c *fakeMember) Undrain(ctx context.Context, id string) error {
	return c.admin().Undrain(ctx, id)
}
func (c *fakeMember) Repair(ctx context.Context) error { return c.admin().Repair(ctx) }
func (c *fakeMember) ClusterInfo(ctx context.Context) (ClusterInfo, error) {
	return c.admin().ClusterInfo(ctx)
}
func (c *fakeMember) RepairStatus(ctx context.Context) (RepairStatus, error) {
	return c.admin().RepairStatus(ctx)
}

type routeCounter struct {
	mu sync.Mutex
	n  int
}

func (r *routeCounter) RefreshRoutes(context.Context) error {
	r.mu.Lock()
	r.n++
	r.mu.Unlock()
	return nil
}
func (r *routeCounter) count() int { r.mu.Lock(); defer r.mu.Unlock(); return r.n }

type clusterFixture struct {
	*fixture
	cluster *FakeCluster
	td      *ownedTeardown
	routes  *routeCounter
	quota   int
	// started: member service -> its container's process runs
	started map[string]bool
}

func nodeNumber(n int) (string, string) {
	return fmt.Sprintf("node%d", n), fmt.Sprintf("100.64.0.%d", n)
}

// clusterSetup has nodes node1..node6 (node6 in another region) and the
// fake cluster of three copies.
func clusterSetup(t *testing.T, replicas int) *clusterFixture {
	t.Helper()
	f := setup(t)
	ctx := context.Background()
	for i := 1; i <= 6; i++ {
		id, ip := nodeNumber(i)
		n := &core.Node{ID: id, Name: "Node " + id, BackendIP: ip, Worker: true, Status: core.NodeOnline}
		if i == 6 {
			n.Region = "sgp"
		}
		must(t, f.st.System().UpsertNode(ctx, n))
	}
	cf := &clusterFixture{fixture: f, cluster: NewFakeCluster(replicas), routes: &routeCounter{}, started: map[string]bool{}}
	cf.td = &ownedTeardown{os: f.st.Org("org1")}
	f.m.Teardown = cf.td
	f.m.Routes = cf.routes
	f.m.Quota = func(context.Context, string, *core.Service) error { cf.quota++; return nil }
	f.m.Client = func(ctx context.Context, c Connection) (Client, error) {
		d, err := load(ctx, f.st.Org("org1"), "project")
		if err != nil || d.Cluster == nil {
			return nil, errors.New("no cluster")
		}
		for _, mem := range d.Cluster.Members {
			_, ip := nodeNumber(nodeIndex(mem.NodeID))
			if c.Endpoint == "http://"+ip+":31900" {
				return &fakeMember{fakeClient: f.c, id: mem.RaftID, f: cf.cluster}, nil
			}
		}
		return nil, errors.New("no member at " + c.Endpoint)
	}
	return cf
}

func nodeIndex(id string) int {
	var n int
	_, _ = fmt.Sscanf(id, "node%d", &n)
	return n
}

func (cf *clusterFixture) doc(t *testing.T) *document {
	t.Helper()
	d, err := load(context.Background(), cf.st.Org("org1"), "project")
	must(t, err)
	return d
}

func (cf *clusterFixture) runEnv(t *testing.T, service string) map[string]string {
	t.Helper()
	r, err := cf.m.PrepareRun(context.Background(), &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.service": service, "berth.env": cf.prod.ID, "berth.project": "project"}})
	must(t, err)
	return r.Env
}

// start plays the engine for one member: the deployment ran, the container is healthy, and its
// VaultS3 process starts from exactly the environment the panel injected.
func (cf *clusterFixture) start(t *testing.T, service string) {
	t.Helper()
	ctx := context.Background()
	d := cf.doc(t)
	mem := d.Cluster.member(service)
	if mem == nil {
		t.Fatalf("no member %s", service)
	}
	env := cf.runEnv(t, service)
	_, ip := nodeNumber(nodeIndex(mem.NodeID))
	os := cf.st.Org("org1")
	if !cf.started[service] {
		must(t, os.CreateInstance(ctx, &core.Instance{ID: "ins_" + service, ServiceID: service, EnvironmentID: cf.prod.ID, NodeID: mem.NodeID, BackendAddr: ip + ":31900", State: core.InstanceHealthy, Weight: 100}))
	}
	cf.started[service] = true
	if env["VAULTS3_CLUSTER_NODE_ID"] != mem.RaftID {
		t.Fatalf("node id %q, record %q", env["VAULTS3_CLUSTER_NODE_ID"], mem.RaftID)
	}
	addr := env["VAULTS3_CLUSTER_BIND_ADDR"] + ":" + env["VAULTS3_CLUSTER_RAFT_PORT"]
	if err := cf.cluster.Boot(env["VAULTS3_CLUSTER_NODE_ID"], addr, env["VAULTS3_CLUSTER_BOOTSTRAP"] == "true"); err != nil {
		t.Fatal(err)
	}
}

func (cf *clusterFixture) startAll(t *testing.T) {
	t.Helper()
	for _, mem := range cf.doc(t).Cluster.Members {
		if !cf.started[mem.ServiceID] {
			cf.start(t, mem.ServiceID)
		}
	}
}

func (cf *clusterFixture) tick() { cf.m.reconcileProject(context.Background(), "org1", "project") }

// settle ticks, letting repair scans finish between ticks, until no operation is left.
func (cf *clusterFixture) settle(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	os := cf.st.Org("org1")
	for range 60 {
		// The orchestrator finishes what was queued: a restart of a member is live at once.
		for _, mem := range cf.doc(t).Cluster.Members {
			if deps, _ := os.Deployments(ctx, mem.ServiceID, cf.prod.ID, 1); len(deps) == 1 && deps[0].Status == core.DeployQueued && cf.started[mem.ServiceID] {
				must(t, os.UpdateDeploymentStatus(ctx, deps[0].ID, core.DeployQueued, core.DeployLive, "", cf.m.now()))
			}
		}
		cf.tick()
		cf.cluster.Settle()
		if c := cf.doc(t).Cluster; c.Op == nil && c.Applied == c.Replicas {
			return
		}
	}
	t.Fatalf("operation never finished: %+v", cf.doc(t).Cluster.Op)
}

func (cf *clusterFixture) form(t *testing.T, nodes ...string) *View {
	t.Helper()
	if len(nodes) == 0 {
		nodes = []string{"node1", "node2", "node3"}
	}
	v, err := cf.m.SetCluster(context.Background(), "org1", "project", ClusterInput{Nodes: nodes}, "user")
	must(t, err)
	cf.startAll(t)
	cf.settle(t)
	return v
}

func (cf *clusterFixture) nodeOf(t *testing.T, node string) string {
	t.Helper()
	for _, mem := range cf.doc(t).Cluster.Members {
		if mem.NodeID == node {
			return mem.ServiceID
		}
	}
	t.Fatalf("no member on %s", node)
	return ""
}

func (cf *clusterFixture) raftOf(t *testing.T, node string) string {
	t.Helper()
	return cf.doc(t).Cluster.member(cf.nodeOf(t, node)).RaftID
}

func (cf *clusterFixture) view(t *testing.T) *ClusterView {
	t.Helper()
	v, err := cf.m.Get(context.Background(), "org1", "project", "")
	must(t, err)
	if v.Cluster == nil {
		t.Fatal("no cluster in the view")
	}
	return v.Cluster
}

func (cf *clusterFixture) objects(t *testing.T, n int) {
	t.Helper()
	d := cf.doc(t)
	via := ""
	for _, mem := range d.Cluster.Members {
		if mem.Joined && mem.Status == memberReady {
			via = mem.RaftID
			break
		}
	}
	for i := range n {
		must(t, cf.cluster.Write(via, fmt.Sprintf("obj-%03d", i), 1024))
	}
}

func TestClusterCreateValidation(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	must(t, cf.st.System().UpsertNode(ctx, &core.Node{ID: "node7", BackendIP: "100.64.0.7", Worker: true, Status: core.NodeOnline, Cordoned: true}))
	must(t, cf.st.System().UpsertNode(ctx, &core.Node{ID: "node8", BackendIP: "100.64.0.8", Worker: true, Status: core.NodeOffline}))
	must(t, cf.st.System().UpsertNode(ctx, &core.Node{ID: "node9", BackendIP: "100.64.0.9", Worker: false, Status: core.NodeOnline}))
	for _, tc := range []struct {
		name  string
		in    ClusterInput
		field string
	}{
		{"two", ClusterInput{Nodes: []string{"node1", "node2"}}, "nodes"},
		{"four", ClusterInput{Nodes: []string{"node1", "node2", "node3", "node4"}}, "nodes"},
		{"duplicate", ClusterInput{Nodes: []string{"node1", "node2", "node2"}}, "nodes"},
		{"empty node", ClusterInput{Nodes: []string{"node1", "node2", ""}}, "nodes"},
		{"unknown", ClusterInput{Nodes: []string{"node1", "node2", "node99"}}, "nodes"},
		{"cordoned", ClusterInput{Nodes: []string{"node1", "node2", "node7"}}, "nodes"},
		{"offline", ClusterInput{Nodes: []string{"node1", "node2", "node8"}}, "nodes"},
		{"not a worker", ClusterInput{Nodes: []string{"node1", "node2", "node9"}}, "nodes"},
		{"one copy", ClusterInput{Nodes: []string{"node1", "node2", "node3"}, Replicas: 1}, "replicas"},
		{"more copies than members", ClusterInput{Nodes: []string{"node1", "node2", "node3"}, Replicas: 4}, "replicas"},
		{"regions", ClusterInput{Nodes: []string{"node1", "node2", "node6"}}, "allow_stretch"},
	} {
		_, err := cf.m.SetCluster(ctx, "org1", "project", tc.in, "user")
		e, ok := errors.AsType[*Error](err)
		if !ok || e.Status != http.StatusUnprocessableEntity || e.Field != tc.field {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if svcs, _ := cf.st.Org("org1").Services(ctx, "project"); len(svcs) != 0 {
		t.Fatalf("a refused request created %d services", len(svcs))
	}
	// An agent too old to forward the Raft port cannot carry a member.
	cf.m.NodeSupportsExtraPorts = func(id string) bool { return id != "node3" }
	if _, err := cf.m.SetCluster(ctx, "org1", "project", ClusterInput{Nodes: []string{"node1", "node2", "node3"}}, "user"); errStatus(err) != http.StatusUnprocessableEntity {
		t.Fatalf("old agent: %v", err)
	}
	cf.m.NodeSupportsExtraPorts = nil
	// Another organization's project is not found.
	must(t, cf.st.System().CreateOrg(ctx, &core.Org{ID: "org2", Slug: "other"}, "user", nil))
	if _, err := cf.m.SetCluster(ctx, "org2", "project", ClusterInput{Nodes: []string{"node1", "node2", "node3"}}, "user"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org's project: %v", err)
	}
	// Existing single-node storage is not converted.
	f := setup(t)
	f.live(t)
	if _, err := f.m.SetCluster(ctx, "org1", "project", ClusterInput{Nodes: []string{"node1", "node2", "node3"}}, "user"); errStatus(err) != http.StatusConflict {
		t.Fatalf("existing storage: %v", err)
	}
}

func TestClusterCreateRecordsMembersAndSecrets(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	v, err := cf.m.SetCluster(ctx, "org1", "project", ClusterInput{Nodes: []string{"node1", "node2", "node3"}}, "user")
	must(t, err)
	if v.Cluster == nil || v.Cluster.State != ClusterForming || v.Cluster.Replicas != 3 || len(v.Cluster.Members) != 3 || v.Cluster.Operation == nil || v.Cluster.Operation.Kind != opForm {
		t.Fatalf("view %+v", v.Cluster)
	}
	if cf.quota != 3 {
		t.Fatalf("quota checked %d times, want once per member", cf.quota)
	}
	os := cf.st.Org("org1")
	d := cf.doc(t)
	if d.Version != 3 || d.Mode != "managed" || !d.Enabled || d.ServiceID != d.Cluster.Members[0].ServiceID {
		t.Fatalf("document %+v", d)
	}
	secrets := map[string]bool{}
	raftIDs := map[string]bool{}
	for i, mem := range d.Cluster.Members {
		svc, err := os.Service(ctx, mem.ServiceID)
		must(t, err)
		if svc.Platform != core.PlatformStorage || !core.StorageClusterMember(svc) || svc.Public != (i == 0) || !slices.Equal(svc.Command, ClusterMemberCommand()) {
			t.Fatalf("member %d service %+v", i, svc)
		}
		if pin, _ := os.VolumeNode(ctx, mem.ServiceID, cf.prod.ID); pin != mem.NodeID {
			t.Fatalf("member %d pinned to %q", i, pin)
		}
		if deps, _ := os.Deployments(ctx, mem.ServiceID, cf.prod.ID, 1); len(deps) != 1 || deps[0].Status != core.DeployQueued {
			t.Fatalf("member %d deployment %+v", i, deps)
		}
		env := cf.runEnv(t, mem.ServiceID)
		raftIDs[env["VAULTS3_CLUSTER_NODE_ID"]] = true
		secrets[env["VAULTS3_CLUSTER_SECRET"]+"|"+env["VAULTS3_SECRET_KEY"]] = true
		if env["VAULTS3_CLUSTER_BIND_ADDR"] != svc.Slug || env["VAULTS3_CLUSTER_RAFT_PORT"] != "9001" || env["VAULTS3_CLUSTER_DATA_DIR"] != "/metadata/raft" || env["VAULTS3_CLUSTER_ENABLED"] != "true" || env["BERTH_S3_CLUSTER_REPLICAS"] != "3" {
			t.Fatalf("member %d env %v", i, env)
		}
		// Only the first member bootstraps; the image's yaml says true, so the rest must say false.
		if want := fmt.Sprint(i == 0); env["VAULTS3_CLUSTER_BOOTSTRAP"] != want {
			t.Fatalf("member %d bootstrap %q", i, env["VAULTS3_CLUSTER_BOOTSTRAP"])
		}
	}
	// Every member learns every member's API address (its alias), and a member created by an older
	// panel runs this panel's script, not the one stored on its service.
	head, _ := os.Service(ctx, d.Cluster.Members[0].ServiceID)
	if env := cf.runEnv(t, head.ID); !strings.Contains(env["BERTH_S3_CLUSTER_PEER_APIS"], "n1="+head.Slug+":9000") || strings.Count(env["BERTH_S3_CLUSTER_PEER_APIS"], "=") != 3 {
		t.Fatalf("peer APIs %q", env["BERTH_S3_CLUSTER_PEER_APIS"])
	}
	old := []string{"sh", "-c", "exec vaults3 -config /etc/vaults3/vaults3.yaml", core.StorageClusterArg}
	run, err := cf.m.PrepareRun(ctx, &agentpb.RunContainer{Command: old, Labels: map[string]string{"berth.org": "org1", "berth.service": head.ID, "berth.env": cf.prod.ID, "berth.project": "project"}})
	must(t, err)
	if !slices.Equal(run.Command, ClusterMemberCommand()) || !run.ExecCommand {
		t.Fatalf("member runs the stored script %q (or through the image entrypoint: %v)", run.Command, run.ExecCommand)
	}
	if len(raftIDs) != 3 || len(secrets) != 1 {
		t.Fatalf("raft IDs %v, shared secrets %d (every member shares one admin key and one cluster secret)", raftIDs, len(secrets))
	}
	for s := range secrets {
		cluster, admin, _ := strings.Cut(s, "|")
		row, err := os.ObjectStorage(ctx, "project")
		must(t, err)
		if strings.Contains(string(row.Data), cluster) || strings.Contains(string(row.Data), admin) {
			t.Fatal("a secret is stored in the clear")
		}
		run, _ := cf.m.PrepareRun(ctx, &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.service": d.ServiceID, "berth.env": cf.prod.ID, "berth.project": "project"}})
		if !slices.Contains(run.Redact, cluster) || !slices.Contains(run.Redact, admin) {
			t.Fatal("secrets are not redacted from the member's logs")
		}
		if b, _ := jsonOf(v); strings.Contains(b, cluster) || strings.Contains(b, admin) {
			t.Fatal("the view leaks a secret")
		}
	}
	// The member is not an application: a binding cannot target it and it is never a candidate.
	if _, err := cf.m.Bind(ctx, "org1", "project", "", BindingInput{ServiceID: d.ServiceID, Bucket: "x", Permission: "read"}, "user"); err == nil {
		t.Fatal("bound the storage to itself")
	}
}

func TestClusterFormsOnlyWithStartedMembers(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	_, err := cf.m.SetCluster(ctx, "org1", "project", ClusterInput{Nodes: []string{"node1", "node2", "node3"}}, "user")
	must(t, err)
	d := cf.doc(t)
	head, second, third := d.Cluster.Members[0].ServiceID, d.Cluster.Members[1].ServiceID, d.Cluster.Members[2].ServiceID
	// Nothing runs yet: nothing happens, and nothing is joined.
	cf.tick()
	if d = cf.doc(t); d.Cluster.Op == nil || d.Cluster.joined() != nil {
		t.Fatalf("formed without members: %+v", d.Cluster)
	}
	// Members that are up are confirmed, but nothing is joined while another member of the
	// creation is still starting: the panel never edits the Raft configuration on a guess.
	cf.start(t, head)
	cf.tick()
	d = cf.doc(t)
	if len(d.Cluster.joined()) != 0 || d.Cluster.Bootstrapped || d.Cluster.member(head).Status != memberJoining || d.Cluster.member(second).Status != memberProvisioning {
		t.Fatalf("head only: %+v", d.Cluster.Members)
	}
	cf.start(t, second)
	cf.tick()
	if d = cf.doc(t); len(d.Cluster.joined()) != 0 || d.Cluster.Op == nil || len(cf.cluster.Members()) != 1 {
		t.Fatalf("joined before the creation's members all answered: %+v", d.Cluster.Members)
	}
	cf.start(t, third)
	cf.settle(t)
	d = cf.doc(t)
	if len(d.Cluster.joined()) != 3 || d.Cluster.Op != nil || d.Cluster.LastError != "" {
		t.Fatalf("not formed: %+v", d.Cluster)
	}
	if got := len(cf.cluster.Members()); got != 3 || cf.cluster.Leader() == "" {
		t.Fatalf("raft members %v leader %q", cf.cluster.Members(), cf.cluster.Leader())
	}
	// Raft knows each member by its alias, which the east-west forwarders resolve.
	st, _ := cf.cluster.Admin(d.Cluster.Members[0].RaftID).ClusterStatus(ctx)
	svc, _ := cf.st.Org("org1").Service(ctx, head)
	if cm, _ := st.Member(d.Cluster.Members[0].RaftID); cm.Address != svc.Slug+":9001" {
		t.Fatalf("head address %q", cm.Address)
	}
	cv := cf.view(t)
	if cv.State != ClusterReady || cv.Voters != 3 || cv.Live != 3 || cv.Quorum != 2 || cv.Leader == "" || cv.Operation != nil {
		t.Fatalf("view %+v", cv)
	}
	v, _ := cf.m.Get(ctx, "org1", "project", "")
	if v.Status != "ready" {
		t.Fatalf("storage status %q", v.Status)
	}
	// Bootstrap was a first-start setting only.
	if cf.runEnv(t, head)["VAULTS3_CLUSTER_BOOTSTRAP"] != "false" {
		t.Fatal("the head would bootstrap again on its next start")
	}
	members, err := cf.m.StorageMembers(ctx)
	must(t, err)
	if got := members[head]; len(got) != 2 || !slices.Contains(got, second) || !slices.Contains(got, third) {
		t.Fatalf("routing members %v", members)
	}
	if cf.routes.count() == 0 {
		t.Fatal("routes were not refreshed when members joined")
	}
}

func TestClusterFailedStartIsRolledBack(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	_, err := cf.m.SetCluster(ctx, "org1", "project", ClusterInput{Nodes: []string{"node1", "node2", "node3"}}, "user")
	must(t, err)
	d := cf.doc(t)
	os := cf.st.Org("org1")
	deps, _ := os.Deployments(ctx, d.Cluster.Members[2].ServiceID, cf.prod.ID, 1)
	must(t, os.UpdateDeploymentStatus(ctx, deps[0].ID, core.DeployQueued, core.DeployFailed, "boom", cf.m.now()))
	cf.start(t, d.Cluster.Members[0].ServiceID)
	cf.tick()
	got, err := cf.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if got.Enabled || got.Cluster != nil || got.Status != "none" || got.Error == "" {
		t.Fatalf("creation was not rolled back: %+v", got)
	}
	if len(cf.td.calls) != 3 {
		t.Fatalf("deleted %v", cf.td.calls)
	}
	// The project can try again.
	if _, err := cf.m.SetCluster(ctx, "org1", "project", ClusterInput{Nodes: []string{"node1", "node2", "node4"}}, "user"); err != nil {
		t.Fatal(err)
	}
}

func TestClusterAddToFive(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	cf.form(t)
	cf.objects(t, 40)
	for name, in := range map[string]ClusterInput{
		"one more makes four": {Nodes: []string{"node1", "node2", "node3", "node4"}},
		"six":                 {Nodes: []string{"node1", "node2", "node3", "node4", "node5", "node6"}, AllowStretch: true},
		"drops a member":      {Nodes: []string{"node1", "node2", "node4", "node5"}},
		"another region":      {Nodes: []string{"node1", "node2", "node3", "node4", "node6"}},
	} {
		if _, err := cf.m.SetCluster(ctx, "org1", "project", in, "user"); errStatus(err) != http.StatusUnprocessableEntity {
			t.Fatalf("%s: %v", name, err)
		}
	}
	v, err := cf.m.SetCluster(ctx, "org1", "project", ClusterInput{Nodes: []string{"node1", "node2", "node3", "node4", "node5"}}, "user")
	must(t, err)
	if v.Cluster.Operation == nil || v.Cluster.Operation.Kind != opAdd || len(v.Cluster.Members) != 5 {
		t.Fatalf("view %+v", v.Cluster)
	}
	// One change at a time.
	if _, err := cf.m.SetCluster(ctx, "org1", "project", ClusterInput{Nodes: []string{"node1", "node2", "node3", "node4", "node5"}, Replicas: 2}, "user"); errStatus(err) != http.StatusConflict {
		t.Fatalf("second change: %v", err)
	}
	if _, err := cf.m.RemoveMember(ctx, "org1", "project", cf.nodeOf(t, "node1"), "user"); errStatus(err) != http.StatusConflict {
		t.Fatalf("removal during an add: %v", err)
	}
	// New members join only once they answer, and the old ones are untouched meanwhile.
	cf.tick()
	if len(cf.cluster.Members()) != 3 {
		t.Fatalf("joined before the new members ran: %v", cf.cluster.Members())
	}
	cf.startAll(t)
	cf.settle(t)
	if got := len(cf.cluster.Members()); got != 5 {
		t.Fatalf("raft members %v", cf.cluster.Members())
	}
	cv := cf.view(t)
	if cv.State != ClusterReady || cv.Voters != 5 || cv.Quorum != 3 || cv.Operation != nil || cv.LastError != "" {
		t.Fatalf("view %+v", cv)
	}
	// Repair ran on every member until it found nothing to do: each object has its three copies.
	for i := range 40 {
		if got := len(cf.cluster.Copies(fmt.Sprintf("obj-%03d", i))); got != 3 {
			t.Fatalf("obj-%03d has %d copies", i, got)
		}
	}
}

func TestClusterAddRefusedWhileAMemberIsDown(t *testing.T) {
	cf := clusterSetup(t, 3)
	cf.form(t)
	must(t, cf.cluster.Stop(cf.raftOf(t, "node2")))
	cf.tick()
	if _, err := cf.m.SetCluster(context.Background(), "org1", "project", ClusterInput{Nodes: []string{"node1", "node2", "node3", "node4", "node5"}}, "user"); errStatus(err) != http.StatusConflict {
		t.Fatalf("add with a member down: %v", err)
	}
	if svcs, _ := cf.st.Org("org1").Services(context.Background(), "project"); len(svcs) != 3 {
		t.Fatalf("a refused add created services: %d", len(svcs))
	}
}

func TestClusterRemoveRules(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	cf.form(t)
	// Three members is the floor.
	if _, err := cf.m.RemoveMember(ctx, "org1", "project", cf.nodeOf(t, "node3"), "user"); errStatus(err) != http.StatusConflict || !strings.Contains(err.Error(), "at least 3") {
		t.Fatalf("remove from three: %v", err)
	}
	v, err := cf.m.SetCluster(ctx, "org1", "project", ClusterInput{Nodes: []string{"node1", "node2", "node3", "node4", "node5"}, Replicas: 5}, "user")
	must(t, err)
	_ = v
	cf.startAll(t)
	cf.settle(t)
	// Five copies of every object: the cluster may not drop below five members.
	if _, err := cf.m.RemoveMember(ctx, "org1", "project", cf.nodeOf(t, "node5"), "user"); errStatus(err) != http.StatusConflict || !strings.Contains(err.Error(), "copies") {
		t.Fatalf("remove below the copy count: %v", err)
	}
	// Lower the copies; the new count rolls out to every member first.
	_, err = cf.m.SetCluster(ctx, "org1", "project", ClusterInput{Nodes: []string{"node1", "node2", "node3", "node4", "node5"}, Replicas: 3}, "user")
	must(t, err)
	// Two members down: removing a live one would leave 2 live of 4.
	must(t, cf.cluster.Stop(cf.raftOf(t, "node4")))
	must(t, cf.cluster.Stop(cf.raftOf(t, "node5")))
	cf.tick()
	if _, err := cf.m.RemoveMember(ctx, "org1", "project", cf.nodeOf(t, "node1"), "user"); errStatus(err) != http.StatusConflict || !strings.Contains(err.Error(), "majority") {
		t.Fatalf("remove with two down: %v", err)
	}
	// Removing one of the dead ones leaves 3 live of 4: allowed.
	if _, err := cf.m.RemoveMember(ctx, "org1", "project", cf.nodeOf(t, "node4"), "user"); err != nil {
		t.Fatalf("remove a dead member with a majority live: %v", err)
	}
	// An unknown service and a service of the project that is no member are "not found".
	if _, err := cf.m.RemoveMember(ctx, "org1", "project", "svc_unknown", "user"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown member: %v", err)
	}
}

func TestClusterRemoveMovesDataAndHead(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	os := cf.st.Org("org1")
	cf.form(t, "node1", "node2", "node3")
	_, err := cf.m.SetCluster(ctx, "org1", "project", ClusterInput{Nodes: []string{"node1", "node2", "node3", "node4", "node5"}}, "user")
	must(t, err)
	cf.startAll(t)
	cf.settle(t)
	cf.objects(t, 50)
	head := cf.doc(t).ServiceID
	headRaft := cf.doc(t).Cluster.member(head).RaftID
	must(t, os.CreateDomain(ctx, &core.Domain{ID: "dom_s3", ServiceID: head, EnvironmentID: cf.prod.ID, Hostname: "s3.acme.example.com", StorageEndpoint: true}))
	before := cf.routes.count()

	v, err := cf.m.RemoveMember(ctx, "org1", "project", head, "user")
	must(t, err)
	if v.Cluster.Operation == nil || v.Cluster.Operation.Kind != opRemove {
		t.Fatalf("view %+v", v.Cluster)
	}
	cf.settle(t)

	d := cf.doc(t)
	if d.ServiceID == head || d.Cluster.member(head) != nil || len(d.Cluster.Members) != 4 {
		t.Fatalf("head %s members %+v", d.ServiceID, d.Cluster.Members)
	}
	if ds, _ := os.Domains(ctx, d.ServiceID, cf.prod.ID); len(ds) != 1 || ds[0].ID != "dom_s3" {
		t.Fatalf("domains did not follow the head: %+v", ds)
	}
	if !slices.Contains(cf.td.calls, head) {
		t.Fatalf("the service was not deleted: %v", cf.td.calls)
	}
	if slices.Contains(cf.cluster.Members(), headRaft) || len(cf.cluster.Members()) != 4 {
		t.Fatalf("still a raft member: %v", cf.cluster.Members())
	}
	if cf.routes.count() <= before {
		t.Fatal("routes were not refreshed")
	}
	// The data that lived on it has its copies again on the members that stayed.
	for i := range 50 {
		if got := len(cf.cluster.Copies(fmt.Sprintf("obj-%03d", i))); got != 3 {
			t.Fatalf("obj-%03d has %d copies", i, got)
		}
	}
	if cv := cf.view(t); cv.State != ClusterReady || cv.Voters != 4 {
		t.Fatalf("view %+v", cv)
	}
}

func TestClusterReplaceDeadMember(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	os := cf.st.Org("org1")
	cf.form(t)
	cf.objects(t, 30)
	dead := cf.nodeOf(t, "node2")
	deadRaft := cf.raftOf(t, "node2")
	must(t, cf.cluster.Stop(deadRaft))
	n, _ := cf.st.System().Node(ctx, "node2")
	n.Status = core.NodeOffline
	must(t, cf.st.System().UpsertNode(ctx, n))
	cf.tick()
	if cv := cf.view(t); cv.State != ClusterDegraded || cv.Live != 2 {
		t.Fatalf("view %+v", cv)
	}
	// The replacement must be on an online node of its own.
	if _, err := cf.m.ReplaceMember(ctx, "org1", "project", dead, "node1", "user"); errStatus(err) != http.StatusUnprocessableEntity {
		t.Fatalf("replace onto a member's node: %v", err)
	}
	v, err := cf.m.ReplaceMember(ctx, "org1", "project", dead, "node4", "user")
	must(t, err)
	if v.Cluster.Operation == nil || v.Cluster.Operation.Kind != opReplace || len(v.Cluster.Members) != 4 {
		t.Fatalf("view %+v", v.Cluster)
	}
	// The old member leaves only after the new one answers; until then the configuration is intact.
	cf.tick()
	if !slices.Contains(cf.cluster.Members(), deadRaft) {
		t.Fatal("the member left before its replacement ran")
	}
	cf.startAll(t)
	cf.settle(t)
	d := cf.doc(t)
	if d.Cluster.member(dead) != nil || len(d.Cluster.Members) != 3 || slices.Contains(cf.cluster.Members(), deadRaft) || len(cf.cluster.Members()) != 3 {
		t.Fatalf("members %+v raft %v", d.Cluster.Members, cf.cluster.Members())
	}
	if !slices.Contains(cf.td.calls, dead) {
		t.Fatalf("the dead member's service was kept: %v", cf.td.calls)
	}
	if _, err := os.Service(ctx, dead); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("service still there: %v", err)
	}
	for i := range 30 {
		if got := len(cf.cluster.Copies(fmt.Sprintf("obj-%03d", i))); got != 3 {
			t.Fatalf("obj-%03d has %d copies", i, got)
		}
	}
	if cv := cf.view(t); cv.State != ClusterReady || cv.Live != 3 {
		t.Fatalf("view %+v", cv)
	}
}

func TestClusterReplaceRefusedWithoutMajority(t *testing.T) {
	cf := clusterSetup(t, 3)
	cf.form(t)
	must(t, cf.cluster.Stop(cf.raftOf(t, "node2")))
	must(t, cf.cluster.Stop(cf.raftOf(t, "node3")))
	cf.tick()
	if cv := cf.view(t); cv.State != ClusterNoQuorum || cv.Live != 1 {
		t.Fatalf("view %+v", cv)
	}
	// A minority never edits the configuration: two of three members look exactly like a partition.
	if _, err := cf.m.ReplaceMember(context.Background(), "org1", "project", cf.nodeOf(t, "node2"), "node4", "user"); errStatus(err) != http.StatusConflict {
		t.Fatalf("replace without a majority: %v", err)
	}
	if svcs, _ := cf.st.Org("org1").Services(context.Background(), "project"); len(svcs) != 3 {
		t.Fatalf("a refused replacement created services")
	}
	// The members that come back restore the state by themselves.
	must(t, cf.cluster.Start(cf.raftOf(t, "node2")))
	cf.tick()
	if cv := cf.view(t); cv.State != ClusterDegraded {
		t.Fatalf("view %+v", cv)
	}
	must(t, cf.cluster.Start(cf.raftOf(t, "node3")))
	cf.tick()
	if cv := cf.view(t); cv.State != ClusterReady {
		t.Fatalf("view %+v", cv)
	}
}

func TestClusterNodeOfflineChangesStateOnly(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	os := cf.st.Org("org1")
	cf.form(t)
	d := cf.doc(t)
	head := d.ServiceID
	other := cf.nodeOf(t, "node2")
	depsBefore, _ := os.Deployments(ctx, other, cf.prod.ID, 10)
	n, _ := cf.st.System().Node(ctx, "node2")
	// Online nodes are left alone.
	must(t, cf.m.NodeOffline(ctx, "node2"))
	if cf.doc(t).Cluster.member(other).Status != memberReady {
		t.Fatal("state changed for an online node")
	}
	n.Status = core.NodeOffline
	must(t, cf.st.System().UpsertNode(ctx, n))
	must(t, cf.cluster.Stop(cf.raftOf(t, "node2")))
	must(t, cf.m.NodeOffline(ctx, "node2"))
	must(t, cf.m.NodeOffline(ctx, "node2"))
	d = cf.doc(t)
	if d.Cluster.member(other).Status != memberOffline || d.ServiceID != head || len(d.Standbys) != 0 || d.LastFailover != nil {
		t.Fatalf("after the node went offline %+v", d.Cluster.Members)
	}
	// Nothing was promoted, restarted or moved, and no application was redeployed.
	if after, _ := os.Deployments(ctx, other, cf.prod.ID, 10); len(after) != len(depsBefore) {
		t.Fatalf("deployments %d -> %d", len(depsBefore), len(after))
	}
	if cf.doc(t).Cluster.Op != nil {
		t.Fatal("an operation was started")
	}
	// The node returns: the member is checked, then ready again.
	n.Status = core.NodeOnline
	must(t, cf.st.System().UpsertNode(ctx, n))
	must(t, cf.cluster.Start(cf.raftOf(t, "node2")))
	cf.m.NodeReturned(ctx, "node2")
	if cf.doc(t).Cluster.member(other).Status != memberDegraded {
		t.Fatalf("returned member %+v", cf.doc(t).Cluster.member(other))
	}
	cf.tick()
	if cf.doc(t).Cluster.member(other).Status != memberReady {
		t.Fatalf("member %+v", cf.doc(t).Cluster.member(other))
	}
}

func TestClusterReplicaCountRollsOutMemberByMember(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	os := cf.st.Org("org1")
	cf.form(t)
	leader := cf.view(t).Leader
	v, err := cf.m.SetCluster(ctx, "org1", "project", ClusterInput{Nodes: []string{"node1", "node2", "node3"}, Replicas: 2}, "user")
	must(t, err)
	if v.Cluster.Replicas != 2 || cf.doc(t).Cluster.Applied != 3 {
		t.Fatalf("desired %d applied %d", v.Cluster.Replicas, cf.doc(t).Cluster.Applied)
	}
	cf.tick()
	d := cf.doc(t)
	if d.Cluster.Op == nil || d.Cluster.Op.Kind != opReconfigure || d.Cluster.Applied != 2 {
		t.Fatalf("op %+v applied %d", d.Cluster.Op, d.Cluster.Applied)
	}
	// Members restart one at a time, the leader last, each only once the others are ready.
	var order []string
	for range 12 {
		cf.tick()
		d = cf.doc(t)
		if d.Cluster.Op == nil {
			break
		}
		if len(d.Cluster.Op.Queue) > 0 && d.Cluster.Op.Restarted {
			id := d.Cluster.Op.Queue[0]
			deps, _ := os.Deployments(ctx, id, cf.prod.ID, 1)
			if len(deps) == 0 || deps[0].Status != core.DeployQueued {
				t.Fatalf("no queued restart for %s: %+v", id, deps)
			}
			if env := cf.runEnv(t, id); env["BERTH_S3_CLUSTER_REPLICAS"] != "2" {
				t.Fatalf("restart without the new count: %v", env["BERTH_S3_CLUSTER_REPLICAS"])
			}
			order = append(order, id)
			must(t, os.UpdateDeploymentStatus(ctx, deps[0].ID, core.DeployQueued, core.DeployLive, "", cf.m.now()))
		}
		cf.cluster.Settle()
	}
	if len(order) != 3 || order[2] != leader {
		t.Fatalf("restart order %v, leader %s", order, leader)
	}
	if d = cf.doc(t); d.Cluster.Op != nil || d.Cluster.Replicas != 2 {
		t.Fatalf("after the rollout %+v", d.Cluster)
	}
}

func TestClusterOperationsAreTenantScoped(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	cf.form(t)
	member := cf.nodeOf(t, "node1")
	cf.m.EnsureDomain = nil // the fixture's stub only knows org1's production environment
	must(t, cf.st.System().CreateOrg(ctx, &core.Org{ID: "org2", Slug: "other"}, "user", nil))
	_, err := cf.st.Org("org2").CreateProject(ctx, &core.Project{ID: "project2", Name: "Theirs", Slug: "theirs"})
	must(t, err)
	// org2 has a cluster of its own: the target is org1's member.
	_, err = cf.m.SetCluster(ctx, "org2", "project2", ClusterInput{Nodes: []string{"node4", "node5", "node1"}}, "u")
	must(t, err)
	if _, err := cf.m.RemoveMember(ctx, "org2", "project2", member, "u"); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("remove with another org's member: %v", err)
	}
	if _, err := cf.m.ReplaceMember(ctx, "org2", "project2", member, "node6", "u"); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("replace with another org's member: %v", err)
	}
	if d, _ := load(ctx, cf.st.Org("org2"), "project2"); d.Cluster == nil || len(d.Cluster.Members) != 3 || d.Cluster.Op == nil || d.Cluster.Op.Kind != opForm {
		t.Errorf("org2's own cluster changed: %+v", d.Cluster)
	}
	// The other way round too: org1 cannot act on org2's member.
	theirs, _ := load(ctx, cf.st.Org("org2"), "project2")
	if _, err := cf.m.RemoveMember(ctx, "org1", "project", theirs.Cluster.Members[0].ServiceID, "u"); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("org1 removing org2's member: %v", err)
	}
	// A project without storage has nothing to act on.
	if _, err := cf.m.RepairCluster(ctx, "org3", "project", "u"); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("repair in an unknown org: %v", err)
	}
	if d := cf.doc(t); len(d.Cluster.Members) != 3 || d.Cluster.Op != nil {
		t.Fatalf("org2 changed org1's cluster: %+v", d.Cluster)
	}
	if svcs, _ := cf.st.Org("org1").Services(ctx, "project"); len(svcs) != 3 {
		t.Fatalf("services %d", len(svcs))
	}
}

func TestClusterRepairOperation(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	cf.form(t)
	cf.objects(t, 20)
	// Lose a copy: a member's disk is replaced.
	cf.cluster.Wipe(cf.raftOf(t, "node3"))
	v, err := cf.m.RepairCluster(ctx, "org1", "project", "user")
	must(t, err)
	if v.Cluster.Operation == nil || v.Cluster.Operation.Kind != opRepair {
		t.Fatalf("view %+v", v.Cluster)
	}
	if _, err := cf.m.RepairCluster(ctx, "org1", "project", "user"); errStatus(err) != http.StatusConflict {
		t.Fatalf("second repair: %v", err)
	}
	cf.settle(t)
	for i := range 20 {
		if got := len(cf.cluster.Copies(fmt.Sprintf("obj-%03d", i))); got != 3 {
			t.Fatalf("obj-%03d has %d copies", i, got)
		}
	}
	if cv := cf.view(t); cv.Operation != nil || cv.Repair == nil || cv.Repair.Unrecoverable != 0 {
		t.Fatalf("view %+v", cv)
	}
}

func TestClusterConsoleUsesAnyAnsweringMember(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	cf.form(t)
	d := cf.doc(t)
	head := d.ServiceID
	// The head's instance goes away (its node is lost): bucket creation still works through another member.
	os := cf.st.Org("org1")
	must(t, os.UpdateInstanceRouting(ctx, "ins_"+head, core.InstanceHealthy, core.InstanceFailed, 0))
	b, err := cf.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "uploads"}, "user")
	must(t, err)
	if b.Name != "uploads" {
		t.Fatalf("bucket %+v", b)
	}
	if _, ok := cf.c.settings["uploads"]; !ok && len(cf.c.objects) == 0 {
		t.Fatal("the bucket was not created on the cluster")
	}
}

func TestClusterDocumentVersions(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	cf.form(t)
	row, err := cf.st.Org("org1").ObjectStorage(ctx, "project")
	must(t, err)
	if !strings.Contains(string(row.Data), `"version":3`) {
		t.Fatalf("cluster documents are version 3: %s", row.Data)
	}
	// A project without a cluster keeps writing version 2, so a rollback of the panel still reads it.
	f := setup(t)
	f.live(t)
	f.m.reconcileProject(ctx, "org1", "project")
	r2, _ := f.st.Org("org1").ObjectStorage(ctx, "project")
	if !strings.Contains(string(r2.Data), `"version":2`) {
		t.Fatalf("document %s", r2.Data)
	}
}

func jsonOf(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

// A cluster formed by an older panel (no peer list, another script) restarts every member once,
// the leader last, and then stays put.
func TestClusterRestartsOnceForAnOlderScript(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	os := cf.st.Org("org1")
	cf.form(t)
	leader := cf.view(t).Leader
	cf.tick()
	if op := cf.doc(t).Cluster.Op; op != nil {
		t.Fatalf("a current cluster restarted: %+v", op)
	}
	d := cf.doc(t)
	d.Cluster.AppliedPeers, d.Cluster.AppliedScript = "", ""
	must(t, cf.m.save(ctx, os, "project", d))
	cf.tick()
	if op := cf.doc(t).Cluster.Op; op == nil || op.Kind != opReconfigure || len(op.Queue) != 3 || op.Queue[2] != leader {
		t.Fatalf("op %+v, leader %s", op, leader)
	}
	cf.settle(t)
	if c := cf.doc(t).Cluster; c.AppliedScript != scriptVersion || c.AppliedPeers == "" {
		t.Fatalf("after the restart %+v", c)
	}
	cf.tick()
	if op := cf.doc(t).Cluster.Op; op != nil {
		t.Fatalf("restarted again: %+v", op)
	}
}

// A member restart that fails does not hold the rollout for good: it is queued again.
func TestClusterRestartRetriesAFailedMemberRestart(t *testing.T) {
	cf := clusterSetup(t, 3)
	ctx := context.Background()
	os := cf.st.Org("org1")
	cf.form(t)
	d := cf.doc(t)
	d.Cluster.AppliedScript = ""
	must(t, cf.m.save(ctx, os, "project", d))
	cf.tick() // queues the rollout
	cf.tick() // restarts the head
	op := cf.doc(t).Cluster.Op
	if op == nil || !op.Restarted {
		t.Fatalf("op %+v", op)
	}
	head := op.Queue[0]
	deps, _ := os.Deployments(ctx, head, cf.prod.ID, 1)
	must(t, os.UpdateDeploymentStatus(ctx, deps[0].ID, core.DeployQueued, core.DeployFailed, "boom", cf.m.now()))
	cf.tick()
	if op = cf.doc(t).Cluster.Op; op.Restarted || op.Retries != 1 || op.Queue[0] != head {
		t.Fatalf("after a failed restart %+v", op)
	}
	cf.tick()
	if deps, _ := os.Deployments(ctx, head, cf.prod.ID, 1); len(deps) != 1 || deps[0].Status != core.DeployQueued {
		t.Fatalf("restart not queued again: %+v", deps)
	}
	cf.settle(t)
	if c := cf.doc(t).Cluster; c.Op != nil || c.AppliedScript != scriptVersion {
		t.Fatalf("rollout did not finish: %+v", c.Op)
	}
}
