package objectstorage

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// observed is a formed cluster with 30 objects of 1 KiB, three copies each, after one more pass
// so the panel has read the capacity rollup.
func observed(t *testing.T) *clusterFixture {
	t.Helper()
	cf := clusterSetup(t, 3)
	cf.form(t)
	cf.objects(t, 30)
	cf.dueInfo()
	cf.tick()
	return cf
}

// dueInfo makes the next pass read the capacity rollup again.
func (cf *clusterFixture) dueInfo() {
	cf.m.hmu.Lock()
	defer cf.m.hmu.Unlock()
	for _, byProject := range cf.m.samples {
		for _, s := range byProject {
			s.InfoAt = time.Time{}
		}
	}
}

func memberView(t *testing.T, v *ClusterView, node string) ClusterMemberView {
	t.Helper()
	for _, m := range v.Members {
		if m.NodeID == node {
			return m
		}
	}
	t.Fatalf("no member on %s in %+v", node, v.Members)
	return ClusterMemberView{}
}

func TestClusterViewShowsUsageLeaderVotersAndAmplification(t *testing.T) {
	cf := observed(t)
	v := cf.view(t)
	if v.ObjectBytes == nil || *v.ObjectBytes != 30*1024 || v.StoredBytes == nil || *v.StoredBytes != 3*30*1024 || v.ObservedAt == nil {
		t.Fatalf("totals: %+v %+v %+v", v.ObjectBytes, v.StoredBytes, v.ObservedAt)
	}
	if v.Amplification == nil || *v.Amplification != 3 {
		t.Fatalf("amplification %v, want the replica count", v.Amplification)
	}
	leaders := 0
	var sum int64
	for _, m := range v.Members {
		if m.Voter == nil || !*m.Voter || m.UsedBytes == nil || m.DiskTotalBytes == nil || *m.DiskTotalBytes != DefaultFakeDisk || m.DiskFreeBytes == nil || *m.DiskFreeBytes != *m.DiskTotalBytes-*m.UsedBytes {
			t.Fatalf("member %+v", m)
		}
		sum += *m.UsedBytes
		if m.Leader {
			leaders++
		}
	}
	if leaders != 1 || sum != *v.StoredBytes {
		t.Fatalf("leaders %d, per-member sum %d", leaders, sum)
	}
	// Old versions and unfinished uploads on one member show as amplification beyond the copies,
	// once the next reading is due.
	cf.cluster.Overhead(cf.raftOf(t, "node2"), 90*1024)
	cf.dueInfo()
	cf.tick()
	v = cf.view(t)
	if v.Amplification == nil || *v.Amplification != 6 {
		t.Fatalf("amplification %v", v.Amplification)
	}
}

func TestClusterInfoIsReadAboutEveryThirtySeconds(t *testing.T) {
	cf := clusterSetup(t, 3)
	cf.form(t)
	clock := time.Now().Add(time.Minute)
	cf.m.Now = func() time.Time { return clock }
	var calls atomic.Int32
	inner := cf.m.Client
	cf.m.Client = func(ctx context.Context, c Connection) (Client, error) {
		cl, err := inner(ctx, c)
		if fm, ok := cl.(*fakeMember); ok {
			return &countingInfo{fm, &calls}, nil
		}
		return cl, err
	}
	cf.tick()
	first := calls.Load()
	if first == 0 {
		t.Fatal("the rollup was never read")
	}
	for range 3 {
		clock = clock.Add(8 * time.Second)
		cf.tick()
	}
	if calls.Load() != first {
		t.Fatalf("read %d times within 24 s, want %d", calls.Load(), first)
	}
	clock = clock.Add(10 * time.Second)
	cf.tick()
	if calls.Load() == first {
		t.Fatal("not read again after 34 s")
	}
	// A failing rollup keeps the previous numbers; they do not become zero.
	cf.m.Client = func(ctx context.Context, c Connection) (Client, error) {
		cl, err := inner(ctx, c)
		if fm, ok := cl.(*fakeMember); ok {
			return &failingInfo{fm}, nil
		}
		return cl, err
	}
	clock = clock.Add(40 * time.Second)
	cf.tick()
	if v := cf.view(t); v.StoredBytes == nil || v.ObservedAt == nil {
		t.Fatal("a failed reading erased the last one")
	}
}

