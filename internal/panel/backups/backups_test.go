package backups

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeAgents struct {
	mu   sync.Mutex
	cmds []*agentpb.RunBackup
	node []string
	fail string
}

func (f *fakeAgents) Send(_ context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := m.GetBackup()
	f.cmds = append(f.cmds, b)
	f.node = append(f.node, node)
	if f.fail != "" {
		return &agentpb.CommandResult{Error: f.fail}, nil
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Backup{Backup: &agentpb.BackupResult{ObjectKey: b.GetObjectKey(), SizeBytes: 4096}}}, nil
}

type fakeS3 struct {
	objs    []Object
	removed []string
}

func (f *fakeS3) List(_ context.Context, bucket, prefix string) ([]Object, error) {
	var out []Object
	for _, o := range f.objs {
		if strings.HasPrefix(o.Key, prefix) {
			out = append(out, o)
		}
	}
	return out, nil
}

func (f *fakeS3) Remove(_ context.Context, bucket, key string) error {
	f.removed = append(f.removed, key)
	return nil
}

type env struct {
	ms      *memstore.Store
	box     *secrets.Box
	org     string
	prod    *core.Environment
	preview *core.Environment
	db      *core.Service
	agents  *fakeAgents
	s3      *fakeS3
	events  chan notify.Event
	m       *Manager
	now     time.Time
}

func newOrg(t *testing.T, ms *memstore.Store, box *secrets.Box) string {
	id := ids.New(ids.Org)
	k, _ := box.NewOrgKey(id)
	if err := ms.System().CreateOrg(context.Background(), &core.Org{ID: id, Slug: id}, "usr_x", k); err != nil {
		t.Fatal(err)
	}
	return id
}

func setup(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	ms := memstore.New()
	kek := make([]byte, 32)
	_, _ = rand.Read(kek)
	box, _ := secrets.New(kek, ms.System())
	e := &env{ms: ms, box: box, agents: &fakeAgents{}, s3: &fakeS3{}, events: make(chan notify.Event, 4),
		now: time.Date(2026, 10, 26, 3, 30, 0, 0, time.UTC)}
	e.org = newOrg(t, ms, box)
	os := ms.Org(e.org)
	p := &core.Project{ID: ids.New(ids.Project), Name: "shop"}
	var err error
	if e.prod, err = os.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	e.preview = &core.Environment{ID: ids.New(ids.Environment), ProjectID: p.ID, Kind: core.EnvPreview, Name: "pr-7", Status: core.EnvActive}
	if err := os.CreateEnvironment(ctx, e.preview); err != nil {
		t.Fatal(err)
	}
	dbs := &databases.Manager{Store: ms, Secrets: box}
	e.db = &core.Service{ProjectID: p.ID, Name: "pg", Slug: "pg", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}
	e.db.Defaults()
	_ = databases.Normalize(e.db)
	if err := dbs.Create(ctx, ms, e.org, e.db, databases.CreateOptions{PerEnvironmentPreviews: true}); err != nil {
		t.Fatal(err)
	}
	e.m = New(Config{LookupIP: publicDNS, Now: func() time.Time { return e.now }, S3: func(*store.BackupTarget, string) (ObjectStore, error) { return e.s3, nil }},
		ms, box, dbs, e.agents, func(ev notify.Event) { e.events <- ev })
	return e
}

func (e *env) live(t *testing.T) { e.liveIn(t, e.prod) }

func (e *env) liveIn(t *testing.T, en *core.Environment) {
	ctx := context.Background()
	os := e.ms.Org(e.org)
	d := &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: e.db.ID, EnvironmentID: en.ID, Status: core.DeployLive}
	_ = os.CreateDeployment(ctx, d)
	if err := os.CreateInstance(ctx, &core.Instance{ID: ids.New(ids.Instance), DeploymentID: d.ID, ServiceID: e.db.ID, EnvironmentID: en.ID,
		NodeID: "nod_db", ContainerID: "ctr_db", State: core.InstanceHealthy}); err != nil {
		t.Fatal(err)
	}
}

