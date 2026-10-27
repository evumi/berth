package sqlite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func cronDef(name, schedule string) berthjson.Cron {
	return berthjson.Cron{Name: name, Schedule: schedule, Kind: "command", Command: []string{"echo", name}, TimeoutSeconds: 60}
}

func uiJob(g *graph, name string) *store.CronJob {
	return &store.CronJob{ProjectID: g.project.ID, ServiceID: g.service.ID, Source: "ui", Cron: cronDef(name, "*/5 * * * *"), Enabled: true}
}

func TestCronJobsCRUD(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	s := db.Org(g.org.ID)

	j := uiJob(g, "cleanup")
	must(t, s.CreateCronJob(ctx, j))
	if err := s.CreateCronJob(ctx, uiJob(g, "cleanup")); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	// a file job may share the name (another scope)
	files, err := s.SyncFileCronJobs(ctx, g.service.ID, g.prod.ID, "berth.json", []berthjson.Cron{cronDef("cleanup", "0 3 * * *"), cronDef("digest", "@hourly")}, time.Time{})
	must(t, err)
	if len(files) != 2 || files[0].EnvironmentID != g.prod.ID || files[0].Source != "berth.json" {
		t.Fatalf("sync: %+v", files)
	}
	digestID := files[1].ID
	must(t, s.SetCronCursor(ctx, digestID, g.prod.ID, time.Unix(600, 0)))
	// a resync keeps ids of the same name, drops others, resets cursors of changed schedules
	files, err = s.SyncFileCronJobs(ctx, g.service.ID, g.prod.ID, "berth.json", []berthjson.Cron{cronDef("digest", "@daily")}, time.Time{})
	must(t, err)
	if len(files) != 1 || files[0].ID != digestID || files[0].Schedule != "@daily" {
		t.Fatalf("resync: %+v", files)
	}
	if c, _ := s.CronCursor(ctx, digestID, g.prod.ID); !c.IsZero() {
		t.Fatalf("cursor survived a schedule change: %v", c)
	}
	all, err := s.CronJobs(ctx, g.project.ID)
	must(t, err)
	if len(all) != 2 {
		t.Fatalf("jobs: %d", len(all))
	}
	j.Schedule, j.Enabled = "@weekly", false
	must(t, s.UpdateCronJob(ctx, j))
	got, err := s.CronJob(ctx, j.ID)
	must(t, err)
	if got.Schedule != "@weekly" || got.Enabled || len(got.Command) != 2 {
		t.Fatalf("update: %+v", got)
	}

	// runs: CAS, unfinished, pruning, logs
	r := &store.CronRun{JobID: j.ID, EnvironmentID: g.prod.ID, Trigger: store.TriggerManual, Status: store.RunQueued, CreatedAt: time.Now().Add(-2 * time.Hour)}
	must(t, s.CreateCronRun(ctx, r, time.Unix(1200, 0)))
	if c, _ := s.CronCursor(ctx, j.ID, g.prod.ID); !c.Equal(time.Unix(1200, 0).UTC()) {
		t.Fatalf("cursor: %v", c)
	}
	if u, err := s.UnfinishedCronRun(ctx, j.ID, g.prod.ID); err != nil || u.ID != r.ID {
		t.Fatalf("unfinished: %v %v", u, err)
	}
	r.Status, r.StartedAt = store.RunRunning, time.Now()
	must(t, s.UpdateCronRun(ctx, r, store.RunQueued))
	if err := s.UpdateCronRun(ctx, r, store.RunQueued); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("CAS: %v", err)
	}
	code := 3
	r.Status, r.FinishedAt, r.ExitCode = store.RunFailed, time.Now(), &code
	must(t, s.UpdateCronRun(ctx, r, store.RunRunning))
	got2, err := s.CronRun(ctx, r.ID)
	must(t, err)
	if got2.ExitCode == nil || *got2.ExitCode != 3 || got2.HTTPStatus != nil || got2.JobName != "cleanup" {
		t.Fatalf("run: %+v", got2)
	}
	big := bytes.Repeat([]byte("0123456789abcde\n"), store.CronRunLogMax/16+100)
	must(t, s.AppendCronRunLog(ctx, r.ID, big))
	must(t, s.AppendCronRunLog(ctx, r.ID, []byte("last line\n")))
	l, err := s.CronRunLog(ctx, r.ID)
	must(t, err)
	if len(l) > store.CronRunLogMax || !bytes.HasSuffix(l, []byte("last line\n")) || !bytes.HasPrefix(l, []byte("0123456789abcde\n")) {
		t.Fatalf("log cap: %d bytes", len(l))
	}

	base := time.Now().Add(-time.Hour)
	for i := 0; i < store.CronRunsKept+5; i++ {
		x := &store.CronRun{JobID: j.ID, EnvironmentID: g.prod.ID, Trigger: store.TriggerSchedule, Status: store.RunSucceeded,
			CreatedAt: base.Add(time.Duration(i) * time.Second), FinishedAt: base.Add(time.Duration(i) * time.Second)}
		must(t, s.CreateCronRun(ctx, x, time.Time{}))
		must(t, s.AppendCronRunLog(ctx, x.ID, []byte(fmt.Sprintf("run %d\n", i))))
	}
	runs, err := s.CronRuns(ctx, j.ID, g.prod.ID, 100)
	must(t, err)
	if len(runs) != store.CronRunsKept {
		t.Fatalf("kept %d runs", len(runs))
	}
	if _, err := s.CronRun(ctx, r.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("oldest run not pruned: %v", err)
	}
	// logs of runs past the newest 20 are pruned on the next insert
	x := &store.CronRun{JobID: j.ID, EnvironmentID: g.prod.ID, Trigger: store.TriggerSchedule, Status: store.RunSkipped, FinishedAt: time.Now()}
	must(t, s.CreateCronRun(ctx, x, time.Time{}))
	runs, _ = s.CronRuns(ctx, j.ID, g.prod.ID, 50)
	pruned := 0
	for _, r := range runs {
		if r.LogsPruned {
			pruned++
		}
	}
	if pruned != store.CronRunsKept-store.CronRunLogsKept {
		t.Fatalf("pruned logs: %d", pruned)
	}
	// unfinished runs are never pruned
	if all, _ := db.System().UnfinishedCronRuns(ctx); len(all) != 0 {
		t.Fatalf("unfinished: %+v", all)
	}

	// deployment job config
	if _, err := s.DeploymentJobConfig(ctx, g.deployment.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("config before: %v", err)
	}
	must(t, s.SetDeploymentJobConfig(ctx, g.deployment.ID, []byte(`{"source":"berth.json","crons":[]}`)))
	if c, err := s.DeploymentJobConfig(ctx, g.deployment.ID); err != nil || string(c) != `{"source":"berth.json","crons":[]}` {
		t.Fatalf("config: %s %v", c, err)
	}

	// platform secrets: first one wins
	p1, err := s.CreatePlatformSecret(ctx, &store.PlatformSecret{EnvironmentID: g.prod.ID, Name: store.SecretSigning, Cipher: []byte{1}, Nonce: []byte{2}})
	must(t, err)
	p2, err := s.CreatePlatformSecret(ctx, &store.PlatformSecret{EnvironmentID: g.prod.ID, Name: store.SecretSigning, Cipher: []byte{9}, Nonce: []byte{9}})
	must(t, err)
	if p1.Cipher[0] != 1 || p2.Cipher[0] != 1 || p2.ProjectID != g.project.ID {
		t.Fatalf("secret: %+v %+v", p1, p2)
	}

	if ps, _ := db.System().CronProjects(ctx); len(ps) != 1 || ps[0][1] != g.project.ID {
		t.Fatalf("cron projects: %v", ps)
	}
	// deleting the service takes its jobs, runs and logs along
	must(t, s.DeleteService(ctx, g.service.ID))
	if all, _ := s.CronJobs(ctx, g.project.ID); len(all) != 0 {
		t.Fatalf("jobs after service delete: %+v", all)
	}
	if _, err := s.CronRun(ctx, x.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("run after service delete: %v", err)
	}
}

