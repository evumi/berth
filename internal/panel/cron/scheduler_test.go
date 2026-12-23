package cron

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// liveCounter counts LiveDeployment reads per service|env pair.
type liveCounter struct {
	store.Store
	mu    sync.Mutex
	reads map[string]int
}

func (c *liveCounter) Org(id string) store.OrgStore { return &liveCountingOrg{c.Store.Org(id), c} }

func (c *liveCounter) total() (n int, max int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, v := range c.reads {
		n += v
		if v > max {
			max = v
		}
	}
	return n, max
}

type liveCountingOrg struct {
	store.OrgStore
	c *liveCounter
}

func (o *liveCountingOrg) LiveDeployment(ctx context.Context, svcID, envID string) (*core.Deployment, error) {
	o.c.mu.Lock()
	o.c.reads[svcID+"|"+envID]++
	o.c.mu.Unlock()
	return o.OrgStore.LiveDeployment(ctx, svcID, envID)
}

// Several preview jobs share one tick's live deployment reads: each pair is read once, due or
// not, and the target and pause checks still see the same deployment.
func TestEvaluateReadsEachLivePairOncePerTick(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	for _, id := range []string{"pr1", "pr2", "pr3"} {
		must(t, w.os.CreateEnvironment(ctx, &core.Environment{ID: id, ProjectID: w.project, Kind: core.EnvPreview, Name: id, Status: core.EnvActive}))
	}
	// pr2 is newest, pr3 has no image: the shared jobs target pr2.
	must(t, w.os.CreateDeployment(ctx, &core.Deployment{ID: "d1", ServiceID: w.svc.ID, EnvironmentID: "pr1", Status: core.DeployLive, Image: "app:1", CreatedAt: w.clock}))
	must(t, w.os.CreateDeployment(ctx, &core.Deployment{ID: "d2", ServiceID: w.svc.ID, EnvironmentID: "pr2", Status: core.DeployLive, Image: "app:1", CreatedAt: w.clock.Add(time.Second)}))
	must(t, w.os.CreateDeployment(ctx, &core.Deployment{ID: "d3", ServiceID: w.svc.ID, EnvironmentID: "pr3", Status: core.DeployLive, CreatedAt: w.clock.Add(2 * time.Second)}))
	var jobs []string
	for _, schedule := range []string{"* * * * *", "* * * * *", "0 0 1 1 *"} {
		j, err := w.m.CreateJob(ctx, w.org, w.project, JobInput{EnvironmentID: "preview", ServiceID: w.svc.ID, Name: new("shared" + strconv.Itoa(len(jobs))), Schedule: new(schedule), Target: &cmdTarget}, "usr_a")
		must(t, err)
		jobs = append(jobs, j.ID)
	}
	w.job(t, "prod", "* * * * *", cmdTarget)

	c := &liveCounter{Store: w.st, reads: map[string]int{}}
	w.m.Store = c
	w.clock = w.clock.Add(time.Minute)
	w.m.Evaluate(ctx, w.clock)

	if n, max := c.total(); max != 1 || n > 4 {
		t.Fatalf("live reads %v: want each of at most 4 pairs read once", c.reads)
	}
	for i, id := range jobs[:2] {
		runs, err := w.os.CronRuns(ctx, id, "", 10)
		must(t, err)
		if len(runs) != 1 || runs[0].EnvironmentID != "pr2" {
			t.Fatalf("job %d runs %+v, want one in pr2", i, runs)
		}
	}
	if runs, _ := w.os.CronRuns(ctx, jobs[2], "", 10); len(runs) != 0 {
		t.Fatalf("job not due ran: %+v", runs)
	}
}

// A cursor written while the machine's clock was ahead must not stop the job until that time.
func TestCursorAheadOfTheClock(t *testing.T) {
	for _, tc := range []struct {
		name string
		lead time.Duration
		runs int
	}{
		{"a small step back does not repeat the slot", 5 * time.Minute, 0},
		{"a wrong clock does not stop the job", 30 * 24 * time.Hour, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			ctx := context.Background()
			j := w.job(t, "every-minute", "* * * * *", cmdTarget)
			must(t, w.os.SetCronCursor(ctx, j.ID, w.prod, w.clock.Truncate(time.Minute).Add(tc.lead)))
			w.m.Evaluate(ctx, w.clock)
			if rs := w.runs(t, j.ID); len(rs) != tc.runs {
				t.Fatalf("%d runs, want %d", len(rs), tc.runs)
			}
			w.m.Evaluate(ctx, w.clock.Add(time.Second))
			if rs := w.runs(t, j.ID); len(rs) != tc.runs {
				t.Fatalf("%d runs after a second look, want %d", len(rs), tc.runs)
			}
		})
	}
}

type failingLive struct {
	store.Store
	err    error
	failOn func(svcID, envID string) bool
}

func (f *failingLive) Org(id string) store.OrgStore { return &failingLiveOrg{f.Store.Org(id), f} }

type failingLiveOrg struct {
	store.OrgStore
	f *failingLive
}