//go:fix inline
func ptr(s string) *string { return new(s) }

func (e *env) target(t *testing.T) {
	if _, err := e.m.PutTarget(context.Background(), e.org, "usr_x", TargetInput{Endpoint: "https://s3.example.com", Region: "us-east-1",
		Bucket: "backups", Prefix: "/berth/", AccessKey: "AKIA", SecretKey: new("s3-secret-key-0123456789"), RetentionDays: 7}); err != nil {
		t.Fatal(err)
	}
}

func TestTarget(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	bad := []TargetInput{
		{Endpoint: "http://s3.example.com", Bucket: "b-1", AccessKey: "a", SecretKey: new("x")},
		{Endpoint: "https://s3.example.com/path", Bucket: "b-1", AccessKey: "a", SecretKey: new("x")},
		{Endpoint: "https://s3.example.com", Bucket: "Bad_Bucket", AccessKey: "a", SecretKey: new("x")},
		{Endpoint: "https://s3.example.com", Bucket: "b-1", Prefix: "../x", AccessKey: "a", SecretKey: new("x")},
		{Endpoint: "https://s3.example.com", Bucket: "b-1", SecretKey: new("x")},
		{Endpoint: "https://s3.example.com", Bucket: "b-1", AccessKey: "a"}, // first PUT needs the secret
	}
	for _, in := range bad {
		if _, err := e.m.PutTarget(ctx, e.org, "", in); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%+v: %v", in, err)
		}
	}
	e.target(t)
	got, _ := e.ms.Org(e.org).BackupTarget(ctx)
	v := ViewOf(got)
	if v.SecretKeyLast4 != "6789" || v.Prefix != "berth" || strings.Contains(string(got.SecretCipher), "s3-secret") {
		t.Fatalf("view %+v", v)
	}
	// Update without the secret keeps it.
	if _, err := e.m.PutTarget(ctx, e.org, "", TargetInput{Endpoint: "https://s3.example.com", Bucket: "backups2", AccessKey: "AKIA"}); err != nil {
		t.Fatal(err)
	}
	_, secret, err := e.m.target(ctx, e.org)
	if err != nil || secret != "s3-secret-key-0123456789" {
		t.Fatalf("secret kept: %q %v", secret, err)
	}
	// Changing endpoint host without re-entering secret_key is refused to prevent redirecting
	// stored credentials to an attacker-controlled server.
	e.m.cfg.AllowHTTP, e.m.cfg.AllowPrivate = true, true
	if _, err := e.m.PutTarget(ctx, e.org, "", TargetInput{Endpoint: "http://127.0.0.1:9000", Bucket: "b-1", AccessKey: "a"}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("expected invalid on endpoint change without secret, got %v", err)
	}
	// Development mode allows http endpoints (and a local MinIO with AllowPrivate) when secret_key is re-entered.
	if _, err := e.m.PutTarget(ctx, e.org, "", TargetInput{Endpoint: "http://127.0.0.1:9000", Bucket: "b-1", AccessKey: "a", SecretKey: new("local-secret")}); err != nil {
		t.Fatal(err)
	}
}

