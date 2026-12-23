package sqlite

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestSetNodeWarningWritesOnlyWarnings(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	sys := db.System()
	must(t, sys.UpsertNode(ctx, &core.Node{ID: "n1", Status: core.NodeOnline, BackendIP: "100.64.0.1", Warnings: []string{"relayed"}}))
	must(t, sys.SetNodeStatus(ctx, "n1", core.NodeOffline, time.Now()))
	must(t, sys.SetNodeWarning(ctx, "n1", "degraded", true))
	must(t, sys.SetNodeWarning(ctx, "n1", "degraded", true)) // idempotent
	n, err := sys.Node(ctx, "n1")
	must(t, err)
	if n.Status != core.NodeOffline || !slices.Equal(n.Warnings, []string{"relayed", "degraded"}) {
		t.Fatalf("node %s %v", n.Status, n.Warnings)
	}
	must(t, sys.SetNodeWarning(ctx, "n1", "degraded", false))
	n, _ = sys.Node(ctx, "n1")
	if !slices.Equal(n.Warnings, []string{"relayed"}) {
		t.Fatalf("warnings %v", n.Warnings)
	}
	if err := sys.SetNodeWarning(ctx, "nope", "x", true); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing node: %v", err)
	}
}

func TestVolumeNodePin(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	if n, err := os.VolumeNode(ctx, g.service.ID, g.prod.ID); err != nil || n != "" {
		t.Fatalf("empty pin: %q %v", n, err)
	}
	must(t, os.SetVolumeNode(ctx, g.service.ID, g.prod.ID, "node1"))
	must(t, os.SetVolumeNode(ctx, g.service.ID, g.prod.ID, "node2"))
	if n, _ := os.VolumeNode(ctx, g.service.ID, g.prod.ID); n != "node2" {
		t.Fatalf("pin %q", n)
	}
	if n, _ := os.VolumeNode(ctx, g.service.ID, g.preview.ID); n != "" {
		t.Fatalf("preview shares production's pin: %q", n)
	}
	must(t, os.SetVolumeNode(ctx, g.service.ID, g.prod.ID, ""))
	if n, _ := os.VolumeNode(ctx, g.service.ID, g.prod.ID); n != "" {
		t.Fatalf("cleared pin %q", n)
	}
	must(t, os.SetVolumeNode(ctx, g.service.ID, g.prod.ID, "node1"))
	must(t, os.DeleteService(ctx, g.service.ID))
	if n, _ := os.VolumeNode(ctx, g.service.ID, g.prod.ID); n != "" {
		t.Fatalf("pin outlives its service: %q", n)
	}
}

// Rows written before 0015: a service with volumes that is neither stateful nor volume_overlap
// becomes stateful (one replica) or, if it already ran several replicas, volume_overlap.
func TestMigrationVolumesImplyStateful(t *testing.T) {
	skipPG(t) // edits or reads the SQLite schema directly
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	mk := func(slug string, replicas int, src core.Source) string {
		s := &core.Service{ProjectID: g.project.ID, Slug: slug, Name: slug, Source: src, Replicas: replicas,
			Strategy: core.StrategyBlueGreen, Volumes: []core.Volume{{Name: "d", MountPath: "/d"}}}
		must(t, os.CreateService(ctx, s))
		return s.ID
	}
	img := core.Source{Type: core.SourceImage, Image: "nginx"}
	one, many := mk("one", 1, img), mk("many", 3, img)
	dbs := mk("pg", 2, core.Source{Type: core.SourceDatabase, Image: "postgres:17"})
	if _, err := db.db.Exec(`UPDATE services SET stateful = 0, volume_overlap = 0`); err != nil {
		t.Fatal(err)
	}
	body, err := migrationFS.ReadFile("migrations/0015_volume_node_pin.sql")
	must(t, err)
	i := strings.Index(string(body), "-- A service with volumes is stateful")
	if _, err := db.db.Exec(string(body)[i:]); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string][2]bool{one: {true, false}, many: {false, true}, dbs: {true, false}} {
		var stateful, overlap, replicas int
		var strategy string
		must(t, db.db.QueryRow(`SELECT stateful, volume_overlap, replicas, strategy FROM services WHERE id = ?`, id).Scan(&stateful, &overlap, &replicas, &strategy))
		if (stateful == 1) != want[0] || (overlap == 1) != want[1] || stateful == 1 && (replicas != 1 || strategy != "recreate") {
			t.Errorf("%s: stateful=%d overlap=%d replicas=%d strategy=%s", id, stateful, overlap, replicas, strategy)
		}
	}
}

