package config

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// fakeCells is a KV and queues source that picks a cell by the node's region
// (capabilities.Manager.EnvKVOn/EnvQueuesOn). It counts the calls of each kind, so a test can
// tell which method the syncer used for a node.
type fakeCells struct {
	mu       sync.Mutex
	cells    map[string]string // region -> backend; "" is the home cell
	plain    int               // EnvKV and EnvQueues calls: the home cell
	perNode  int               // EnvKVOn and EnvQueuesOn calls
	readNear string            // the read member returned, for the node's region
	// consumers: when set, the queues entry has a routing queue whose consumer regions are these.
	consumers func() []string
}

func (c *fakeCells) home() string { return c.cells[""] }

func (c *fakeCells) EnvKV(_ context.Context, _, _, env string) (*agentpb.EnvKV, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.plain++
	if env != "env_prj1" {
		return nil, nil
	}
	return &agentpb.EnvKV{Backend: c.home(), User: "env-" + env, Password: "pw", Prefix: "e:" + env + ":"}, nil
}

func (c *fakeCells) EnvKVOn(_ context.Context, _, _, env string, n Node) (*agentpb.EnvKV, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.perNode++
	if env != "env_prj1" {
		return nil, nil
	}
	b := c.cells[n.Region]
	if b == "" {
		b = c.home()
	}
	return &agentpb.EnvKV{Backend: b, User: "env-" + env, Password: "pw", Prefix: "e:" + env + ":", CellRegion: n.Region, ReadBackend: b}, nil
}

func (c *fakeCells) EnvQueues(_ context.Context, _, _, env string) (*agentpb.EnvQueues, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.plain++
	if env != "env_prj1" {
		return nil, nil
	}
	return &agentpb.EnvQueues{Backend: c.home(), User: "env-" + env, Password: "pw", Prefix: "e:" + env + ":", MessageKey: make([]byte, 32),
		SigningSecret: "bsk_x", QueuesEnabled: true}, nil
}

func (c *fakeCells) EnvQueuesOn(_ context.Context, _, _, env string, n Node) (*agentpb.EnvQueues, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.perNode++
	if env != "env_prj1" {
		return nil, nil
	}
	b := c.cells[n.Region]
	if b == "" {
		b = c.home()
	}
	eq := &agentpb.EnvQueues{Backend: b, User: "env-" + env, Password: "pw", Prefix: "e:" + env + ":", MessageKey: make([]byte, 32),
		SigningSecret: "bsk_x", QueuesEnabled: true, CellRegion: n.Region}
	if c.consumers != nil {
		eq.Queues = []*agentpb.QueueDef{{Name: "jobs", Mode: "pull", RouteToConsumers: true, ConsumerRegions: c.consumers()}}
	}
	return eq, nil
}