func TestRunNowSuccessAndRetention(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	if _, err := e.m.Run(ctx, e.org, e.db.ID, RunOptions{}); err != ErrNoTarget {
		t.Fatalf("no target: %v", err)
	}
	e.target(t)
	if _, err := e.m.Run(ctx, e.org, e.db.ID, RunOptions{}); !errors.Is(err, core.ErrInvalid) || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("not running: %v", err)
	}
	e.live(t)
	prefix := "berth/" + e.org + "/" + e.db.ID + "/" + e.prod.ID + "/"
	e.s3.objs = []Object{
		{Key: prefix + "2026-10-01T03:00:00Z.sql.gz", LastModified: e.now.Add(-25 * 24 * time.Hour)},
		{Key: prefix + "2026-10-24T03:00:00Z.sql.gz", LastModified: e.now.Add(-2 * 24 * time.Hour)},
		{Key: prefix + "notes.txt", LastModified: e.now.Add(-90 * 24 * time.Hour)},
		{Key: "berth/" + e.org + "/svc_other/2026-01-01T03:00:00Z.sql.gz", LastModified: e.now.Add(-300 * 24 * time.Hour)},
	}
	b, err := e.m.Run(ctx, e.org, e.db.ID, RunOptions{By: "usr_x"})
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != store.BackupRunning || b.ObjectKey != prefix+"2026-10-26T03:30:00Z.sql.gz" {
		t.Fatalf("record %+v", b)
	}
	e.m.Wait()
	got, _ := e.ms.Org(e.org).Backup(ctx, b.ID)
	if got.Status != store.BackupSucceeded || got.SizeBytes != 4096 || got.FinishedAt.IsZero() {
		t.Fatalf("finished %+v", got)
	}
	cmd := e.agents.cmds[0]
	if e.agents.node[0] != "nod_db" || cmd.GetContainerId() != "ctr_db" || cmd.GetKind() != "postgres" || cmd.GetDbEnv()["PGPASSWORD"] == "" ||
		cmd.GetTarget().GetSecretKey() != "s3-secret-key-0123456789" || cmd.GetTarget().GetBucket() != "backups" {
		t.Fatalf("command %v", cmd)
	}
	if len(e.s3.removed) != 1 || e.s3.removed[0] != prefix+"2026-10-01T03:00:00Z.sql.gz" {
		t.Fatalf("retention removed %v", e.s3.removed)
	}
}