func (o *failingLiveOrg) LiveDeployment(ctx context.Context, svcID, envID string) (*core.Deployment, error) {
	if o.f.err != nil && (o.f.failOn == nil || o.f.failOn(svcID, envID)) {
		return nil, o.f.err
	}
	return o.OrgStore.LiveDeployment(ctx, svcID, envID)
}

// A slot whose evaluation could not read the store runs once the store answers.
func TestSlotSurvivesAFailedRead(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	j := w.job(t, "hourly", "0 * * * *", cmdTarget)
	must(t, w.os.SetCronCursor(ctx, j.ID, w.prod, time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)))
	f := &failingLive{Store: w.st, err: errors.New("database is locked")}
	w.m.Store = f
	w.clock = time.Date(2026, 10, 26, 11, 0, 5, 0, time.UTC)
	w.m.Evaluate(ctx, w.clock)
	if rs := w.runs(t, j.ID); len(rs) != 0 {
		t.Fatalf("ran without knowing the deployment: %+v", rs)
	}
	f.err = nil
	w.clock = w.clock.Add(time.Minute)
	w.m.Evaluate(ctx, w.clock)
	rs := w.runs(t, j.ID)
	if len(rs) != 1 || !rs[0].ScheduledAt.Equal(time.Date(2026, 10, 26, 11, 0, 0, 0, time.UTC)) {
		t.Fatalf("the 11:00 slot was lost: %+v", rs)
	}
}

// A transient LiveDeployment error on one job/service must not block unrelated jobs in the same
// project from firing in the same tick, nor block disabled jobs from advancing their cursors.
func TestFailedLiveReadDoesNotPoisonOtherJobsInProject(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()

	svc2 := &core.Service{ID: "svc_two", ProjectID: w.project, Slug: "worker", Name: "worker", Port: 8080,
		Source: core.Source{Type: core.SourceImage, Image: "worker:1"}}
	svc2.Defaults()
	must(t, w.os.CreateService(ctx, svc2))
	must(t, w.os.CreateDeployment(ctx, &core.Deployment{
		ID: "dep_two", ServiceID: svc2.ID, EnvironmentID: w.prod, Status: core.DeployLive, Image: "worker:1", CreatedAt: w.clock,
	}))

	j1 := w.job(t, "job-a-failing", "0 * * * *", cmdTarget)
	j2, err := w.m.CreateJob(ctx, w.org, w.project, JobInput{
		ServiceID: svc2.ID, Name: new("job-b-healthy"), Schedule: new("0 * * * *"), Target: &cmdTarget,
	}, "usr_a")
	must(t, err)
	j3, err := w.m.CreateJob(ctx, w.org, w.project, JobInput{
		ServiceID: w.svc.ID, Name: new("job-c-disabled"), Schedule: new("0 * * * *"), Target: &cmdTarget, Enabled: new(false),
	}, "usr_a")
	must(t, err)

	prev := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	slot := time.Date(2026, 10, 26, 11, 0, 0, 0, time.UTC)
	for _, id := range []string{j1.ID, j2.ID, j3.ID} {
		must(t, w.os.SetCronCursor(ctx, id, w.prod, prev))
	}

	f := &failingLive{
		Store: w.st,
		err:   errors.New("database is locked"),
		failOn: func(svcID, envID string) bool {
			return svcID == w.svc.ID && envID == w.prod
		},
	}
	w.m.Store = f
	w.clock = slot.Add(5 * time.Second)
	w.m.Evaluate(ctx, w.clock)

	// Job 1 hit the DB error: did not fire and kept its cursor at 10:00 so it will catch up.
	if rs := w.runs(t, j1.ID); len(rs) != 0 {
		t.Fatalf("failing job 1 ran: %+v", rs)
	}
	if cur, err := w.os.CronCursor(ctx, j1.ID, w.prod); err != nil || !cur.Equal(prev) {
		t.Fatalf("failing job 1 cursor = %v (%v), want %v", cur, err, prev)
	}

	// Job 2 is on another service in the same project: fired normally in the same tick!
	if rs := w.runs(t, j2.ID); len(rs) != 1 || !rs[0].ScheduledAt.Equal(slot) {
		t.Fatalf("unrelated job 2 did not fire: %+v", rs)
	}

	// Job 3 is disabled (even on the same service as job 1): did not run and advanced its cursor.
	if rs := w.runs(t, j3.ID); len(rs) != 0 {
		t.Fatalf("disabled job 3 ran: %+v", rs)
	}
	if cur, err := w.os.CronCursor(ctx, j3.ID, w.prod); err != nil || !cur.Equal(slot) {
		t.Fatalf("disabled job 3 cursor = %v (%v), want %v", cur, err, slot)
	}

	// Once the transient DB error clears, Job 1 catches up on the next tick.
	f.err = nil
	w.clock = w.clock.Add(time.Minute)
	w.m.Evaluate(ctx, w.clock)
	if rs := w.runs(t, j1.ID); len(rs) != 1 || !rs[0].ScheduledAt.Equal(slot) {
		t.Fatalf("job 1 did not catch up after error cleared: %+v", rs)
	}
}