func TestRemovalsJobKind(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	r := &core.Removal{ID: core.RemovalID(core.RemoveJobKind, "nod_x", "run_1"), OrgID: "org_x", NodeID: "nod_x", Kind: core.RemoveJobKind, InstanceID: "run_1", CreatedAt: time.Now()}
	must(t, db.System().PutRemoval(ctx, r))
	l, err := db.System().Removals(ctx, "nod_x")
	must(t, err)
	if len(l) != 1 || l[0].Kind != core.RemoveJobKind || l[0].InstanceID != "run_1" {
		t.Fatalf("removals: %+v", l)
	}
}

func cronCrossTenant(t *testing.T, db *DB, a, b *graph) map[string]func(*testing.T) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	ja := uiJob(a, "a-job")
	must(t, sa.CreateCronJob(ctx, ja))
	ra := &store.CronRun{JobID: ja.ID, EnvironmentID: a.prod.ID, Trigger: store.TriggerSchedule, Status: store.RunRunning}
	must(t, sa.CreateCronRun(ctx, ra, time.Unix(60, 0)))
	must(t, sa.AppendCronRunLog(ctx, ra.ID, []byte("a's output\n")))
	must(t, sa.SetDeploymentJobConfig(ctx, a.deployment.ID, []byte(`{"crons":[]}`)))
	_, err := sa.CreatePlatformSecret(ctx, &store.PlatformSecret{EnvironmentID: a.prod.ID, Name: store.SecretCron, Cipher: []byte{7}, Nonce: []byte{7}})
	must(t, err)
	jb := uiJob(b, "b-job")
	must(t, sb.CreateCronJob(ctx, jb))

	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	aIntact := func(t *testing.T) {
		t.Helper()
		j, err := sa.CronJob(ctx, ja.ID)
		must(t, err)
		if j.Schedule != "*/5 * * * *" || !j.Enabled || j.Name != "a-job" {
			t.Fatalf("A's job changed: %+v", j)
		}
		r, err := sa.CronRun(ctx, ra.ID)
		must(t, err)
		if r.Status != store.RunRunning || r.LogsPruned {
			t.Fatalf("A's run changed: %+v", r)
		}
		if l, _ := sa.CronRunLog(ctx, ra.ID); string(l) != "a's output\n" {
			t.Fatalf("A's log changed: %q", l)
		}
		if c, _ := sa.CronCursor(ctx, ja.ID, a.prod.ID); !c.Equal(time.Unix(60, 0).UTC()) {
			t.Fatalf("A's cursor changed: %v", c)
		}
		if c, _ := sa.DeploymentJobConfig(ctx, a.deployment.ID); string(c) != `{"crons":[]}` {
			t.Fatalf("A's config changed: %s", c)
		}
		if p, err := sa.PlatformSecret(ctx, a.prod.ID, store.SecretCron); err != nil || p.Cipher[0] != 7 {
			t.Fatalf("A's secret changed: %+v %v", p, err)
		}
	}
	return map[string]func(*testing.T){
		"CronJobs": func(t *testing.T) {
			_, err := sb.CronJobs(ctx, a.project.ID)
			notFound(t, err)
			l, err := sb.CronJobs(ctx, b.project.ID)
			must(t, err)
			if len(l) != 1 || l[0].ID != jb.ID {
				t.Fatalf("B's jobs: %+v", l)
			}
		},
		"CronJob": func(t *testing.T) { _, err := sb.CronJob(ctx, ja.ID); notFound(t, err) },
		"CreateCronJob": func(t *testing.T) {
			notFound(t, sb.CreateCronJob(ctx, uiJob(a, "x")))
			x := uiJob(b, "x")
			x.ProjectID = a.project.ID
			notFound(t, sb.CreateCronJob(ctx, x))
			y := uiJob(b, "y")
			y.EnvironmentID, y.Source = a.prod.ID, "berth.json"
			notFound(t, sb.CreateCronJob(ctx, y))
			aIntact(t)
		},
		"UpdateCronJob": func(t *testing.T) {
			x := *ja
			x.Schedule, x.Enabled = "@daily", false
			notFound(t, sb.UpdateCronJob(ctx, &x))
			aIntact(t)
		},
		"DeleteCronJob": func(t *testing.T) { notFound(t, sb.DeleteCronJob(ctx, ja.ID)); aIntact(t) },
		"SyncFileCronJobs": func(t *testing.T) {
			_, err := sb.SyncFileCronJobs(ctx, a.service.ID, a.prod.ID, "berth.json", nil, time.Time{})
			notFound(t, err)
			_, err = sb.SyncFileCronJobs(ctx, b.service.ID, a.prod.ID, "berth.json", []berthjson.Cron{cronDef("z", "@daily")}, time.Time{})
			notFound(t, err)
			aIntact(t)
		},
		"SetDeploymentJobConfig": func(t *testing.T) {
			notFound(t, sb.SetDeploymentJobConfig(ctx, a.deployment.ID, []byte(`{"x":1}`)))
			aIntact(t)
		},
		"DeploymentJobConfig": func(t *testing.T) { _, err := sb.DeploymentJobConfig(ctx, a.deployment.ID); notFound(t, err) },
		"CreateCronRun": func(t *testing.T) {
			notFound(t, sb.CreateCronRun(ctx, &store.CronRun{JobID: ja.ID, EnvironmentID: a.prod.ID, Trigger: "manual", Status: "queued"}, time.Unix(120, 0)))
			notFound(t, sb.CreateCronRun(ctx, &store.CronRun{JobID: jb.ID, EnvironmentID: a.prod.ID, Trigger: "manual", Status: "queued"}, time.Time{}))
			aIntact(t)
		},
		"CronRun": func(t *testing.T) { _, err := sb.CronRun(ctx, ra.ID); notFound(t, err) },
		"CronRuns": func(t *testing.T) {
			l, err := sb.CronRuns(ctx, ja.ID, a.prod.ID, 10)
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("B listed A's runs: %+v", l)
			}
		},
		"CronRunsForCleanup": func(t *testing.T) {
			_, err := sb.CronRunsForCleanup(ctx, a.prod.ID)
			notFound(t, err)
		},
		"UnfinishedCronRun": func(t *testing.T) { _, err := sb.UnfinishedCronRun(ctx, ja.ID, a.prod.ID); notFound(t, err) },
		"UpdateCronRun": func(t *testing.T) {
			x := *ra
			x.Status = store.RunSucceeded
			notFound(t, sb.UpdateCronRun(ctx, &x, store.RunRunning))
			notFound(t, sb.UpdateCronRun(ctx, &x))
			aIntact(t)
		},
		"AppendCronRunLog": func(t *testing.T) { notFound(t, sb.AppendCronRunLog(ctx, ra.ID, []byte("b"))); aIntact(t) },
		"CronRunLog":       func(t *testing.T) { _, err := sb.CronRunLog(ctx, ra.ID); notFound(t, err) },
		"PruneCronRunLogs": func(t *testing.T) {
			_, err := sb.PruneCronRunLogs(ctx, a.project.ID, time.Now().Add(365*24*time.Hour))
			must(t, err)
			aIntact(t)
		},
		"CronCursor": func(t *testing.T) {
			c, err := sb.CronCursor(ctx, ja.ID, a.prod.ID)
			must(t, err)
			if !c.IsZero() {
				t.Fatal("B read A's cursor")
			}
		},
		"SetCronCursor": func(t *testing.T) {
			notFound(t, sb.SetCronCursor(ctx, ja.ID, a.prod.ID, time.Unix(999, 0)))
			notFound(t, sb.SetCronCursor(ctx, jb.ID, a.prod.ID, time.Unix(999, 0)))
			aIntact(t)
		},
		"DeleteCronCursors": func(t *testing.T) { must(t, sb.DeleteCronCursors(ctx, ja.ID)); aIntact(t) },
		"PlatformSecret":    func(t *testing.T) { _, err := sb.PlatformSecret(ctx, a.prod.ID, store.SecretCron); notFound(t, err) },
		"CreatePlatformSecret": func(t *testing.T) {
			_, err := sb.CreatePlatformSecret(ctx, &store.PlatformSecret{EnvironmentID: a.prod.ID, Name: store.SecretCron, Cipher: []byte{9}, Nonce: []byte{9}})
			notFound(t, err)
			aIntact(t)
		},
	}
}