func TestFailureNotifiesWithoutSecrets(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	e.target(t)
	e.live(t)
	e.agents.fail = "upload failed: InvalidAccessKeyId for s3-secret-key-0123456789"
	b, err := e.m.Run(ctx, e.org, e.db.ID, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	got, _ := e.ms.Org(e.org).Backup(ctx, b.ID)
	if got.Status != store.BackupFailed || strings.Contains(got.Error, "s3-secret") || !strings.Contains(got.Error, "***") {
		t.Fatalf("record %+v", got)
	}
	select {
	case ev := <-e.events:
		if ev.Kind != notify.BackupFailed || ev.Service != "pg" || ev.Project != "shop" || strings.Contains(ev.Detail, "s3-secret") {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no notification")
	}
}

func TestScheduleOncePerDay(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	e.target(t)
	e.live(t)
	if err := e.ms.Org(e.org).SetBackupSchedule(ctx, e.db.ID, 4); err != nil {
		t.Fatal(err)
	}
	e.m.Tick(ctx) // 03:30, not due
	e.m.Wait()
	if len(e.agents.cmds) != 0 {
		t.Fatal("ran before the hour")
	}
	e.now = e.now.Add(time.Hour) // 04:30
	e.m.Tick(ctx)
	e.m.Wait()
	e.now = e.now.Add(10 * time.Minute)
	e.m.Tick(ctx)
	e.m.Wait()
	if len(e.agents.cmds) != 1 {
		t.Fatalf("runs = %d", len(e.agents.cmds))
	}
	e.now = e.now.Add(24 * time.Hour)
	e.m.Tick(ctx)
	e.m.Wait()
	if len(e.agents.cmds) != 2 {
		t.Fatalf("next day runs = %d", len(e.agents.cmds))
	}
	list, _ := e.ms.Org(e.org).Backups(ctx, e.db.ID, 10)
	if len(list) != 2 || list[0].Trigger != "scheduled" {
		t.Fatalf("records %+v", list)
	}
}

func TestCrossTenant(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	e.target(t)
	e.live(t)
	other := newOrg(t, e.ms, e.box)
	if _, err := e.m.Run(ctx, other, e.db.ID, RunOptions{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("org B backed up A's database: %v", err)
	}
	if _, _, err := e.m.target(ctx, other); err != ErrNoTarget {
		t.Fatalf("org B sees a target: %v", err)
	}
	// A's sealed secret copied into B's target does not open there.
	a, _ := e.ms.Org(e.org).BackupTarget(ctx)
	cp := *a
	_ = e.ms.Org(other).PutBackupTarget(ctx, &cp)
	if _, _, err := e.m.target(ctx, other); err == nil {
		t.Fatal("A's secret decrypted for org B")
	}
}

// A replicated database is dumped on a replica (never on a proxy), or on the primary when no
// replica runs on a connected node.
func TestRunOnReplica(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		replica    core.InstanceState
		replicaOff bool
		wantNode   string
	}{
		{"replica", core.InstanceHealthy, false, "nod_m1"},
		{"no ready replica", core.InstanceDraining, false, "nod_m0"},
		{"replica node offline", core.InstanceHealthy, true, "nod_m0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t)
			e.target(t)
			os := e.ms.Org(e.org)
			for _, n := range []string{"nod_m0", "nod_m1", "nod_proxy"} {
				st := core.NodeOnline
				if n == "nod_m1" && tc.replicaOff {
					st = core.NodeOffline
				}
				if err := e.ms.System().UpsertNode(ctx, &core.Node{ID: n, Name: n, Status: st}); err != nil {
					t.Fatal(err)
				}
			}
			d := &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: e.db.ID, EnvironmentID: e.prod.ID, Status: core.DeployLive}
			_ = os.CreateDeployment(ctx, d)
			for _, in := range []struct {
				member int
				state  core.InstanceState
			}{{databases.ProxyMember, core.InstanceHealthy}, {0, core.InstanceHealthy}, {1, tc.replica}} {
				node := "nod_proxy"
				if in.member >= 0 {
					node = "nod_m" + strconv.Itoa(in.member)
					role := core.DBReplica
					if in.member == 0 {
						role = core.DBPrimary
					}
					if err := os.PutDBMember(ctx, &core.DBMember{OrgID: e.org, ServiceID: e.db.ID, EnvironmentID: e.prod.ID, Ordinal: in.member, NodeID: node, Role: role}); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.CreateInstance(ctx, &core.Instance{ID: ids.New(ids.Instance), DeploymentID: d.ID, ServiceID: e.db.ID, EnvironmentID: e.prod.ID,
					NodeID: node, ContainerID: "ctr_" + node, Member: in.member, State: in.state}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := e.m.Run(ctx, e.org, e.db.ID, RunOptions{}); err != nil {
				t.Fatal(err)
			}
			e.m.Wait()
			if len(e.agents.node) != 1 || e.agents.node[0] != tc.wantNode || e.agents.cmds[0].GetContainerId() != "ctr_"+tc.wantNode {
				t.Fatalf("dumped on %v", e.agents.node)
			}
		})
	}
}

func TestScheduleWeeklyInTimezone(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	e.target(t)
	e.live(t)
	// 2026-10-26 is a Monday. 03:00 in Shanghai is 19:00 UTC on Sunday the 25th.
	sh := mustLoc(t, "Asia/Shanghai")
	if _, err := SaveSchedule(ctx, e.ms.Org(e.org), e.db.ID, Schedule{Enabled: true, Frequency: FreqWeekly, Weekdays: []int{1}, Hour: 9, Timezone: "Asia/Shanghai"}); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		at   time.Time
		runs int
	}{
		{time.Date(2026, 10, 26, 8, 59, 0, 0, sh), 0},
		{time.Date(2026, 10, 26, 9, 0, 0, 0, sh), 1},
		{time.Date(2026, 10, 26, 9, 1, 0, 0, sh), 1},
		{time.Date(2026, 10, 26, 23, 59, 0, 0, sh), 1},
		{time.Date(2026, 10, 27, 9, 0, 0, 0, sh), 1}, // Tuesday
		{time.Date(2026, 11, 2, 9, 5, 0, 0, sh), 2},  // next Monday
	}
	for _, s := range steps {
		e.now = s.at
		e.m.Tick(ctx)
		e.m.Wait()
		if len(e.agents.cmds) != s.runs {
			t.Fatalf("at %v: runs = %d, want %d", s.at, len(e.agents.cmds), s.runs)
		}
	}
}

func TestScheduleHourly(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	e.target(t)
	e.live(t)
	if _, err := SaveSchedule(ctx, e.ms.Org(e.org), e.db.ID, Schedule{Enabled: true, Frequency: FreqHourly, EveryHours: 2, Minute: 0}); err != nil {
		t.Fatal(err)
	}
	// 03:30 → slot 02:00 due now; 03:45 nothing new; 04:00 → slot 04:00.
	for i, want := range []int{1, 1, 2} {
		e.m.Tick(ctx)
		e.m.Wait()
		if len(e.agents.cmds) != want {
			t.Fatalf("tick %d at %v: runs = %d, want %d", i, e.now, len(e.agents.cmds), want)
		}
		e.now = e.now.Add(15 * time.Minute)
		if i == 1 {
			e.now = e.now.Add(15 * time.Minute)
		}
	}
}

func TestScheduleDisabledKeepsSpec(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	e.target(t)
	e.live(t)
	os := e.ms.Org(e.org)
	if _, err := SaveSchedule(ctx, os, e.db.ID, Schedule{Enabled: false, Frequency: FreqDaily, Hour: 1}); err != nil {
		t.Fatal(err)
	}
	e.m.Tick(ctx)
	e.m.Wait()
	if len(e.agents.cmds) != 0 {
		t.Fatal("a disabled schedule ran")
	}
	s, err := LoadSchedule(ctx, os, e.db.ID)
	if err != nil || s.Enabled || s.Hour != 1 {
		t.Fatalf("loaded %+v %v", s, err)
	}
}

func TestRetentionFromSchedule(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	e.target(t) // target: 7 days
	e.live(t)
	prefix := "berth/" + e.org + "/" + e.db.ID + "/" + e.prod.ID + "/"
	old := func(days int) Object {
		at := e.now.Add(-time.Duration(days) * 24 * time.Hour)
		return Object{Key: prefix + at.Format(time.RFC3339) + ".sql.gz", LastModified: at}
	}
	cases := []struct {
		name    string
		keep    Retention
		removed []int // ages in days of the removed objects
	}{
		{"target default (7 days)", Retention{}, []int{8, 40}},
		{"keep last 2", Retention{KeepLast: 2}, []int{8, 40}},
		{"keep last 1", Retention{KeepLast: 1}, []int{3, 8, 40}},
		{"keep 1 week", Retention{KeepFor: 1, Unit: UnitWeeks}, []int{8, 40}},
		{"keep 1 month", Retention{KeepFor: 1, Unit: UnitMonths}, []int{40}},
		{"keep 2 days", Retention{KeepFor: 2, Unit: UnitDays}, []int{3, 8, 40}},
		{"exactly at the cutoff is kept", Retention{KeepFor: 3, Unit: UnitDays}, []int{8, 40}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := SaveSchedule(ctx, e.ms.Org(e.org), e.db.ID, Schedule{Enabled: true, Frequency: FreqDaily, Hour: 3, Retention: c.keep}); err != nil {
				t.Fatal(err)
			}
			e.s3.objs = []Object{old(1), old(3), old(8), old(40), {Key: prefix + "notes.txt", LastModified: e.now.Add(-90 * 24 * time.Hour)}}
			e.s3.removed = nil
			if err := e.m.retain(ctx, e.org, e.db.ID, e.prod, mustTarget(t, e), ""); err != nil {
				t.Fatal(err)
			}
			var want []string
			for _, d := range c.removed {
				want = append(want, old(d).Key)
			}
			slices.Sort(want)
			got := slices.Sorted(slices.Values(e.s3.removed))
			if !slices.Equal(got, want) {
				t.Fatalf("removed %v\nwant %v", got, want)
			}
		})
	}
}

func mustTarget(t *testing.T, e *env) *store.BackupTarget {
	t.Helper()
	bt, err := e.ms.Org(e.org).BackupTarget(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return bt
}
