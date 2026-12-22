package deploy

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func enableNodeExternal(t *testing.T, e *tenv, ids ...string) {
	t.Helper()
	ctx := context.Background()
	for i, id := range ids {
		n, err := e.st.System().Node(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		n.ExternalAllowlist = true
		n.PublicIP = "203.0.113." + string(rune('1'+i))
		if err := e.st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDeployDirectTCPAndUDPBackgroundService(t *testing.T) {
	e := newTestEnv(t, 2)
	enableNodeExternal(t, e, "node1", "node2")
	ctx := context.Background()
	os := e.st.Org(e.org)

	// Background service with both TCP and UDP direct ports -> ContainerPort becomes first TCP port (25565),
	// recreate strategy is forced, both ports are published & held.
	e.service("svc_mc", func(s *core.Service) {
		s.Kind = core.ServiceBackground
		s.Port = 0
		s.Replicas = 1
		s.Strategy = core.StrategyRolling
		s.DNSLabel = "mc"
	})
	if err := os.SetServicePublicPorts(ctx, "svc_mc", []core.ServicePublicPort{
		{ID: "pp_tcp", ContainerPort: 25565, Protocol: core.PublicPortTCP, RequestedPort: 25565, HostPort: 25565, Mode: core.PublicPortDirect, AllowCIDRs: []string{"198.51.100.0/24"}},
		{ID: "pp_udp", ContainerPort: 19132, Protocol: core.PublicPortUDP, RequestedPort: 25565, HostPort: 25565, Mode: core.PublicPortDirect, RateLimitPPS: 250},
	}); err != nil {
		t.Fatal(err)
	}

	var dnsCount atomic.Int32
	e.configure(func(o *Orchestrator) {
		o.SetExternalTLSDependencies(nil, nil, "apps.example.com", nil)
		o.SetPublicPortHooks(PublicPortHooks{DNSChanged: func() { dnsCount.Add(1) }})
	})

	d := e.queue("svc_mc", nil)
	e.wait(d.ID, core.DeployLive)

	run := lastRun(e)
	if run.GetContainerPort() != 25565 {
		t.Fatalf("background TCP service ContainerPort = %d, want 25565", run.GetContainerPort())
	}
	if len(run.GetExternalPorts()) != 2 {
		t.Fatalf("ExternalPorts = %+v, want 2", run.GetExternalPorts())
	}
	// Verify holds recorded.
	holds, err := os.PublicPortHolds(ctx, "svc_mc")
	if err != nil || len(holds) != 2 {
		t.Fatalf("holds = %+v (%v), want 2", holds, err)
	}
	if dnsCount.Load() == 0 {
		t.Fatal("expected DNSChanged hook called on port reservation")
	}

	// Verify TCPRecordsWanted generates <org>-<dnsLabel>.tcp.apps.example.com for org with slug.
	if err := e.st.System().CreateOrg(ctx, &core.Org{ID: "org_dns", Slug: "acme"}, "usr_dns", nil); err != nil {
		t.Fatal(err)
	}
	_, _ = e.st.Org("org_dns").CreateProject(ctx, &core.Project{ID: "prj_dns", Slug: "app"})
	_ = e.st.Org("org_dns").CreateService(ctx, &core.Service{ID: "svc_dns", ProjectID: "prj_dns", Slug: "mc", DNSLabel: "mc", Port: 25565, Replicas: 1})
	if err := e.st.Org("org_dns").SetServicePublicPorts(ctx, "svc_dns", []core.ServicePublicPort{
		{ID: "pp_dns", ContainerPort: 25565, Protocol: core.PublicPortTCP, HostPort: 25566, Mode: core.PublicPortForwarded, ListenerNodeID: "node1"},
	}); err != nil {
		t.Fatal(err)
	}
	wantDNS, err := e.o.TCPRecordsWanted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if wantDNS["acme-mc.tcp.apps.example.com"] != "203.0.113.1" {
		t.Fatalf("TCPRecordsWanted = %+v, want acme-mc.tcp.apps.example.com -> 203.0.113.1", wantDNS)
	}

	// UDP-only background service gets ContainerPort == 0 and succeeds without TCP health probe.
	e.service("svc_udp", func(s *core.Service) {
		s.Kind = core.ServiceBackground
		s.Port = 0
		s.Replicas = 1
	})
	if err := os.SetServicePublicPorts(ctx, "svc_udp", []core.ServicePublicPort{
		{ID: "pp_only_udp", ContainerPort: 51820, Protocol: core.PublicPortUDP, RequestedPort: 29820, HostPort: 29820, Mode: core.PublicPortDirect},
	}); err != nil {
		t.Fatal(err)
	}
	d2 := e.queue("svc_udp", nil)
	e.wait(d2.ID, core.DeployLive)
	run2 := lastRun(e)
	if run2.GetContainerPort() != 0 {
		t.Fatalf("UDP-only background service ContainerPort = %d, want 0", run2.GetContainerPort())
	}
	if len(run2.GetExternalPorts()) != 1 || run2.GetExternalPorts()[0].GetProtocol() != "udp" {
		t.Fatalf("UDP-only ExternalPorts = %+v", run2.GetExternalPorts())
	}
}

func TestDeployForwardedMultiReplicaExtraPortsAndSync(t *testing.T) {
	e := newTestEnv(t, 2)
	enableNodeExternal(t, e, "node1", "node2")
	ctx := context.Background()
	os := e.st.Org(e.org)

	e.service("svc_mqtt", func(s *core.Service) {
		s.Kind = core.ServiceHTTP
		s.Port = 1883
		s.Replicas = 2
		s.Strategy = core.StrategyRolling
	})
	if err := os.SetServicePublicPorts(ctx, "svc_mqtt", []core.ServicePublicPort{
		{ID: "pp_f1", ContainerPort: 1883, Protocol: core.PublicPortTCP, HostPort: 21883, Mode: core.PublicPortForwarded, ListenerNodeID: "node1"},
		{ID: "pp_f2", ContainerPort: 8883, Protocol: core.PublicPortTCP, HostPort: 28883, Mode: core.PublicPortForwarded, ProxyProtocol: true, ListenerNodeID: "node1"},
	}); err != nil {
		t.Fatal(err)
	}

	var syncs atomic.Int32
	e.configure(func(o *Orchestrator) {
		o.SetPublicPortHooks(PublicPortHooks{SyncPublicTCP: func(context.Context) error { syncs.Add(1); return nil }})
	})
	syncs.Store(0) // the start synced too

	d := e.queue("svc_mqtt", nil)
	e.wait(d.ID, core.DeployLive)
	if syncs.Load() == 0 {
		t.Fatal("expected SyncPublicTCP called during forwarded service deploy")
	}
	run := lastRun(e)
	if len(run.GetExternalPorts()) != 0 {
		t.Fatalf("forwarded ports must not set direct ExternalPorts: %+v", run.GetExternalPorts())
	}
	if len(run.GetExtraPorts()) != 1 || run.GetExtraPorts()[0] != 8883 {
		t.Fatalf("ExtraPorts = %v, want [8883]", run.GetExtraPorts())
	}
}

func TestDrainDirectPublicPortMigratesOrBlocksOnConflict(t *testing.T) {
	e := newTestEnv(t, 2)
	enableNodeExternal(t, e, "node1", "node2")
	ctx := context.Background()
	os := e.st.Org(e.org)

	e.service("svc_free", func(s *core.Service) { s.Replicas = 1; s.Port = 8080 })
	e.service("svc_conflict", func(s *core.Service) { s.Replicas = 1; s.Port = 8080 })
	e.service("svc_blocker", func(s *core.Service) { s.Replicas = 1; s.Port = 8080 })

	if err := os.SetServicePublicPorts(ctx, "svc_free", []core.ServicePublicPort{
		{ID: "pp_free", ContainerPort: 8080, Protocol: core.PublicPortTCP, RequestedPort: 22001, HostPort: 22001, Mode: core.PublicPortDirect, ListenerNodeID: "node1"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.SetServicePublicPorts(ctx, "svc_conflict", []core.ServicePublicPort{
		{ID: "pp_conf", ContainerPort: 8080, Protocol: core.PublicPortTCP, RequestedPort: 22002, HostPort: 22002, Mode: core.PublicPortDirect, ListenerNodeID: "node1"},
	}); err != nil {
		t.Fatal(err)
	}
	// svc_blocker holds port 22002/tcp on node2 -> draining node1 cannot move svc_conflict!
	if err := os.SetServicePublicPorts(ctx, "svc_blocker", []core.ServicePublicPort{
		{ID: "pp_blk", ContainerPort: 8080, Protocol: core.PublicPortTCP, RequestedPort: 22002, HostPort: 22002, Mode: core.PublicPortDirect, ListenerNodeID: "node2"},
	}); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"svc_free", "svc_conflict", "svc_blocker"} {
		d := e.queue(id, nil)
		e.wait(d.ID, core.DeployLive)
	}
	e.settle()

	if err := e.st.System().SetNodeScheduling(ctx, "node1", store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
		t.Fatal(err)
	}
	rep, err := e.o.DrainNode(ctx, "node1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Moved) != 1 || rep.Moved[0].ServiceID != "svc_free" {
		t.Fatalf("moved = %+v, want [svc_free]", rep.Moved)
	}
	if len(rep.Blocked) != 1 || rep.Blocked[0].ServiceID != "svc_conflict" || rep.Blocked[0].Reason != DrainPublicPortConflict {
		t.Fatalf("blocked = %+v, want [svc_conflict: public_port_conflict]", rep.Blocked)
	}
	// svc_free's reservation moved to node2!
	ports, err := os.ServicePublicPorts(ctx, "svc_free")
	if err != nil || len(ports) != 1 || ports[0].ListenerNodeID != "node2" || ports[0].HostPort != 22001 {
		t.Fatalf("svc_free ports after drain = %+v (%v)", ports, err)
	}
	// Wait for svc_free move deployment to land on node2.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		insts, _ := os.ServiceInstances(ctx, "svc_free", e.env)
		for _, i := range insts {
			if i.State == core.InstanceHealthy && i.NodeID == "node2" {
				e.settle()
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("svc_free did not become healthy on node2 after drain")
}

func TestFailoverDirectPublicPortMigratesAndSkipsConflict(t *testing.T) {
	e := newTestEnv(t, 2)
	enableNodeExternal(t, e, "node1", "node2")
	ctx := context.Background()
	os := e.st.Org(e.org)

	e.service("svc_fo_free", func(s *core.Service) { s.Replicas = 1; s.Port = 8080 })
	e.service("svc_fo_conf", func(s *core.Service) { s.Replicas = 1; s.Port = 8080 })
	e.service("svc_fo_blk", func(s *core.Service) { s.Replicas = 1; s.Port = 8080 })

	_ = os.SetServicePublicPorts(ctx, "svc_fo_free", []core.ServicePublicPort{
		{ID: "pp_fof", ContainerPort: 8080, Protocol: core.PublicPortTCP, RequestedPort: 23001, HostPort: 23001, Mode: core.PublicPortDirect, ListenerNodeID: "node1"},
	})
	_ = os.SetServicePublicPorts(ctx, "svc_fo_conf", []core.ServicePublicPort{
		{ID: "pp_foc", ContainerPort: 8080, Protocol: core.PublicPortTCP, RequestedPort: 23002, HostPort: 23002, Mode: core.PublicPortDirect, ListenerNodeID: "node1"},
	})
	_ = os.SetServicePublicPorts(ctx, "svc_fo_blk", []core.ServicePublicPort{
		{ID: "pp_fob", ContainerPort: 8080, Protocol: core.PublicPortTCP, RequestedPort: 23002, HostPort: 23002, Mode: core.PublicPortDirect, ListenerNodeID: "node2"},
	})
	for _, id := range []string{"svc_fo_free", "svc_fo_conf", "svc_fo_blk"} {
		d := e.queue(id, nil)
		e.wait(d.ID, core.DeployLive)
	}
	e.settle()

	// Mark node1 offline and disconnected, then invoke failoverNow directly.
	if err := e.st.System().SetNodeStatus(ctx, "node1", core.NodeOffline, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	e.agents.mu.Lock()
	e.agents.offline["node1"] = true
	e.agents.mu.Unlock()
	if err := e.o.failoverNow(ctx, "node1"); err != nil && !errors.Is(err, errFailoverPending) {
		t.Fatalf("failoverNow: %v", err)
	}
	// svc_fo_free should have migrated to node2; svc_fo_conf stayed on node1 (skipped due to conflict).
	freePorts, _ := os.ServicePublicPorts(ctx, "svc_fo_free")
	if len(freePorts) != 1 || freePorts[0].ListenerNodeID != "node2" {
		t.Fatalf("svc_fo_free ports after failover = %+v, want node2", freePorts)
	}
	confPorts, _ := os.ServicePublicPorts(ctx, "svc_fo_conf")
	if len(confPorts) != 1 || confPorts[0].ListenerNodeID != "node1" {
		t.Fatalf("svc_fo_conf ports after failover = %+v, want node1 (conflict skipped)", confPorts)
	}
	e.settle()
}

// P1-4, P1-5, P1-12, P2-17, P2-20, P2-21 regressions.
func TestPublicPortsReviewRegressions(t *testing.T) {
	e := newTestEnv(t, 2)
	enableNodeExternal(t, e, "node1", "node2")
	ctx := context.Background()
	os := e.st.Org(e.org)

	var syncs, dnsCalls atomic.Int32
	e.configure(func(o *Orchestrator) {
		o.SetExternalTLSDependencies(nil, nil, "apps.example.com", nil)
		o.SetPublicPortHooks(PublicPortHooks{
			SyncPublicTCP: func(context.Context) error { syncs.Add(1); return nil },
			DNSChanged:    func() { dnsCalls.Add(1) },
		})
	})

	// 1. P1-4: settleRoutes() and OnEvent("start" with moved addr) both call SyncPublicTCP.
	e.service("svc_sync", func(s *core.Service) { s.Replicas = 1; s.Port = 8080 })
	d := e.queue("svc_sync", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()

	before := syncs.Load()
	e.o.settleRoutes()
	e.settle()
	if syncs.Load() <= before {
		t.Fatal("P1-4: settleRoutes did not call SyncPublicTCP")
	}
	insts, _ := os.ServiceInstances(ctx, "svc_sync", e.env)
	before = syncs.Load()
	e.o.OnEvent(insts[0].NodeID, &agentpb.ContainerEvent{
		Action: "start", InstanceId: insts[0].ID, ContainerId: insts[0].ContainerID, BackendAddr: "127.0.0.1:49999",
	})
	if syncs.Load() <= before {
		t.Fatal("P1-4: OnEvent(start) with changed BackendAddr did not call SyncPublicTCP")
	}

	// 2. P1-5 & P2-20: Preview drain does NOT migrate/block production direct ports;
	// findPublicPortTarget respects DeploymentRegions; migrating auto port keeps RequestedPort == 0.
	prevEnv := &core.Environment{ID: "env_pr_99", OrgID: e.org, ProjectID: e.proj, Name: "pr-99", Kind: core.EnvPreview, Status: core.EnvActive}
	if err := os.CreateEnvironment(ctx, prevEnv); err != nil {
		t.Fatal(err)
	}
	e.service("svc_reg", func(s *core.Service) {
		s.Replicas = 1
		s.Port = 8080
		s.DeploymentRegions = []string{"us-east"}
	})
	n1, _ := e.st.System().Node(ctx, "node1")
	n1.Region = "us-east"
	_ = e.st.System().UpsertNode(ctx, n1)
	n2, _ := e.st.System().Node(ctx, "node2")
	n2.Region = "eu-west"
	_ = e.st.System().UpsertNode(ctx, n2)

	// Direct auto port (RequestedPort == 0) pinned on node1.
	_ = os.SetServicePublicPorts(ctx, "svc_reg", []core.ServicePublicPort{
		{ID: "pp_auto_reg", ContainerPort: 8080, Protocol: core.PublicPortTCP, RequestedPort: 0, HostPort: 24500, Mode: core.PublicPortDirect, ListenerNodeID: "node1"},
	})
	// Only preview instance runs on node1; draining node1 must NOT touch production direct port or block preview move!
	_ = os.CreateInstance(ctx, &core.Instance{
		ID: "ins_prev_only", ServiceID: "svc_reg", EnvironmentID: prevEnv.ID, NodeID: "node1",
		ContainerID: "ctr_prev", State: core.InstanceHealthy, Weight: 1,
	})
	// findPublicPortTarget must respect DeploymentRegions: node2 is eu-west, svc_reg requires us-east -> returns "".
	regPorts, _ := os.ServicePublicPorts(ctx, "svc_reg")
	svcReg, _ := os.Service(ctx, "svc_reg")
	if tgt, err := e.o.findPublicPortTarget(ctx, "node1", svcReg, e.env, regPorts); err != nil || tgt != "" {
		t.Fatalf("P1-5: findPublicPortTarget ignored DeploymentRegions: got %q (%v), want empty", tgt, err)
	}
	// Draining node1 for preview instance must NOT be blocked by production direct port and must keep reservation on node1.
	_ = e.st.System().SetNodeScheduling(ctx, "node1", store.NodeScheduling{Worker: true, Cordoned: true})
	drep, err := e.o.DrainNode(ctx, "node1")
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range drep.Blocked {
		if b.ServiceID == "svc_reg" && b.EnvironmentID == prevEnv.ID {
			t.Fatalf("P1-5: preview instance blocked by production direct port: %+v", b)
		}
	}
	// P2-20: Migrating an auto direct port keeps RequestedPort == 0 while preserving HostPort 24500.
	if err := e.o.migrateDirectPublicPorts(ctx, e.org, "svc_reg", "node2", regPorts); err != nil {
		t.Fatal(err)
	}
	movedPorts, _ := os.ServicePublicPorts(ctx, "svc_reg")
	if len(movedPorts) != 1 || movedPorts[0].ListenerNodeID != "node2" || movedPorts[0].HostPort != 24500 || movedPorts[0].RequestedPort != 0 {
		t.Fatalf("P2-20: migrated auto port = %+v, want node2 HostPort=24500 RequestedPort=0", movedPorts)
	}

	// 3. P1-12: TCPRecordsWanted skips offline listener node and picks online node.
	_ = e.st.System().CreateOrg(ctx, &core.Org{ID: "org_t", Slug: "torg"}, "usr_t", nil)
	_, _ = e.st.Org("org_t").CreateProject(ctx, &core.Project{ID: "prj_t", Slug: "p"})
	_ = e.st.Org("org_t").CreateService(ctx, &core.Service{ID: "svc_t", ProjectID: "prj_t", Slug: "s", DNSLabel: "s", Port: 8080, Replicas: 1})
	_ = e.st.Org("org_t").SetServicePublicPorts(ctx, "svc_t", []core.ServicePublicPort{
		{ID: "pp_off", ContainerPort: 8080, Protocol: core.PublicPortTCP, HostPort: 24601, Mode: core.PublicPortForwarded, ListenerNodeID: "node1"},
		{ID: "pp_on", ContainerPort: 8081, Protocol: core.PublicPortTCP, HostPort: 24602, Mode: core.PublicPortForwarded, ListenerNodeID: "node2"},
	})
	_ = e.st.System().SetNodeStatus(ctx, "node1", core.NodeOffline, time.Now())
	wantDNS, err := e.o.TCPRecordsWanted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if wantDNS["torg-s.tcp.apps.example.com"] != "203.0.113.2" {
		t.Fatalf("P1-12: TCPRecordsWanted = %+v, want offline node1 skipped and online node2 (203.0.113.2) chosen", wantDNS)
	}
	_ = e.st.System().SetNodeStatus(ctx, "node1", core.NodeOnline, time.Now())

	// 4. P2-17: PauseService and ResumeService call notifyPublicPortsDNS.
	dnsBefore := dnsCalls.Load()
	if _, _, err := e.o.PauseService(ctx, e.org, "svc_sync"); err != nil {
		t.Fatal(err)
	}
	if dnsCalls.Load() <= dnsBefore {
		t.Fatal("P2-17: PauseService did not trigger DNS reconciliation")
	}
	dnsBefore = dnsCalls.Load()
	if _, _, err := e.o.ResumeService(ctx, e.org, "svc_sync", "usr_1"); err != nil {
		t.Fatal(err)
	}
	if dnsCalls.Load() <= dnsBefore {
		t.Fatal("P2-17: ResumeService did not trigger DNS reconciliation")
	}

	// 5. P2-21: DeleteService populates TeardownReport.ExternalPorts with service public ports.
	trep, err := e.o.DeleteService(ctx, e.org, "svc_reg")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(trep.ExternalPorts, 24500) {
		t.Fatalf("P2-21: TeardownReport.ExternalPorts = %v, want 24500 included", trep.ExternalPorts)
	}
	e.settle()
}

// P1-5: TakeNodeOffline migrates direct public port reservations (preserving auto RequestedPort=0)
// and moves the service onto an eligible destination node.
func TestTakeNodeOfflineMigratesDirectPublicPorts(t *testing.T) {
	e := newTestEnv(t, 2)
	enableNodeExternal(t, e, "node1", "node2")
	ctx := context.Background()
	n2, _ := e.st.System().Node(ctx, "node2")
	n2.Ingress = true
	_ = e.st.System().UpsertNode(ctx, n2)
	os := e.st.Org(e.org)

	e.service("svc_off", func(s *core.Service) { s.Replicas = 1; s.Port = 8080 })
	if err := os.SetServicePublicPorts(ctx, "svc_off", []core.ServicePublicPort{
		{ID: "pp_off", ContainerPort: 8080, Protocol: core.PublicPortTCP, RequestedPort: 0, HostPort: 24701, Mode: core.PublicPortDirect, ListenerNodeID: "node1"},
	}); err != nil {
		t.Fatal(err)
	}
	d := e.queue("svc_off", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()

	if err := e.o.TakeNodeOffline(ctx, "node1"); err != nil {
		t.Fatalf("TakeNodeOffline: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		n, _ := e.st.System().Node(ctx, "node1")
		if n != nil && n.OfflineState == core.NodeOfflineDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	n, _ := e.st.System().Node(ctx, "node1")
	if n == nil || n.OfflineState != core.NodeOfflineDone {
		t.Fatalf("node1 offline state = %+v, want done", n)
	}
	ports, err := os.ServicePublicPorts(ctx, "svc_off")
	if err != nil || len(ports) != 1 || ports[0].ListenerNodeID != "node2" || ports[0].HostPort != 24701 || ports[0].RequestedPort != 0 {
		t.Fatalf("svc_off ports after TakeNodeOffline = %+v (%v), want node2 HostPort=24701 RequestedPort=0", ports, err)
	}
	e.settle()
}