type countingInfo struct {
	*fakeMember
	n *atomic.Int32
}

func (c *countingInfo) ClusterInfo(ctx context.Context) (ClusterInfo, error) {
	c.n.Add(1)
	return c.fakeMember.ClusterInfo(ctx)
}

type failingInfo struct{ *fakeMember }

func (failingInfo) ClusterInfo(context.Context) (ClusterInfo, error) {
	return ClusterInfo{}, ErrUnreachable
}

func TestHealthFollowsTheCluster(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		act    func(*testing.T, *clusterFixture)
		check  func(*testing.T, Health)
		resume func(*testing.T, *clusterFixture)
	}{
		{"all well", func(*testing.T, *clusterFixture) {}, func(t *testing.T, h Health) {
			if h.Forming || h.Stale || h.Joined != 3 || h.Voters != 3 || h.Live != 3 || h.Quorum != 2 || !h.HasLeader || h.Unrecoverable != 0 || h.Amplification != 3 {
				t.Fatalf("%+v", h)
			}
			for _, m := range h.Members {
				if m.Down || m.DiskFreePct < 99 || m.NodeName == "" {
					t.Fatalf("member %+v", m)
				}
			}
		}, nil},
		{"member process stops", func(t *testing.T, cf *clusterFixture) { must(t, cf.cluster.Stop(cf.raftOf(t, "node3"))) }, func(t *testing.T, h Health) {
			down := 0
			for _, m := range h.Members {
				if m.Down {
					down++
				}
			}
			if down != 1 || h.Live != 2 || !h.HasLeader {
				t.Fatalf("%+v", h)
			}
		}, func(t *testing.T, cf *clusterFixture) { must(t, cf.cluster.Start(cf.raftOf(t, "node3"))) }},
		{"node goes offline", func(t *testing.T, cf *clusterFixture) {
			n, err := cf.st.System().Node(ctx, "node2")
			must(t, err)
			n.Status = core.NodeOffline
			must(t, cf.st.System().UpsertNode(ctx, n))
		}, func(t *testing.T, h Health) {
			for _, m := range h.Members {
				if m.NodeID == "node2" && !m.Down {
					t.Fatalf("%+v", h.Members)
				}
			}
		}, nil},
		{"no majority", func(t *testing.T, cf *clusterFixture) {
			must(t, cf.cluster.Stop(cf.raftOf(t, "node2")))
			must(t, cf.cluster.Stop(cf.raftOf(t, "node3")))
		}, func(t *testing.T, h Health) {
			if h.Live != 1 || h.Live >= h.Quorum || h.HasLeader {
				t.Fatalf("%+v", h)
			}
		}, nil},
		{"disk nearly full", func(t *testing.T, cf *clusterFixture) {
			cf.cluster.SetDisk(cf.raftOf(t, "node1"), 36*1024) // 30 KiB of 36 hold: 16 % free
			cf.dueInfo()
		}, func(t *testing.T, h Health) {
			for _, m := range h.Members {
				if m.NodeID == "node1" && (m.DiskFreePct < 10 || m.DiskFreePct > 20) {
					t.Fatalf("free %.1f %%", m.DiskFreePct)
				}
				if m.NodeID == "node2" && m.DiskFreePct < 99 {
					t.Fatalf("free %.1f %%", m.DiskFreePct)
				}
			}
		}, nil},
		{"lost objects", func(t *testing.T, cf *clusterFixture) {
			// Both copies on stopped-and-wiped members: the scan finds nothing left.
			cf.cluster.Wipe(cf.raftOf(t, "node1"))
			cf.cluster.Wipe(cf.raftOf(t, "node2"))
			cf.cluster.Wipe(cf.raftOf(t, "node3"))
			_, err := cf.m.RepairCluster(ctx, "org1", "project", "user")
			must(t, err)
			cf.settle(t)
		}, func(t *testing.T, h Health) {
			if !h.RepairKnown || h.Unrecoverable == 0 {
				t.Fatalf("%+v", h)
			}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cf := observed(t)
			tc.act(t, cf)
			cf.m.reconcile(ctx)
			hs, ready := cf.m.Health(ctx, "org1")
			if !ready || len(hs) != 1 || hs[0].ProjectID != "project" {
				t.Fatalf("%v %+v", ready, hs)
			}
			tc.check(t, hs[0])
			if tc.resume != nil {
				tc.resume(t, cf)
				cf.m.reconcile(ctx)
				hs, _ = cf.m.Health(ctx, "org1")
				for _, m := range hs[0].Members {
					if m.Down {
						t.Fatalf("still down after resuming: %+v", hs[0])
					}
				}
			}
		})
	}
}

