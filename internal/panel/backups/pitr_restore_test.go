package backups

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// restorable makes the database restorable for ten minutes after the first base backup: the
// archive says it reaches that far and the storage holds WAL.
func restorable(t *testing.T, e *env, pa *pitrAgents) (from, to time.Time) {
	t.Helper()
	enable(t, e)
	e.now = e.now.Add(10 * time.Minute)
	pa.status = &agentpb.PitrArchiveStatus{Running: true, State: "streaming", Timeline: 1, ArchivedLsn: "0/9000000", ServerLsn: "0/9000000", RecoverableUntilUnix: e.now.Unix()}
	e.m.PitrTick(context.Background())
	e.m.Wait()
	prefix := e.pitrPrefix(t)
	e.s3.objs = []Object{
		{Key: prefix + "wal/00000001/000000010000000000000002.gz", LastModified: e.now.Add(-30 * time.Minute)},
		{Key: prefix + "wal/00000001/000000010000000000000003.gz", LastModified: e.now.Add(-5 * time.Minute)},
		{Key: prefix + "wal/00000001/000000010000000000000004.partial.gz", LastModified: e.now},
		{Key: "berth/" + e.org + "/svc_other/env/pitr/wal/00000001/000000010000000000000009.gz", LastModified: e.now},
	}
	bases, _ := e.ms.Org(e.org).PitrBases(context.Background(), e.db.ID, e.prod.ID, 10)
	return bases[len(bases)-1].FinishedAt, e.now
}