func (f *fixture) node(t *testing.T, id, region string) {
	t.Helper()
	ctx := context.Background()
	if err := f.st.System().UpsertNode(ctx, &core.Node{ID: id, Status: core.NodeOnline, LastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.System().SetNodeRegion(ctx, id, region); err != nil {
		t.Fatal(err)
	}
}

func upsertOf(t *testing.T, f *fixture, node string, n int) *agentpb.EnvConfig {
	t.Helper()
	ups := f.send.waitConfigs(t, node, n)[n-1].GetUpsert()
	if len(ups) != 1 {
		t.Fatalf("%s push %d: %v", node, n, ups)
	}
	return ups[0]
}

// One environment on two nodes of different regions is sent two different backends, for KV and
// for queues; an agent that does not understand regional cells is sent the home cell through
// the old methods; a node changing region is pushed the new cell and the others are not.
func TestSyncerSendsEachNodeItsRegionsCell(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	cells := &fakeCells{cells: map[string]string{"": "10.0.0.1:1000", "nrt": "10.0.0.1:1000", "sgp": "10.0.0.2:2000"}}
	f.sync.KV, f.sync.Queues = cells, cells
	f.node(t, "nT", "nrt")
	f.node(t, "nS", "sgp")
	f.node(t, "nOld", "sgp")
	for _, n := range []string{"nT", "nS", "nOld"} {
		f.instance(t, "org1", "i-"+n, f.prod1.ID, n, core.InstanceHealthy)
	}
	f.sync.NodeHello("nT", true, true)
	f.sync.NodeHello("nS", true, true)
	f.sync.NodeHello("nOld", true, false) // serves config, knows nothing of cells

	tokyo, sing, old := upsertOf(t, f, "nT", 1), upsertOf(t, f, "nS", 1), upsertOf(t, f, "nOld", 1)
	if tokyo.GetKv().GetBackend() != "10.0.0.1:1000" || tokyo.GetQueues().GetBackend() != "10.0.0.1:1000" ||
		sing.GetKv().GetBackend() != "10.0.0.2:2000" || sing.GetQueues().GetBackend() != "10.0.0.2:2000" {
		t.Fatalf("one environment, two nodes: tokyo %v / %v, singapore %v / %v", tokyo.GetKv(), tokyo.GetQueues(), sing.GetKv(), sing.GetQueues())
	}
	if sing.GetKv().GetCellRegion() != "sgp" || sing.GetQueues().GetCellRegion() != "sgp" || tokyo.GetKv().GetCellRegion() != "nrt" {
		t.Fatalf("cell regions: %q %q %q", sing.GetKv().GetCellRegion(), sing.GetQueues().GetCellRegion(), tokyo.GetKv().GetCellRegion())
	}
	if old.GetKv().GetBackend() != "10.0.0.1:1000" || old.GetKv().GetCellRegion() != "" || old.GetKv().GetReadBackend() != "" ||
		old.GetQueues().GetBackend() != "10.0.0.1:1000" || old.GetQueues().GetCellRegion() != "" {
		t.Fatalf("an older agent must keep the home cell and no new field: %v %v", old.GetKv(), old.GetQueues())
	}
	cells.mu.Lock()
	if cells.plain != 2 || cells.perNode != 4 {
		t.Fatalf("calls: %d home, %d per node; the older agent gets the old methods, the others the per-node ones", cells.plain, cells.perNode)
	}
	cells.mu.Unlock()

	// Nothing changed: a periodic sync pushes nothing.
	for _, n := range []string{"nT", "nS", "nOld"} {
		if err := f.sync.SyncNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		if got := len(f.send.configs(n)); got != 1 {
			t.Fatalf("%s: unchanged entry pushed again (%d)", n, got)
		}
	}
	// The node nT is relabelled sgp: the next sync sends it Singapore's cell, and only it.
	if err := f.st.System().SetNodeRegion(ctx, "nT", "sgp"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"nT", "nS", "nOld"} {
		if err := f.sync.SyncNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	moved := upsertOf(t, f, "nT", 2)
	if moved.GetKv().GetBackend() != "10.0.0.2:2000" || moved.GetKv().GetCellRegion() != "sgp" || moved.GetQueues().GetBackend() != "10.0.0.2:2000" {
		t.Fatalf("after the node moved: %v %v", moved.GetKv(), moved.GetQueues())
	}
	if len(f.send.configs("nS")) != 1 || len(f.send.configs("nOld")) != 1 {
		t.Fatal("a node that did not move was pushed again")
	}
	// A cell coming up in the node's region is a change too (its backend differs).
	cells.mu.Lock()
	cells.cells["nrt"] = "10.0.0.9:9000"
	cells.mu.Unlock()
	if err := f.st.System().SetNodeRegion(ctx, "nT", "nrt"); err != nil {
		t.Fatal(err)
	}
	if err := f.sync.SyncNode(ctx, "nT"); err != nil {
		t.Fatal(err)
	}
	if got := upsertOf(t, f, "nT", 3); got.GetKv().GetBackend() != "10.0.0.9:9000" {
		t.Fatalf("a new cell: %v", got.GetKv())
	}
}

// An agent without regional cells that later reconnects with them is sent the cell of its
// region at once (Hello is a full sync).
func TestSyncerUpgradedAgentGetsItsCell(t *testing.T) {
	f := setup(t)
	cells := &fakeCells{cells: map[string]string{"": "10.0.0.1:1000", "sgp": "10.0.0.2:2000"}}
	f.sync.KV = cells
	f.node(t, "nA", "sgp")
	f.instance(t, "org1", "i1", f.prod1.ID, "nA", core.InstanceHealthy)
	f.sync.NodeHello("nA", true, false)
	if got := upsertOf(t, f, "nA", 1); got.GetKv().GetBackend() != "10.0.0.1:1000" {
		t.Fatalf("before the upgrade: %v", got.GetKv())
	}
	f.sync.NodeHello("nA", true, true)
	if got := upsertOf(t, f, "nA", 2); got.GetKv().GetBackend() != "10.0.0.2:2000" {
		t.Fatalf("after the upgrade: %v", got.GetKv())
	}
}

// A node's region label changing reaches the agents at once (Syncer.NodeRelabeled): the node
// itself gets the cell of its new region, and the nodes whose entries depend on the label (here:
// where the consumers of a routing queue are) get theirs; a node whose entry comes out the same
// and a node that hosts nothing get no message.
func TestNodeRelabeledPushesRightAway(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	cells := &fakeCells{cells: map[string]string{"": "10.0.0.1:1000", "nrt": "10.0.0.1:1000", "sgp": "10.0.0.2:2000"}}
	f.sync.KV, f.sync.Queues = cells, cells
	f.node(t, "nT", "nrt")
	f.node(t, "nS", "sgp")
	f.node(t, "nC", "sgp")
	f.node(t, "nIdle", "sgp")
	cells.consumers = func() []string {
		n, err := f.st.System().Node(ctx, "nC")
		if err != nil {
			t.Error(err)
			return nil
		}
		return []string{n.Region}
	}
	for _, n := range []string{"nT", "nS", "nC"} {
		f.instance(t, "org1", "i-"+n, f.prod1.ID, n, core.InstanceHealthy)
	}
	for _, n := range []string{"nT", "nS", "nC", "nIdle"} {
		f.sync.NodeHello(n, true, true)
	}
	f.sync.bg.Wait()
	for _, n := range []string{"nT", "nS", "nC"} {
		if got := upsertOf(t, f, n, 1).GetQueues().GetQueues()[0].GetConsumerRegions(); len(got) != 1 || got[0] != "sgp" {
			t.Fatalf("%s: consumer regions %v", n, got)
		}
	}

	// The consumer's node moves to nrt: its own cell changes, and so does the list the others get.
	if err := f.st.System().SetNodeRegion(ctx, "nC", "nrt"); err != nil {
		t.Fatal(err)
	}
	f.sync.NodeRelabeled("nC")
	f.sync.bg.Wait()
	for _, n := range []string{"nT", "nS", "nC"} {
		e := upsertOf(t, f, n, 2)
		if got := e.GetQueues().GetQueues()[0].GetConsumerRegions(); len(got) != 1 || got[0] != "nrt" {
			t.Fatalf("%s after the relabel: %v", n, got)
		}
	}
	if got := upsertOf(t, f, "nC", 2).GetKv().GetCellRegion(); got != "nrt" {
		t.Fatalf("the relabeled node got cell %q", got)
	}
	if n := len(f.send.configs("nIdle")); n != 1 { // its Hello sync (nothing to keep): nothing since
		t.Fatalf("a node that hosts nothing got %d pushes", n)
	}

	// A relabel that changes nothing the entries depend on sends nothing.
	f.node(t, "nOther", "nrt")
	f.sync.NodeHello("nOther", true, true)
	f.sync.bg.Wait()
	before := map[string]int{}
	for _, n := range []string{"nT", "nS", "nC", "nOther"} {
		before[n] = len(f.send.configs(n))
	}
	if err := f.st.System().SetNodeRegion(ctx, "nOther", "fra"); err != nil {
		t.Fatal(err)
	}
	f.sync.NodeRelabeled("nOther")
	f.sync.bg.Wait()
	for n, c := range before {
		if got := len(f.send.configs(n)); got != c {
			t.Fatalf("%s: %d pushes after an unrelated relabel, had %d", n, got, c)
		}
	}
}