// One org's samples never reach another org; a sample goes stale; a project that stops being
// reconciled drops out, and "ready" waits for a complete pass.
func TestHealthIsPerOrgAndPruned(t *testing.T) {
	ctx := context.Background()
	cf := observed(t)
	must(t, cf.st.System().CreateOrg(ctx, &core.Org{ID: "org2", Slug: "other"}, "user", nil))
	if hs, _ := cf.m.Health(ctx, "org2"); len(hs) != 0 {
		t.Fatalf("another org sees %+v", hs)
	}
	if _, ready := cf.m.Health(ctx, "org1"); ready {
		t.Fatal("ready before a complete pass")
	}
	cf.m.reconcile(ctx)
	hs, ready := cf.m.Health(ctx, "org1")
	if !ready || len(hs) != 1 {
		t.Fatalf("%v %+v", ready, hs)
	}
	// An old sample is marked stale rather than dropped.
	clock := cf.m.now().Add(healthStale + time.Minute)
	cf.m.Now = func() time.Time { return clock }
	if hs, _ = cf.m.Health(ctx, "org1"); len(hs) != 1 || !hs[0].Stale || hs[0].Amplification != 0 {
		t.Fatalf("%+v", hs)
	}
	cf.m.Now = nil
	// Storage disabled: the next complete pass forgets the cluster.
	_, err := cf.m.Disable(ctx, "org1", "project", "")
	must(t, err)
	cf.m.reconcile(ctx)
	if hs, _ = cf.m.Health(ctx, "org1"); len(hs) != 0 {
		t.Fatalf("a disabled cluster is still reported: %+v", hs)
	}
}

func TestMergeGateway(t *testing.T) {
	nodes := []GatewayNode{
		{NodeID: "node1", Envs: []GatewayEnv{
			{EnvID: "env1", ActiveConns: 2, Members: []GatewayMember{{NodeID: "m1", Picks: 10, DialFailures: 1, ProbeMicros: 3000, Up: true}, {NodeID: "m2", Picks: 4, Up: false, ProbeMicros: 0}}},
			{EnvID: "env2", ActiveConns: 1, Members: []GatewayMember{{NodeID: "m1", Picks: 5, ProbeMicros: 2000, Up: true}}},
			{EnvID: "other-org-env", ActiveConns: 99, Members: []GatewayMember{{NodeID: "m1", Picks: 1000, DialFailures: 500, Up: true}}},
		}},
		{NodeID: "node2", Envs: []GatewayEnv{{EnvID: "env1", ActiveConns: 3, Members: []GatewayMember{{NodeID: "m1", Picks: 7, ProbeMicros: 1500, Up: true}, {NodeID: "m2", Picks: 2, Up: false}}}}},
		{NodeID: "node3", Envs: []GatewayEnv{{EnvID: "other-org-env", ActiveConns: 5}}},
	}
	g, per := mergeGateway(nodes, map[string]bool{"env1": true, "env2": true})
	if g.Connections != 6 || g.Nodes != 2 {
		t.Fatalf("totals %+v", g)
	}
	if m1 := per["m1"]; m1.Picks != 22 || m1.DialFailures != 1 || m1.ProbeMS != 1.5 || m1.Down {
		t.Fatalf("m1 %+v", m1)
	}
	if m2 := per["m2"]; m2.Picks != 6 || m2.ProbeMS != 0 || !m2.Down {
		t.Fatalf("m2 %+v", m2)
	}
	if g, per = mergeGateway(nodes, map[string]bool{}); g.Nodes != 0 || len(per) != 0 {
		t.Fatalf("no environments: %+v %+v", g, per)
	}
}