func TestDBMembers(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	put := func(ord int, node string, role core.DBRole) error {
		return os.PutDBMember(ctx, &core.DBMember{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Ordinal: ord, NodeID: node, Role: role})
	}
	must(t, put(0, "n1", core.DBPrimary))
	must(t, put(2, "n3", core.DBSyncing))
	must(t, put(1, "n2", core.DBReplica))
	if err := put(1, "n2", core.DBPrimary); err == nil {
		t.Fatal("second primary accepted")
	}
	ms, err := os.DBMembers(ctx, g.service.ID, g.prod.ID)
	must(t, err)
	if len(ms) != 3 || ms[0].Ordinal != 0 || ms[1].NodeID != "n2" || ms[2].Role != core.DBSyncing || ms[0].CreatedAt.IsZero() {
		t.Fatalf("members %+v", ms)
	}
	ms[1].PromotionPending = true
	must(t, os.PutDBMember(ctx, &ms[1]))
	ms, err = os.DBMembers(ctx, g.service.ID, g.prod.ID)
	must(t, err)
	if !ms[1].PromotionPending {
		t.Fatal("promotion marker not persisted")
	}
	must(t, os.SetDBPrimary(ctx, g.service.ID, g.prod.ID, 1))
	ms, _ = os.DBMembers(ctx, g.service.ID, g.prod.ID)
	if ms[1].PromotionPending || ms[0].Role != core.DBReplica || ms[1].Role != core.DBPrimary || ms[2].Role != core.DBSyncing {
		t.Fatalf("after switchover %+v", ms)
	}
	if err := os.SetDBPrimary(ctx, g.service.ID, g.prod.ID, 7); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing member: %v", err)
	}
	if ms, _ := os.DBMembers(ctx, g.service.ID, g.preview.ID); len(ms) != 0 {
		t.Fatalf("preview shares production's members: %+v", ms)
	}
	must(t, os.DeleteDBMember(ctx, g.service.ID, g.prod.ID, 2))
	must(t, os.DeleteService(ctx, g.service.ID))
	if ms, _ := os.DBMembers(ctx, g.service.ID, g.prod.ID); len(ms) != 0 {
		t.Fatalf("members outlive their service: %+v", ms)
	}
}

func TestDataNodeIDs(t *testing.T) {
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 111)
	ctx, os := context.Background(), db.Org(g.org.ID)
	check := func(want ...string) {
		t.Helper()
		got, err := os.DataNodeIDs(ctx)
		must(t, err)
		if !slices.Equal(got, want) {
			t.Fatalf("data nodes %v, want %v", got, want)
		}
	}
	check()
	g.instance.State = core.InstanceStopped
	must(t, os.UpdateInstance(ctx, g.instance))
	must(t, os.PutDBMember(ctx, &core.DBMember{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, NodeID: g.instance.NodeID, Role: core.DBPrimary}))
	must(t, os.PutDBMember(ctx, &core.DBMember{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Ordinal: 1, Role: core.DBSyncing}))
	check(g.instance.NodeID)
	must(t, os.SetVolumeNode(ctx, g.service.ID, g.prod.ID, g.instance.NodeID))
	check(g.instance.NodeID)
	must(t, os.DeleteDBMember(ctx, g.service.ID, g.prod.ID, 0))
	check(g.instance.NodeID)

	must(t, os.SetVolumeNode(ctx, g.service.ID, g.preview.ID, "preview"))
	must(t, os.PutDBMember(ctx, &core.DBMember{ServiceID: g.service.ID, EnvironmentID: g.preview.ID, NodeID: "replica", Role: core.DBReplica}))
	for _, status := range []core.EnvStatus{core.EnvSleeping, core.EnvArchiving, core.EnvArchived, core.EnvDeleted} {
		g.preview.Status = status
		must(t, os.UpdateEnvironment(ctx, g.preview))
		if status.RemovesData() {
			check(g.instance.NodeID)
		} else {
			check(g.instance.NodeID, "preview", "replica")
		}
	}
	must(t, os.MarkServiceDeleting(ctx, g.service.ID))
	check()
}

