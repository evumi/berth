package previews_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cron"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/previews"
	"github.com/evumi/berth/internal/panel/store"
)

func TestArchivedForkStillRequiresApproval(t *testing.T) {
	w := newWorld(t)
	w.send("pull_request", pr(w.a, "opened", 19, sha1, 999))
	env := w.previewEnv(w.a, 19)
	os := w.db.Org(w.a.org.ID)
	w.must(os.UpdateEnvironmentStatus(w.ctx, env.ID, core.EnvPending, core.EnvArchived, "", time.Time{}))
	before := len(w.deployments(w.a, w.a.web, env.ID))
	if _, err := w.m.Wake(w.ctx, w.a.org.ID, env.ID); err != nil {
		t.Fatal(err)
	}
	if got := w.previewEnv(w.a, 19); got.Status != core.EnvPending {
		t.Fatalf("fork resumed without approval: %s", got.Status)
	}
	if len(w.deployments(w.a, w.a.web, env.ID)) != before {
		t.Fatal("fork queued work before approval")
	}
}

type archiveCronHooks struct{ *cron.Manager }

func (archiveCronHooks) SnapshotPreview(context.Context, string, *core.Environment) error {
	return nil
}

func (h archiveCronHooks) Drop(ctx context.Context, org, env string) error {
	return h.Reclaim(ctx, org, env)
}

type archiveCronOrch struct {
	removed [][3]string
	err     error
}

func (*archiveCronOrch) JobContainer(context.Context, string, string, string, []string) (*deploy.JobTarget, error) {
	return nil, errors.New("archive must not create a new execution")
}

func (o *archiveCronOrch) RemoveJob(node, org, run string) error {
	o.removed = append(o.removed, [3]string{node, org, run})
	return o.err
}

func (*archiveCronOrch) QueueJobRemoval(string, string, string) {}
func (*archiveCronOrch) PredeployActive(string) bool            { return false }

func TestArchiveReclaimsMigratedUnknownCronBeyondHistoryWithoutHello(t *testing.T) {
	w := newWorld(t)
	w.send("pull_request", pr(w.a, "opened", 20, sha1, w.a.repo))
	env := w.previewEnv(w.a, 20)
	os := w.db.Org(w.a.org.ID)
	j := &store.CronJob{ProjectID: w.a.project.ID, ServiceID: w.a.web.ID, Source: "ui", Enabled: true,
		Cron: berthjson.Cron{Name: "cleanup", Schedule: "@hourly", Kind: "command", Command: []string{"cleanup"}, TimeoutSeconds: 60}}
	w.must(os.CreateCronJob(w.ctx, j))
	legacy := &store.CronRun{ID: "legacy-before-recovery-migration", JobID: j.ID, EnvironmentID: env.ID,
		Trigger: store.TriggerManual, Status: store.RunRunning, NodeID: "original-node", CreatedAt: w.clk.Now().Add(-24 * time.Hour)}
	w.must(os.CreateCronRun(w.ctx, legacy, time.Time{}))
	orch := &archiveCronOrch{err: errors.New("original node unavailable")}
	cm := &cron.Manager{Store: w.db, Orch: orch, Now: w.clk.Now}
	cm.Recover(w.ctx)
	got, err := os.CronRun(w.ctx, legacy.ID)
	w.must(err)
	if got.Status != store.RunResultUnknown || len(orch.removed) != 0 {
		t.Fatalf("ordinary recovery discarded execution evidence: run=%+v removed=%v", got, orch.removed)
	}
	for i := range store.CronRunsKept + 5 {
		r := &store.CronRun{ID: fmt.Sprintf("new-%02d", i), JobID: j.ID, EnvironmentID: env.ID,
			Trigger: store.TriggerSchedule, Status: store.RunSkipped, CreatedAt: w.clk.Now().Add(time.Duration(i) * time.Second)}
		w.must(os.CreateCronRun(w.ctx, r, time.Time{}))
	}
	w.must(os.UpdateEnvironmentStatus(w.ctx, env.ID, core.EnvActive, core.EnvArchiving, "", time.Time{}))
	pm := previews.New(previews.Config{Now: w.clk.Now}, previews.Deps{Store: w.db, Config: archiveCronHooks{cm}})
	pm.Sweep(w.ctx)
	gotEnv, err := os.Environment(w.ctx, env.ID)
	w.must(err)
	if gotEnv.Status != core.EnvArchiving {
		t.Fatalf("archive completed without acknowledged Cron cleanup: %s", gotEnv.Status)
	}
	orch.err = nil
	pm.Sweep(w.ctx)
	gotEnv, err = os.Environment(w.ctx, env.ID)
	w.must(err)
	if gotEnv.Status != core.EnvArchived {
		t.Fatalf("archive still waits for another Hello: %s", gotEnv.Status)
	}
	if len(orch.removed) != 2 {
		t.Fatalf("expected retry of retained original execution: %v", orch.removed)
	}
	for _, call := range orch.removed {
		if call != [3]string{legacy.NodeID, w.a.org.ID, legacy.ID} {
			t.Fatalf("cleanup moved execution or tenant: %v", call)
		}
	}
	got, err = os.CronRun(w.ctx, legacy.ID)
	w.must(err)
	if got.Status != store.RunResultUnknown {
		t.Fatalf("cleanup invented an execution result: %+v", got)
	}
}