func waitUntil(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// deployWhenQueued plays the orchestrator: when the new service gets a deployment it makes a
// healthy instance for it.
func deployWhenQueued(t *testing.T, e *env, serviceID string) {
	t.Helper()
	ctx := context.Background()
	os := e.ms.Org(e.org)
	go func() {
		for i := 0; i < 2000; i++ {
			deps, _ := os.Deployments(ctx, serviceID, e.prod.ID, 1)
			if len(deps) == 1 {
				deps[0].Status = core.DeployLive
				_ = os.CreateInstance(ctx, &core.Instance{ID: ids.New(ids.Instance), DeploymentID: deps[0].ID, ServiceID: serviceID, EnvironmentID: e.prod.ID,
					NodeID: "nod_db", ContainerID: "ctr_restored", State: core.InstanceHealthy})
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
}

func restoreStatus(t *testing.T, e *env, id string) *PitrRestoreView {
	t.Helper()
	v, err := e.m.PitrRestoreOf(context.Background(), e.org, id)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestPitrRestoreCreatesANewDatabase(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	kicked := 0
	e.m.cfg.Kick = func() { kicked++ }
	from, to := restorable(t, e, pa)
	os := e.ms.Org(e.org)
	target := from.Add(5 * time.Minute)
	if target.After(to) {
		t.Fatal("test setup")
	}
	pa.recovering = 3
	v, err := e.m.PitrRestore(ctx, e.org, e.db.ID, PitrRestoreInput{TargetTime: target, Name: "pg restored", By: "usr_x"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Status != store.PitrRestorePreparing || v.NewServiceID == "" || v.NewServiceID == e.db.ID {
		t.Fatalf("restore = %+v", v)
	}
	// A second restore of the same database waits for this one.
	if _, err := e.m.PitrRestore(ctx, e.org, e.db.ID, PitrRestoreInput{TargetTime: target}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("concurrent restore: %v", err)
	}
	deployWhenQueued(t, e, v.NewServiceID)
	waitUntil(t, "the restore to finish", func() bool { return restoreStatus(t, e, v.ID).Status == store.PitrRestoreSucceeded })
	e.m.Wait()
	done := restoreStatus(t, e, v.ID)
	if done.Error != "" || done.FinishedAt == nil || done.ReplayedUntil == nil {
		t.Fatalf("finished restore = %+v", done)
	}

	// The new service: same kind and version, a new name and slug, one member, its volume on the node.
	ns, err := os.Service(ctx, v.NewServiceID)
	if err != nil {
		t.Fatal(err)
	}
	if ns.Name != "pg restored" || ns.Slug != "pg-restored" || ns.Source.DatabaseKind != "postgres" || ns.Source.DatabaseVersion != e.db.Source.DatabaseVersion || ns.Replicas != 1 || ns.ID == e.db.ID {
		t.Fatalf("new service = %+v", ns)
	}
	if node, _ := os.VolumeNode(ctx, ns.ID, e.prod.ID); node != "nod_db" {
		t.Fatalf("volume node = %q", node)
	}
	if kicked == 0 {
		t.Fatal("the orchestrator was not woken")
	}

	// The volume is built by the agent from the base and the WAL after it, for exactly this target.
	if len(pa.prepares) != 1 {
		t.Fatalf("prepares = %d", len(pa.prepares))
	}
	p := pa.prepares[0]
	prefix := e.pitrPrefix(t)
	// Segment 2 was stored long before the base backup began: not needed.
	wantWAL := []string{prefix + "wal/00000001/000000010000000000000003.gz", prefix + "wal/00000001/000000010000000000000004.partial.gz"}
	bases, _ := os.PitrBases(ctx, e.db.ID, e.prod.ID, 10)
	if p.GetVolume() != "berth-"+e.org+"-"+ns.ID+"-"+e.prod.ID+"-data" || p.GetBaseKey() != bases[len(bases)-1].ObjectKey || !slices.Equal(p.GetWalKeys(), wantWAL) ||
		p.GetTargetTime() != FormatTarget(target) || p.GetLabels()["berth.service"] != ns.ID || p.GetLabels()["berth.org"] != e.org || p.GetDataSubdir() != "" {
		t.Fatalf("prepare = %+v", p)
	}
	for _, k := range p.GetWalKeys() {
		if strings.Contains(k, "svc_other") {
			t.Fatal("another service's WAL in the restore")
		}
	}
	// Recovery is watched, then the new password is set on the new container, not the source.
	var statuses int
	var finish *agentpb.PitrRestoreFinish
	for _, f := range pa.finishes {
		if f.GetContainerId() != "ctr_restored" {
			t.Fatalf("the restore touched %s", f.GetContainerId())
		}
		if f.GetOp() == "status" {
			statuses++
		} else {
			finish = f
		}
	}
	if statuses < 4 || finish == nil {
		t.Fatalf("status polls %d, finish %v", statuses, finish)
	}
	newCreds, err := e.m.dbs.BackupCredentials(ctx, os, ns, e.prod.ID)
	if err != nil {
		t.Fatal(err)
	}
	srcCreds, _ := e.m.dbs.BackupCredentials(ctx, os, e.db, e.prod.ID)
	if finish.GetDbEnv()["PGPASSWORD"] != newCreds["PGPASSWORD"] || newCreds["PGPASSWORD"] == srcCreds["PGPASSWORD"] || newCreds["PGUSER"] != srcCreds["PGUSER"] || newCreds["PGDATABASE"] != srcCreds["PGDATABASE"] {
		t.Fatal("the new database must have its own password and the source's role and database names")
	}
	// The source is untouched and the new database archives on its own prefix.
	if cfg, err := os.PitrConfigOf(ctx, e.db.ID, e.prod.ID); err != nil || !cfg.Enabled {
		t.Fatalf("source config = %+v %v", cfg, err)
	}
	ncfg, err := os.PitrConfigOf(ctx, ns.ID, e.prod.ID)
	if err != nil || !ncfg.Enabled {
		t.Fatalf("the restored database's own archive: %+v %v", ncfg, err)
	}
	last := pa.archive[len(pa.archive)-1]
	if last.GetContainerId() != "ctr_restored" || !strings.Contains(last.GetPrefix(), ns.ID) || strings.Contains(last.GetPrefix(), e.db.ID) {
		t.Fatalf("the new archive = %+v", last)
	}
	// The restore is listed with the source.
	view, _ := e.m.PitrView(ctx, e.org, e.db.ID, "")
	if len(view.Restores) != 1 || view.Restores[0].ID != v.ID {
		t.Fatalf("restores = %+v", view.Restores)
	}
}

func TestPitrRestoreTargetMustBeRestorable(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	from, to := restorable(t, e, pa)
	// A gap in the middle: nothing across it.
	gapStart := from.Add(3 * time.Minute)
	if _, err := e.ms.Org(e.org).AddPitrGap(ctx, &store.PitrGap{ServiceID: e.db.ID, EnvironmentID: e.prod.ID, Timeline: 1, FromLSN: "0/5000000", ToLSN: "0/6000000",
		From: gapStart, To: gapStart.Add(time.Minute), Reason: "slot_lost"}); err != nil {
		t.Fatal(err)
	}
	for name, at := range map[string]time.Time{
		"before the first base finished": from.Add(-time.Second),
		"after the archive's end":        to.Add(time.Second),
		"across the gap":                 gapStart.Add(2 * time.Minute),
		"inside the gap":                 gapStart.Add(30 * time.Second),
		"the zero time":                  {},
	} {
		_, err := e.m.PitrRestore(ctx, e.org, e.db.ID, PitrRestoreInput{TargetTime: at})
		if err == nil || (at != (time.Time{}) && inputCode(err) != CodePitrOutOfRange) {
			t.Errorf("%s: %v", name, err)
		}
	}
	v, err := e.m.PitrRestore(ctx, e.org, e.db.ID, PitrRestoreInput{TargetTime: from.Add(time.Minute)})
	if err != nil {
		t.Fatalf("before the gap: %v", err)
	}
	deployWhenQueued(t, e, v.NewServiceID)
	waitUntil(t, "the restore", func() bool { return restoreStatus(t, e, v.ID).Status == store.PitrRestoreSucceeded })
	e.m.Wait()
	// The message says what can be restored.
	_, err = e.m.PitrRestore(ctx, e.org, e.db.ID, PitrRestoreInput{TargetTime: to.Add(time.Hour)})
	if !strings.Contains(err.Error(), "outside what can be restored") || !strings.Contains(err.Error(), "to") {
		t.Fatalf("message = %v", err)
	}
}

func TestPitrRestoreFailureIsReportedWithoutSecrets(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	from, _ := restorable(t, e, pa)
	pa.prepareErr = "read the base backup: access denied for key s3-secret-key-0123456789"
	v, err := e.m.PitrRestore(ctx, e.org, e.db.ID, PitrRestoreInput{TargetTime: from.Add(time.Minute), By: "usr_x"})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the failure", func() bool { return restoreStatus(t, e, v.ID).Status == store.PitrRestoreFailed })
	e.m.Wait()
	got := restoreStatus(t, e, v.ID)
	if !strings.Contains(got.Error, "prepare the data volume") || strings.Contains(got.Error, "s3-secret-key-0123456789") {
		t.Fatalf("error = %q", got.Error)
	}
	// A deployment was never queued for a volume that was never built, and a new restore may be tried.
	os := e.ms.Org(e.org)
	if deps, _ := os.Deployments(ctx, v.NewServiceID, e.prod.ID, 5); len(deps) != 0 {
		t.Fatalf("deployments of a failed restore: %d", len(deps))
	}
	pa.prepareErr = ""
	v2, err := e.m.PitrRestore(ctx, e.org, e.db.ID, PitrRestoreInput{TargetTime: from.Add(time.Minute), Name: "second try"})
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	deployWhenQueued(t, e, v2.NewServiceID)
	waitUntil(t, "the second restore", func() bool { return restoreStatus(t, e, v2.ID).Status == store.PitrRestoreSucceeded })
	e.m.Wait()
}

func TestPitrRestoreFailsWhenTheDatabaseDoesNotStart(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	from, _ := restorable(t, e, pa)
	v, err := e.m.PitrRestore(ctx, e.org, e.db.ID, PitrRestoreInput{TargetTime: from.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	os := e.ms.Org(e.org)
	go func() {
		for i := 0; i < 2000; i++ {
			if deps, _ := os.Deployments(ctx, v.NewServiceID, e.prod.ID, 1); len(deps) == 1 {
				_ = os.UpdateDeploymentStatus(ctx, deps[0].ID, core.DeployQueued, core.DeployFailed, "container exited with code 1", time.Now())
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	waitUntil(t, "the failure", func() bool { return restoreStatus(t, e, v.ID).Status == store.PitrRestoreFailed })
	e.m.Wait()
	if got := restoreStatus(t, e, v.ID); !strings.Contains(got.Error, "did not start") || !strings.Contains(got.Error, "exited with code 1") {
		t.Fatalf("error = %q", got.Error)
	}
}

func TestPitrRestoreResumesAfterAPanelRestart(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	from, _ := restorable(t, e, pa)
	os := e.ms.Org(e.org)
	// A restore that was replaying when the panel stopped, and one still building its volume.
	creds := databases.Credentials{User: "app", Database: "app", Password: databases.Password(32)}
	ns := &core.Service{ProjectID: e.db.ProjectID, Name: "resumed", Slug: "resumed", Source: e.db.Source}
	ns.Defaults()
	_ = databases.Normalize(ns)
	if err := e.m.dbs.Create(ctx, e.ms, e.org, ns, databases.CreateOptions{Credentials: &creds}); err != nil {
		t.Fatal(err)
	}
	d := &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: ns.ID, EnvironmentID: e.prod.ID, Status: core.DeployLive}
	_ = os.CreateDeployment(ctx, d)
	_ = os.CreateInstance(ctx, &core.Instance{ID: ids.New(ids.Instance), DeploymentID: d.ID, ServiceID: ns.ID, EnvironmentID: e.prod.ID, NodeID: "nod_db", ContainerID: "ctr_restored", State: core.InstanceHealthy})
	replaying := &store.PitrRestore{SourceServiceID: e.db.ID, SourceEnvironmentID: e.prod.ID, NewServiceID: ns.ID, NewEnvironmentID: e.prod.ID, NodeID: "nod_db",
		TargetTime: from.Add(time.Minute), Status: store.PitrRestoreReplaying}
	preparing := &store.PitrRestore{SourceServiceID: e.db.ID, SourceEnvironmentID: e.prod.ID, NewServiceID: "svc_gone", NewEnvironmentID: e.prod.ID, NodeID: "nod_db",
		TargetTime: from.Add(time.Minute), Status: store.PitrRestorePreparing}
	for _, r := range []*store.PitrRestore{replaying, preparing} {
		if err := os.CreatePitrRestore(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	e.m.resumeRestores(ctx)
	waitUntil(t, "the resumed restore", func() bool { return restoreStatus(t, e, replaying.ID).Status == store.PitrRestoreSucceeded })
	e.m.Wait()
	if len(pa.prepares) != 0 {
		t.Fatal("a resumed restore built the volume again")
	}
	got := restoreStatus(t, e, preparing.ID)
	if got.Status != store.PitrRestoreFailed || !strings.Contains(got.Error, "panel restarted") {
		t.Fatalf("interrupted restore = %+v", got)
	}
}
