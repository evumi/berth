package cron

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type reclaimOrch struct {
	*fakeOrch
	removed [][3]string
	err     error
}

func (o *reclaimOrch) RemoveJob(node, org, run string) error {
	o.removed = append(o.removed, [3]string{node, org, run})
	return o.err
}

func TestReclaimFindsOldUnknownRunsWithoutHello(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	env := &core.Environment{ID: "preview", ProjectID: w.project, Name: "pr-1", Kind: core.EnvPreview, Status: core.EnvArchiving}
	must(t, w.os.CreateEnvironment(ctx, env))
	j := w.job(t, "cleanup", "@hourly", cmdTarget)
	old := w.clock.Add(-24 * time.Hour)
	// An old schema cannot identify the execution kind, but preserves the original node.
	legacy := &store.CronRun{ID: "legacy", JobID: j.ID, EnvironmentID: env.ID, Trigger: store.TriggerManual,
		Status: store.RunResultUnknown, NodeID: "original-node", CreatedAt: old, FinishedAt: old}
	must(t, w.os.CreateCronRun(ctx, legacy, time.Time{}))
	recovering := &store.CronRun{ID: "recovering", JobID: j.ID, EnvironmentID: env.ID, Trigger: store.TriggerManual,
		Status: store.RunRecovering, ExecutionKind: "command", NodeID: "recovery-node", CreatedAt: old.Add(time.Second)}
	must(t, w.os.CreateCronRun(ctx, recovering, time.Time{}))
	for i := range store.CronRunsKept + 5 {
		r := &store.CronRun{ID: fmt.Sprintf("new-%02d", i), JobID: j.ID, EnvironmentID: env.ID, Trigger: store.TriggerSchedule,
			Status: store.RunSkipped, CreatedAt: w.clock.Add(time.Duration(i) * time.Second)}
		must(t, w.os.CreateCronRun(ctx, r, time.Time{}))
	}
	queued := &store.CronRun{ID: "queued", JobID: j.ID, EnvironmentID: env.ID, Trigger: store.TriggerManual,
		Status: store.RunQueued, CreatedAt: w.clock.Add(time.Hour)}
	must(t, w.os.CreateCronRun(ctx, queued, time.Time{}))
	for _, id := range []string{legacy.ID, recovering.ID} {
		if _, err := w.os.CronRun(ctx, id); err != nil {
			t.Fatalf("old execution identity pruned: %v", err)
		}
	}
	listed, err := w.os.CronRuns(ctx, j.ID, env.ID, 50)
	must(t, err)
	if len(listed) != 50 || listed[len(listed)-1].ID == legacy.ID {
		t.Fatalf("history page unexpectedly contains legacy run: %+v", listed)
	}
	// Other environments and tenants are outside this cleanup even on the same node.
	prod := &store.CronRun{ID: "production", JobID: j.ID, EnvironmentID: w.prod, Trigger: store.TriggerManual,
		Status: store.RunResultUnknown, NodeID: legacy.NodeID, CreatedAt: old}
	must(t, w.os.CreateCronRun(ctx, prod, time.Time{}))
	if _, err := w.st.Org("other-org").CronRunsForCleanup(ctx, env.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org cleanup enumeration: %v", err)
	}
	orch := &reclaimOrch{fakeOrch: w.orch}
	w.m.Orch = orch
	must(t, w.m.Reclaim(ctx, w.org, env.ID))
	want := [][3]string{{legacy.NodeID, w.org, legacy.ID}, {recovering.NodeID, w.org, recovering.ID}}
	if !reflect.DeepEqual(orch.removed, want) {
		t.Fatalf("scoped removals = %v, want %v", orch.removed, want)
	}
	got, err := w.os.CronRun(ctx, legacy.ID)
	must(t, err)
	if got.Status != store.RunResultUnknown || len(w.agents.jobs) != 0 {
		t.Fatal("reclamation changed an unknown result or replayed execution")
	}
	got, err = w.os.CronRun(ctx, queued.ID)
	must(t, err)
	if got.Status != store.RunCancelled || !got.CancelRequested {
		t.Fatalf("queued work survived preview reclamation: %+v", got)
	}
}

func TestReclaimRequiresScopedPreviewDataRemoval(t *testing.T) {
	for _, status := range []core.EnvStatus{core.EnvActive, core.EnvSleeping, core.EnvPending, core.EnvArchiving, core.EnvArchived, core.EnvDeleted} {
		t.Run(string(status), func(t *testing.T) {
			w := newWorld(t)
			ctx := context.Background()
			env := &core.Environment{ID: "preview", ProjectID: w.project, Name: "pr-1", Kind: core.EnvPreview, Status: status}
			must(t, w.os.CreateEnvironment(ctx, env))
			j := w.job(t, "cleanup", "@hourly", cmdTarget)
			r := &store.CronRun{JobID: j.ID, EnvironmentID: env.ID, Trigger: store.TriggerManual,
				Status: store.RunResultUnknown, NodeID: "original-node"}
			must(t, w.os.CreateCronRun(ctx, r, time.Time{}))
			orch := &reclaimOrch{fakeOrch: w.orch}
			w.m.Orch = orch
			if err := w.m.Reclaim(ctx, "other-org", env.ID); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("cross-org reclaim: %v", err)
			}
			if err := w.m.Reclaim(ctx, w.org, w.prod); !errors.Is(err, core.ErrConflict) {
				t.Fatalf("production reclaim: %v", err)
			}
			err := w.m.Reclaim(ctx, w.org, env.ID)
			if status.RemovesData() {
				must(t, err)
				if len(orch.removed) != 1 {
					t.Fatalf("missing explicit cleanup: %v", orch.removed)
				}
			} else if !errors.Is(err, core.ErrConflict) || len(orch.removed) != 0 {
				t.Fatalf("cleanup without lifecycle authorization: err=%v removed=%v", err, orch.removed)
			}
		})
	}
}

func TestReclaimPropagatesUnconfirmedRemoval(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	env := &core.Environment{ID: "preview", ProjectID: w.project, Name: "pr-1", Kind: core.EnvPreview, Status: core.EnvArchiving}
	must(t, w.os.CreateEnvironment(ctx, env))
	j := w.job(t, "cleanup", "@hourly", cmdTarget)
	r := &store.CronRun{JobID: j.ID, EnvironmentID: env.ID, Trigger: store.TriggerManual,
		Status: store.RunResultUnknown, NodeID: "offline-node"}
	must(t, w.os.CreateCronRun(ctx, r, time.Time{}))
	offline := errors.New("original node is offline")
	w.m.Orch = &reclaimOrch{fakeOrch: w.orch, err: offline}
	if err := w.m.Reclaim(ctx, w.org, env.ID); !errors.Is(err, offline) {
		t.Fatalf("unconfirmed cleanup was hidden: %v", err)
	}
}