func TestDataNodeIDsIncludesSandboxesAndCrossTenantIsolation(t *testing.T) {
	db := openTest(t)
	gA := buildGraph(t, db, "alpha", 201)
	gB := buildGraph(t, db, "beta", 202)
	ctx := context.Background()
	orgA := db.Org(gA.org.ID)
	orgB := db.Org(gB.org.ID)

	now := time.Now().UTC().Truncate(time.Second)
	mkSandbox := func(os interface {
		CreateSandbox(context.Context, *core.Sandbox) error
	}, id, nodeID string, storage core.SandboxStorageMode, lifecycle core.SandboxLifecycleMode, status core.SandboxStatus) {
		t.Helper()
		must(t, os.CreateSandbox(ctx, &core.Sandbox{
			ID:                 id,
			Name:               id,
			Template:           "alpine",
			Image:              "alpine:3.21",
			NodeID:             nodeID,
			Status:             status,
			CPUMilli:           500,
			MemoryMB:           256,
			DiskMB:             512,
			NetworkMode:        core.SandboxNetworkIsolated,
			RuntimeMode:        core.SandboxRuntimeRunsc,
			RootfsMode:         core.SandboxRootfsReadonly,
			StorageMode:        storage,
			WorkspaceMode:      core.SandboxWorkspaceWrite,
			LifecycleMode:      lifecycle,
			IdleAction:         core.SandboxIdleKill,
			IdleTimeoutSeconds: 300,
			TokenEpoch:         1,
			CreatedAt:          now,
		}))
	}

	// Running volume sandbox, stopped volume sandbox, and paused persistent tmpfs sandbox all protect their node.
	mkSandbox(orgA, "sbx_vol_run", "n_vol_run", core.SandboxStorageVolume, core.SandboxLifecycleEphemeral, core.SandboxRunning)
	mkSandbox(orgA, "sbx_vol_stop", "n_vol_stop", core.SandboxStorageVolume, core.SandboxLifecycleEphemeral, core.SandboxStopped)
	mkSandbox(orgA, "sbx_persist", "n_persist", core.SandboxStorageTmpfs, core.SandboxLifecyclePersistent, core.SandboxPaused)
	// Ephemeral tmpfs and terminal failed/expired sandboxes must NOT pin nodes.
	mkSandbox(orgA, "sbx_ephem", "n_ephem", core.SandboxStorageTmpfs, core.SandboxLifecycleEphemeral, core.SandboxRunning)
	mkSandbox(orgA, "sbx_failed", "n_failed", core.SandboxStorageVolume, core.SandboxLifecyclePersistent, core.SandboxFailed)
	mkSandbox(orgA, "sbx_expired", "n_expired", core.SandboxStorageVolume, core.SandboxLifecyclePersistent, core.SandboxExpired)
	// Another org's volume sandbox must stay strictly isolated to orgB.
	mkSandbox(orgB, "sbx_beta_vol", "n_beta_vol", core.SandboxStorageVolume, core.SandboxLifecyclePersistent, core.SandboxStopped)

	gotA, err := orgA.DataNodeIDs(ctx)
	must(t, err)
	wantA := []string{"n_persist", "n_vol_run", "n_vol_stop"}
	if !slices.Equal(gotA, wantA) {
		t.Fatalf("orgA DataNodeIDs = %v, want %v", gotA, wantA)
	}

	gotB, err := orgB.DataNodeIDs(ctx)
	must(t, err)
	wantB := []string{"n_beta_vol"}
	if !slices.Equal(gotB, wantB) {
		t.Fatalf("orgB DataNodeIDs = %v, want %v", gotB, wantB)
	}

	// Deleting a volume sandbox removes its node from DataNodeIDs.
	must(t, orgA.DeleteSandbox(ctx, "sbx_vol_stop"))
	gotA, err = orgA.DataNodeIDs(ctx)
	must(t, err)
	wantA = []string{"n_persist", "n_vol_run"}
	if !slices.Equal(gotA, wantA) {
		t.Fatalf("orgA DataNodeIDs after delete = %v, want %v", gotA, wantA)
	}
}