// Gateway counters reach the view only for the project's own environments: another org's
// environment IDs in the same reports add nothing, and nothing shows when no node reports.
func TestClusterViewGatewayCountersAreScopedToTheProject(t *testing.T) {
	cf := observed(t)
	if v := cf.view(t); v.Gateway != nil {
		t.Fatalf("a gateway without reports: %+v", v.Gateway)
	}
	n1, n2 := cf.nodeOf(t, "node1"), cf.nodeOf(t, "node2")
	_, _ = n1, n2
	cf.m.Gateways = func() []GatewayNode {
		return []GatewayNode{
			{NodeID: "node1", Envs: []GatewayEnv{
				{EnvID: cf.prod.ID, ActiveConns: 4, Members: []GatewayMember{{NodeID: "node1", Picks: 40, DialFailures: 2, ProbeMicros: 2500, Up: true}, {NodeID: "node2", Picks: 20, Up: true}}},
				{EnvID: "env-of-org-2", ActiveConns: 50, Members: []GatewayMember{{NodeID: "node1", Picks: 9999, DialFailures: 9999, Up: true}}},
			}},
		}
	}
	v := cf.view(t)
	if v.Gateway == nil || v.Gateway.Connections != 4 || v.Gateway.Nodes != 1 {
		t.Fatalf("%+v", v.Gateway)
	}
	if g := memberView(t, v, "node1").Gateway; g == nil || g.Picks != 40 || g.DialFailures != 2 || g.ProbeMS != 2.5 || g.Down {
		t.Fatalf("node1 %+v", g)
	}
	if g := memberView(t, v, "node2").Gateway; g == nil || g.Picks != 20 {
		t.Fatalf("node2 %+v", g)
	}
	if g := memberView(t, v, "node3").Gateway; g != nil {
		t.Fatalf("node3 has no counters: %+v", g)
	}
}

func TestViewListsPublicBucketHostsWithEdgeCounters(t *testing.T) {
	c := newCDNFixture(t)
	ctx := context.Background()
	var asked []string
	c.m.EdgeHosts = func(hosts []string) map[string]EdgeHostTotals {
		asked = slices.Clone(hosts)
		return map[string]EdgeHostTotals{"cdn.example.org": {Hits: 90, Misses: 10, Bytes: 4096, Entries: 12, Nodes: 2}}
	}
	v, err := c.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if len(v.EdgeHosts) != 1 || !slices.Equal(asked, []string{"cdn.example.org"}) {
		t.Fatalf("hosts %+v, asked %v (a private bucket's domain must not be listed)", v.EdgeHosts, asked)
	}
	h := v.EdgeHosts[0]
	if h.Host != "cdn.example.org" || h.Bucket != "assets" || h.Hits != 90 || h.Bytes != 4096 || h.Entries != 12 || h.Nodes != 2 || h.HitRatio == nil || *h.HitRatio != 0.9 {
		t.Fatalf("%+v", h)
	}
	// No request yet: no ratio, not zero.
	c.m.EdgeHosts = func([]string) map[string]EdgeHostTotals { return nil }
	if v, _ = c.m.Get(ctx, "org1", "project", ""); len(v.EdgeHosts) != 1 || v.EdgeHosts[0].HitRatio != nil || v.EdgeHosts[0].Nodes != 0 {
		t.Fatalf("%+v", v.EdgeHosts)
	}
	// Made private: the edge no longer serves it.
	_, err = c.m.SetBucketSettings(ctx, "org1", "project", "", c.pub.ID, BucketSettings{Public: false, CORS: []CORSRule{}}, "user")
	must(t, err)
	if v, _ = c.m.Get(ctx, "org1", "project", ""); len(v.EdgeHosts) != 0 {
		t.Fatalf("%+v", v.EdgeHosts)
	}
}
