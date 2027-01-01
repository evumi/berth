package sqlite

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func isErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("want %v, got %v", want, err)
	}
}

func TestMigrationsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.db")
	for i := range 2 {
		db, err := Open(path)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		var n int
		must(t, db.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&n))
		if n == 0 {
			t.Fatal("no migration recorded")
		}
		var fk int
		must(t, db.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk))
		var mode string
		must(t, db.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode))
		if fk != 1 || mode != "wal" {
			t.Fatalf("pragmas: fk=%d mode=%s", fk, mode)
		}
		db.Close()
	}
}

func TestUsersAndSessions(t *testing.T) {
	ctx := context.Background()
	sys := openTest(t).System()
	u := &core.User{Email: "Ada@Example.com", Name: "Ada", PasswordHash: "h"}
	must(t, sys.CreateUser(ctx, u))
	isErr(t, sys.CreateUser(ctx, &core.User{Email: "ada@example.com"}), core.ErrConflict)
	got, err := sys.UserByEmail(ctx, "ADA@example.com")
	must(t, err)
	if got.ID != u.ID || got.PasswordHash != "h" {
		t.Fatalf("got %+v", got)
	}
	_, err = sys.UserByID(ctx, "usr_nope")
	isErr(t, err, core.ErrNotFound)
	n, _ := sys.CountUsers(ctx)
	if n != 1 {
		t.Fatalf("count %d", n)
	}
	h := []byte("hash")
	now := time.Now()
	must(t, sys.CreateSession(ctx, h, u.ID, now.Add(time.Hour)))
	if su, err := sys.SessionUser(ctx, h, now); err != nil || su.ID != u.ID {
		t.Fatalf("session user: %v %v", su, err)
	}
	_, err = sys.SessionUser(ctx, h, now.Add(2*time.Hour))
	isErr(t, err, core.ErrNotFound)
	must(t, sys.DeleteSession(ctx, h))
	_, err = sys.SessionUser(ctx, h, now)
	isErr(t, err, core.ErrNotFound)
}

func TestOrgsAndMembers(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 1)
	sys := db.System()
	isErr(t, sys.CreateOrg(ctx, &core.Org{Slug: "acme", Name: "dup"}, g.user.ID, &core.OrgKey{WrappedDEK: []byte("k")}), core.ErrConflict)
	isErr(t, sys.CreateOrg(ctx, &core.Org{Slug: "nokey"}, g.user.ID, nil), core.ErrInvalid)

	orgs, ms, err := sys.OrgsForUser(ctx, g.member.ID)
	must(t, err)
	if len(orgs) != 1 || ms[0].Role != core.RoleMember {
		t.Fatalf("orgs %+v %+v", orgs, ms)
	}
	k, err := sys.OrgKey(ctx, g.org.ID)
	must(t, err)
	if string(k.WrappedDEK) != "wrapped-acme" {
		t.Fatal("org key")
	}
	first, err := sys.(interface {
		FirstOrgID(context.Context) (string, error)
	}).FirstOrgID(ctx)
	must(t, err)
	if first != g.org.ID {
		t.Fatal("first org")
	}

	os := db.Org(g.org.ID)
	isErr(t, os.AddMember(ctx, g.member.ID, core.RoleViewer), core.ErrConflict)
	isErr(t, os.AddMember(ctx, "usr_nobody", core.RoleViewer), core.ErrNotFound)
	isErr(t, os.AddMember(ctx, g.member.ID, "admin"), core.ErrInvalid)

	// Last owner cannot be demoted or removed.
	isErr(t, os.SetMemberRole(ctx, g.user.ID, core.RoleMember), core.ErrConflict)
	isErr(t, os.RemoveMember(ctx, g.user.ID), core.ErrConflict)
	must(t, os.SetMemberRole(ctx, g.member.ID, core.RoleOwner))
	must(t, os.SetMemberRole(ctx, g.user.ID, core.RoleViewer))
	m, err := sys.Membership(ctx, g.org.ID, g.user.ID)
	must(t, err)
	if m.Role != core.RoleViewer {
		t.Fatal("role not updated")
	}
	must(t, os.RemoveMember(ctx, g.user.ID))
	_, err = sys.Membership(ctx, g.org.ID, g.user.ID)
	isErr(t, err, core.ErrNotFound)

	if o, _ := os.Get(ctx); o.TerminalForMembers {
		t.Fatal("terminal_for_members defaults to true")
	}
	must(t, os.UpdateQuotas(ctx, &core.Org{Name: "Acme Inc", MaxServices: 3, MaxMemoryMB: 1024, TerminalForMembers: true}))
	o, _ := os.Get(ctx)
	if o.Name != "Acme Inc" || o.MaxServices != 3 || o.MaxMemoryMB != 1024 || o.Slug != "acme" || !o.TerminalForMembers {
		t.Fatalf("quotas %+v", o)
	}
	// field-level update: only the named columns change
	name, off, prev := "Renamed", false, 7
	must(t, os.UpdateOrg(ctx, store.OrgUpdate{Name: &name}))
	if o, _ := os.Get(ctx); o.Name != "Renamed" || o.MaxServices != 3 || !o.TerminalForMembers {
		t.Fatalf("name-only update %+v", o)
	}
	must(t, os.UpdateOrg(ctx, store.OrgUpdate{TerminalForMembers: &off, MaxPreviews: &prev}))
	if o, _ := os.Get(ctx); o.Name != "Renamed" || o.TerminalForMembers || o.MaxPreviews != 7 || o.MaxMemoryMB != 1024 {
		t.Fatalf("setting update %+v", o)
	}
	exempt := true
	must(t, os.UpdateOrg(ctx, store.OrgUpdate{DemoSandboxExempt: &exempt}))
	if o, _ := os.Get(ctx); !o.DemoSandboxExempt || o.Name != "Renamed" || o.MaxPreviews != 7 {
		t.Fatalf("demo sandbox exemption update %+v", o)
	}
	must(t, os.UpdateOrg(ctx, store.OrgUpdate{}))
	isErr(t, db.Org("org_missing").UpdateOrg(ctx, store.OrgUpdate{Name: &name}), core.ErrNotFound)
	_, err = db.Org("org_missing").Get(ctx)
	isErr(t, err, core.ErrNotFound)
}

func TestProjectsAndEnvironments(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 1)
	os := db.Org(g.org.ID)

	if g.prod.Kind != core.EnvProduction || g.prod.ProjectID != g.project.ID || g.prod.OrgID != g.org.ID {
		t.Fatalf("prod env %+v", g.prod)
	}
	tests := []struct {
		name string
		env  core.Environment
		want error
	}{
		{"second production", core.Environment{ProjectID: g.project.ID, Kind: core.EnvProduction, Name: "prod2"}, core.ErrConflict},
		{"duplicate name", core.Environment{ProjectID: g.project.ID, Kind: core.EnvPreview, Name: "pr-7"}, core.ErrConflict},
		{"bad kind", core.Environment{ProjectID: g.project.ID, Kind: "staging", Name: "s"}, core.ErrInvalid},
		{"missing project", core.Environment{ProjectID: "prj_none", Kind: core.EnvPreview, Name: "x"}, core.ErrNotFound},
		{"ok", core.Environment{ProjectID: g.project.ID, Kind: core.EnvPreview, Name: "pr-8", PRNumber: 8, Branch: "f"}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.env
			err := os.CreateEnvironment(ctx, &e)
			if tc.want == nil {
				must(t, err)
				return
			}
			isErr(t, err, tc.want)
		})
	}
	_, err := os.CreateProject(ctx, &core.Project{Slug: "app", Name: "dup"})
	isErr(t, err, core.ErrConflict)

	e, err := os.EnvironmentForPR(ctx, g.project.ID, core.RepoRef{ID: 0}, 8)
	must(t, err)
	e.Status, e.HeadSHA, e.LastActive = core.EnvSleeping, "abc", time.Now()
	must(t, os.UpdateEnvironment(ctx, e))
	e2, _ := os.Environment(ctx, e.ID)
	if e2.Status != core.EnvSleeping || e2.HeadSHA != "abc" || e2.LastActive.IsZero() || e2.Kind != core.EnvPreview {
		t.Fatalf("env %+v", e2)
	}
	envs, _ := os.Environments(ctx, g.project.ID)
	if len(envs) != 3 || envs[0].Kind != core.EnvProduction {
		t.Fatalf("envs %+v", envs)
	}

	p := *g.project
	p.Name, p.PreviewsEnabled, p.PreviewIdleHours = "Renamed", true, 4
	must(t, os.UpdateProject(ctx, &p))
	got, _ := os.Project(ctx, p.ID)
	if got.Name != "Renamed" || !got.PreviewsEnabled || got.PreviewIdleHours != 4 {
		t.Fatalf("project %+v", got)
	}

	// Cascade: deleting the project removes everything below it.
	must(t, os.DeleteProject(ctx, g.project.ID))
	for name, fn := range map[string]func() error{
		"env":        func() error { _, err := os.Environment(ctx, g.prod.ID); return err },
		"service":    func() error { _, err := os.Service(ctx, g.service.ID); return err },
		"deployment": func() error { _, err := os.Deployment(ctx, g.deployment.ID); return err },
	} {
		if err := fn(); !errors.Is(err, core.ErrNotFound) {
			t.Errorf("%s survived project delete: %v", name, err)
		}
	}
	vars, _ := os.Variables(ctx, g.prod.ID)
	doms, _ := db.System().AllDomains(ctx)
	if len(vars) != 0 || len(doms) != 0 {
		t.Fatal("variables or domains survived")
	}
}

func TestServices(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 42)
	os := db.Org(g.org.ID)

	s := &core.Service{ProjectID: g.project.ID, Slug: "db", Name: "db", Stateful: true, Port: 5432,
		Source:  core.Source{Type: core.SourceImage, Image: "postgres:17"},
		Command: []string{"postgres", "-c", "fsync=off"}, User: "999:999",
		Volumes: []core.Volume{{Name: "data", MountPath: "/var/lib/postgresql/data"}},
		Health:  core.HealthCheck{Path: "/healthz"},
		DuckDB:  &core.DuckDB{MountPath: "/data/duckdb", Storage: core.DuckDBStorageLocal}}
	s.Defaults()
	must(t, os.CreateService(ctx, s))
	got, err := os.Service(ctx, s.ID)
	must(t, err)
	got.CreatedAt, s.CreatedAt = time.Time{}, time.Time{}
	s.DeploymentRegions = []string{} // nil (Auto) reads back as []
	if !reflect.DeepEqual(got, s) {
		t.Fatalf("round trip:\n got %+v\nwant %+v", got, s)
	}
	dup := *s
	dup.ID = ""
	isErr(t, os.CreateService(ctx, &dup), core.ErrConflict)

	got.Name, got.Replicas, got.Source.GitHubRepoID, got.InstanceAddressing = "database", 1, 43, true
	got.DuckDB = &core.DuckDB{MountPath: "/data/duckdb", Storage: core.DuckDBStorageR2, Writer: "handoff-v1",
		R2: &core.DuckDBR2{Bucket: "bkt", Endpoint: "acct.r2.cloudflarestorage.com", Region: "auto", Prefix: "app"}}
	got.User = "postgres"
	must(t, os.UpdateService(ctx, got))
	if updated, _ := os.Service(ctx, s.ID); updated.User != "postgres" {
		t.Fatalf("user update %q", updated.User)
	}
	if updated, _ := os.Service(ctx, s.ID); updated.DuckDB == nil || updated.DuckDB.R2 == nil || updated.DuckDB.R2.Prefix != "app" || updated.DuckDB.Writer != "handoff-v1" || !updated.InstanceAddressing {
		t.Fatalf("duckdb update %+v", updated.DuckDB)
	}
	byRepo, _ := os.ServicesByRepo(ctx, core.RepoRef{ID: 43})
	if len(byRepo) != 1 || byRepo[0].Name != "database" {
		t.Fatalf("by repo %+v", byRepo)
	}
	n, _ := os.CountServices(ctx)
	if n != 2 {
		t.Fatalf("count %d", n)
	}
	list, _ := os.Services(ctx, g.project.ID)
	if len(list) != 2 {
		t.Fatalf("list %d", len(list))
	}
	must(t, os.DeleteService(ctx, g.service.ID))
	vars, _ := os.Variables(ctx, g.prod.ID)
	for _, v := range vars {
		if v.ServiceID == g.service.ID {
			t.Fatal("service variable survived")
		}
	}
	if len(vars) != 1 {
		t.Fatalf("env-wide variable should survive, got %d", len(vars))
	}
	isErr(t, os.DeleteService(ctx, g.service.ID), core.ErrNotFound)
}

func TestVariables(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 1)
	os := db.Org(g.org.ID)

	// Upsert keeps id, replaces ciphertext; env-wide ('' service) collides consistently.
	v := &core.Variable{EnvironmentID: g.prod.ID, Key: "DATABASE_URL", Ciphertext: []byte("new"), Nonce: []byte("n"), Last4: "zz", BuildTime: true, UpdatedBy: g.user.ID}
	must(t, os.SetVariable(ctx, v))
	if v.ID != g.variable.ID {
		t.Fatalf("upsert changed id %s -> %s", g.variable.ID, v.ID)
	}
	vars, _ := os.Variables(ctx, g.prod.ID)
	if len(vars) != 2 {
		t.Fatalf("vars %d", len(vars))
	}
	for _, x := range vars {
		if x.ServiceID == "" && (string(x.Ciphertext) != "new" || !x.BuildTime || x.Last4 != "zz" || x.ProjectID != g.project.ID) {
			t.Fatalf("not updated %+v", x)
		}
	}
	tests := []struct {
		name string
		v    core.Variable
		want error
	}{
		{"no key", core.Variable{EnvironmentID: g.prod.ID, Ciphertext: []byte("c"), Nonce: []byte("n")}, core.ErrInvalid},
		{"no ciphertext", core.Variable{EnvironmentID: g.prod.ID, Key: "A"}, core.ErrInvalid},
		{"wrong project", core.Variable{EnvironmentID: g.prod.ID, ProjectID: "prj_x", Key: "A", Ciphertext: []byte("c"), Nonce: []byte("n")}, core.ErrInvalid},
		{"unknown service", core.Variable{EnvironmentID: g.prod.ID, ServiceID: "svc_x", Key: "A", Ciphertext: []byte("c"), Nonce: []byte("n")}, core.ErrNotFound},
		{"unknown env", core.Variable{EnvironmentID: "env_x", Key: "A", Ciphertext: []byte("c"), Nonce: []byte("n")}, core.ErrNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { v := tc.v; isErr(t, os.SetVariable(ctx, &v), tc.want) })
	}
	// Service from another project of the same org is rejected.
	p2 := &core.Project{Slug: "other", Name: "other"}
	env2, err := os.CreateProject(ctx, p2)
	must(t, err)
	isErr(t, os.SetVariable(ctx, &core.Variable{EnvironmentID: env2.ID, ServiceID: g.service.ID, Key: "A", Ciphertext: []byte("c"), Nonce: []byte("n")}), core.ErrNotFound)

	must(t, os.DeleteVariable(ctx, g.variable.ID))
	isErr(t, os.DeleteVariable(ctx, g.variable.ID), core.ErrNotFound)
}

func TestDomains(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "bravo", 2)
	// Hostnames are unique across orgs, case-insensitively.
	err := db.Org(b.org.ID).CreateDomain(ctx, &core.Domain{ServiceID: b.service.ID, EnvironmentID: b.prod.ID, Hostname: "ALPHA.example.com"})
	isErr(t, err, core.ErrConflict)

	os := db.Org(a.org.ID)
	d := &core.Domain{ServiceID: a.service.ID, EnvironmentID: a.preview.ID, Hostname: "pr.alpha.example.com", Generated: true}
	must(t, os.CreateDomain(ctx, d))
	all, _ := os.Domains(ctx, a.service.ID, "")
	orgAll, _ := os.Domains(ctx, "", "")
	prev, _ := os.Domains(ctx, a.service.ID, a.preview.ID)
	if len(all) != 2 || len(orgAll) != 2 || len(prev) != 1 || !prev[0].Generated || prev[0].CertStatus != "pending" {
		t.Fatalf("domains all=%+v orgAll=%+v prev=%+v", all, orgAll, prev)
	}
	d.CertStatus, d.CertError = "failed", "rate limited"
	must(t, os.UpdateDomain(ctx, d))
	prev, _ = os.Domains(ctx, a.service.ID, a.preview.ID)
	if prev[0].CertStatus != "failed" || prev[0].CertError != "rate limited" {
		t.Fatal("update domain")
	}
	sysAll, _ := db.System().AllDomains(ctx)
	if len(sysAll) != 3 {
		t.Fatalf("all domains %d", len(sysAll))
	}
	must(t, os.DeleteDomain(ctx, d.ID))
	isErr(t, os.DeleteDomain(ctx, d.ID), core.ErrNotFound)
}

func TestDeployments(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 1)
	os := db.Org(g.org.ID)

	d := &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Trigger: "manual", CreatedBy: g.user.ID}
	must(t, os.CreateDeployment(ctx, d))
	if d.Status != core.DeployQueued || d.ProjectID != g.project.ID {
		t.Fatalf("defaults %+v", d)
	}
	q, _ := db.System().QueuedDeployments(ctx, 10)
	if len(q) != 1 || q[0] != [2]string{g.org.ID, d.ID} {
		t.Fatalf("queued %v", q)
	}

	at := time.Now()
	steps := []struct {
		from, to core.DeployStatus
		want     error
	}{
		{core.DeployBuilding, core.DeployStarting, core.ErrConflict},
		{core.DeployQueued, core.DeployBuilding, nil},
		{core.DeployQueued, core.DeployCancelled, core.ErrConflict},
		{core.DeployBuilding, core.DeployStarting, nil},
		{core.DeployStarting, core.DeployFailed, nil},
	}
	for i, s := range steps {
		err := os.UpdateDeploymentStatus(ctx, d.ID, s.from, s.to, map[bool]string{true: "boom"}[s.to == core.DeployFailed], at.Add(time.Duration(i)*time.Second))
		if s.want == nil {
			must(t, err)
		} else {
			isErr(t, err, s.want)
		}
	}
	isErr(t, os.UpdateDeploymentStatus(ctx, "dep_none", core.DeployQueued, core.DeployBuilding, "", at), core.ErrNotFound)
	got, _ := os.Deployment(ctx, d.ID)
	if got.Status != core.DeployFailed || got.Error != "boom" || got.StartedAt.UnixNano() != at.Add(time.Second).UnixNano() || got.FinishedAt.IsZero() {
		t.Fatalf("after CAS %+v", got)
	}

	must(t, os.SetDeploymentImage(ctx, d.ID, "berth/x:y", "abc123", "fix"))
	live, err := os.LiveDeployment(ctx, g.service.ID, g.prod.ID)
	must(t, err)
	if live.ID != g.deployment.ID {
		t.Fatal("live deployment")
	}
	list, _ := os.Deployments(ctx, g.service.ID, g.prod.ID, 10)
	if len(list) != 2 || list[0].ID != d.ID || list[0].Image != "berth/x:y" {
		t.Fatalf("list newest first %+v", list)
	}
	one, _ := os.Deployments(ctx, g.service.ID, "", 1)
	if len(one) != 1 {
		t.Fatal("limit")
	}

	must(t, os.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, Status: core.DeployBuilding, Message: "a"}))
	must(t, os.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: d.ID, Message: "b"}))
	ev, _ := os.DeployEvents(ctx, d.ID)
	if len(ev) != 2 || ev[0].Message != "a" || ev[0].Status != core.DeployBuilding {
		t.Fatalf("events %+v", ev)
	}
}

func TestBuildLogCap(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 1)
	os := db.Org(g.org.ID)
	d := g.deployment
	empty := &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.prod.ID}
	must(t, os.CreateDeployment(ctx, empty))
	if l, err := os.BuildLog(ctx, empty.ID); err != nil || len(l) != 0 {
		t.Fatalf("empty log %q %v", l, err)
	}
	chunk := bytes.Repeat([]byte("x"), 300<<10)
	for range 4 {
		must(t, os.AppendBuildLog(ctx, d.ID, chunk))
	}
	must(t, os.AppendBuildLog(ctx, d.ID, []byte("TAIL")))
	l, err := os.BuildLog(ctx, d.ID)
	must(t, err)
	if len(l) != BuildLogCap || !strings.HasSuffix(string(l), "TAIL") {
		t.Fatalf("len %d suffix %q", len(l), l[len(l)-4:])
	}
}

func TestInstancesAndMetrics(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 1)
	os := db.Org(g.org.ID)
	i := &core.Instance{DeploymentID: g.deployment.ID, ServiceID: "ignored", State: core.InstanceStarting}
	must(t, os.CreateInstance(ctx, i))
	if i.ServiceID != g.service.ID || i.EnvironmentID != g.prod.ID {
		t.Fatalf("instance took ids from caller: %+v", i)
	}
	// CAS: a revert that expects "healthy" must not undo a concurrent stop.
	stale := *i
	stale.State, stale.Weight = core.InstanceHealthy, 100
	isErr(t, os.UpdateInstanceIfState(ctx, &stale, core.InstanceHealthy), core.ErrConflict)
	isErr(t, os.UpdateInstanceIfState(ctx, &core.Instance{ID: "ins_missing"}, core.InstanceStarting), core.ErrNotFound)
	stale.Weight = 7
	must(t, os.UpdateInstanceIfState(ctx, &stale, core.InstanceStarting))
	i.State, i.BackendAddr, i.Weight = core.InstanceStopped, "127.0.0.1:1234", 0
	must(t, os.UpdateInstance(ctx, i))
	isErr(t, os.UpdateInstanceIfState(ctx, &stale, core.InstanceHealthy), core.ErrConflict)
	// Field-level writes touch only their columns.
	j := &core.Instance{DeploymentID: g.deployment.ID, State: core.InstanceHealthy, Weight: 100, ContainerID: "c1", BackendAddr: "127.0.0.1:1"}
	must(t, os.CreateInstance(ctx, j))
	must(t, os.UpdateInstanceAddr(ctx, j.ID, "", "127.0.0.1:2"))
	isErr(t, os.UpdateInstanceRouting(ctx, j.ID, core.InstanceDraining, core.InstanceStopped, 0), core.ErrConflict)
	must(t, os.UpdateInstanceRouting(ctx, j.ID, core.InstanceHealthy, core.InstanceDraining, 0))
	gi, err := os.Instance(ctx, j.ID)
	must(t, err)
	if got := gi; got.ContainerID != "c1" || got.BackendAddr != "127.0.0.1:2" || got.State != core.InstanceDraining || got.Weight != 0 {
		t.Fatalf("field-level writes: %+v", got)
	}
	must(t, os.UpdateInstanceAddr(ctx, j.ID, "c2", "127.0.0.1:3"))
	must(t, os.UpdateInstanceRouting(ctx, j.ID, "", core.InstanceStopped, 0))
	isErr(t, os.UpdateInstanceRouting(ctx, "ins_missing", "", core.InstanceStopped, 0), core.ErrNotFound)
	isErr(t, os.UpdateInstanceAddr(ctx, "ins_missing", "", "x"), core.ErrNotFound)
	must(t, os.UpdateInstanceExtraBackends(ctx, j.ID, map[int]string{5001: "100.64.0.2:40001"}))
	isErr(t, os.UpdateInstanceExtraBackends(ctx, "ins_missing", nil), core.ErrNotFound)
	if got, _ := os.Instance(ctx, j.ID); got.ContainerID != "c2" || got.BackendAddr != "127.0.0.1:3" || got.State != core.InstanceStopped ||
		got.ExtraBackends[5001] != "100.64.0.2:40001" {
		t.Fatalf("field-level writes: %+v", got)
	}
	must(t, os.SetInstanceHealthReason(ctx, j.ID, "probe failed"))
	isErr(t, os.SetInstanceHealthReason(ctx, "ins_missing", "x"), core.ErrNotFound)
	if got, _ := os.Instance(ctx, j.ID); got.HealthReason != "probe failed" || got.ContainerID != "c2" {
		t.Fatalf("health reason write: %+v", got)
	}
	must(t, os.SetInstanceHealthReason(ctx, j.ID, ""))
	if got, _ := os.Instance(ctx, j.ID); got.HealthReason != "" {
		t.Fatalf("health reason not cleared: %+v", got)
	}
	all, _ := os.Instances(ctx, g.deployment.ID)
	active, _ := os.ServiceInstances(ctx, g.service.ID, g.prod.ID)
	live, _ := db.System().AllLiveInstances(ctx)
	if len(all) != 3 || len(active) != 1 || len(live) != 1 {
		t.Fatalf("all=%d active=%d live=%d", len(all), len(active), len(live))
	}

	now := time.Now()
	pts := []store.MetricPoint{
		{OrgID: g.org.ID, InstanceID: i.ID, At: now.Add(-8 * 24 * time.Hour), CPUMilli: 1},
		{OrgID: g.org.ID, InstanceID: i.ID, At: now.Add(-2 * time.Minute), CPUMilli: 2},
		{OrgID: g.org.ID, InstanceID: i.ID, At: now.Add(-2 * time.Minute), CPUMilli: 3}, // same minute: replaces
	}
	must(t, db.System().PutMetrics(ctx, pts))
	got, _ := os.Metrics(ctx, []string{i.ID}, time.Time{})
	if len(got) != 2 || got[1].CPUMilli != 3 {
		t.Fatalf("metrics %+v", got)
	}
	recent, _ := os.Metrics(ctx, []string{i.ID, g.instance.ID}, now.Add(-time.Hour))
	if len(recent) != 2 {
		t.Fatalf("recent %+v", recent)
	}
	must(t, db.System().PruneMetrics(ctx, now.Add(-7*24*time.Hour)))
	got, _ = os.Metrics(ctx, []string{i.ID}, time.Time{})
	if len(got) != 1 {
		t.Fatalf("after prune %+v", got)
	}
	if none, _ := os.Metrics(ctx, nil, time.Time{}); len(none) != 0 {
		t.Fatal("empty ids")
	}
}

func TestAuditLog(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 1)
	os := db.Org(g.org.ID)
	base := time.Now()
	for i := range 5 {
		must(t, os.Audit(ctx, &core.AuditEntry{Action: "a", Target: "x", At: base.Add(time.Duration(i) * time.Second)}))
	}
	page, _ := os.AuditLog(ctx, 3, store.AuditCursor{})
	if len(page) != 3 || !page[0].At.After(page[1].At) {
		t.Fatalf("page %+v", page)
	}
	next, _ := os.AuditLog(ctx, 10, store.AuditCursor{At: page[2].At})
	if len(next) != 3 { // 2 remaining of ours + the fixture's entry
		t.Fatalf("next %d", len(next))
	}
}

func TestSystemNodesTokensCerts(t *testing.T) {
	ctx := context.Background()
	sys := openTest(t).System()
	now := time.Now()

	jt := &core.JoinToken{TokenHash: []byte("t"), Ingress: true, ExpiresAt: now.Add(time.Hour), CreatedBy: "usr_x"}
	must(t, sys.CreateJoinToken(ctx, jt))
	must(t, sys.CreateJoinToken(ctx, &core.JoinToken{TokenHash: []byte("old"), ExpiresAt: now.Add(-time.Second)}))
	used, err := sys.UseJoinToken(ctx, []byte("t"), now)
	must(t, err)
	if used.ID != jt.ID || !used.Ingress || used.UsedAt.IsZero() {
		t.Fatalf("used %+v", used)
	}
	_, err = sys.UseJoinToken(ctx, []byte("t"), now)
	isErr(t, err, core.ErrNotFound)
	_, err = sys.UseJoinToken(ctx, []byte("old"), now)
	isErr(t, err, core.ErrNotFound)

	n := &core.Node{Name: "n1", Status: core.NodePending, Ingress: true, Worker: true, BackendIP: "127.0.0.1", Runsc: true}
	must(t, sys.UpsertNode(ctx, n))
	n.Version = "v2"
	must(t, sys.UpsertNode(ctx, n))
	must(t, sys.SetNodeStatus(ctx, n.ID, core.NodeOnline, now))
	isErr(t, sys.SetNodeStatus(ctx, "nod_x", core.NodeOnline, now), core.ErrNotFound)
	got, err := sys.Node(ctx, n.ID)
	must(t, err)
	if got.Version != "v2" || got.Status != core.NodeOnline || !got.Runsc || got.LastSeen.IsZero() {
		t.Fatalf("node %+v", got)
	}
	nodes, _ := sys.ListNodes(ctx)
	if len(nodes) != 1 {
		t.Fatal("list nodes")
	}

	c := &core.Certificate{Domains: []string{"a.example.com"}, CertPEM: []byte("pem"), KeyCipher: []byte("k"), KeyNonce: []byte("n"), NotAfter: now.Add(90 * 24 * time.Hour)}
	must(t, sys.UpsertCertificate(ctx, c))
	c.Domains = append(c.Domains, "b.example.com")
	must(t, sys.UpsertCertificate(ctx, c))
	certs, _ := sys.Certificates(ctx)
	if len(certs) != 1 || len(certs[0].Domains) != 2 || string(certs[0].KeyCipher) != "k" {
		t.Fatalf("certs %+v", certs)
	}

	must(t, sys.PutACMEToken(ctx, "tok", "ka", now.Add(time.Minute)))
	if ka, err := sys.ACMEToken(ctx, "tok", now); err != nil || ka != "ka" {
		t.Fatalf("acme %q %v", ka, err)
	}
	_, err = sys.ACMEToken(ctx, "tok", now.Add(time.Hour))
	isErr(t, err, core.ErrNotFound)
}

func TestInstallations(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 5)
	got, err := db.System().InstallationByGitHubID(ctx, 50)
	must(t, err)
	if got.OrgID != g.org.ID {
		t.Fatal("installation org")
	}
	_, err = db.System().InstallationByGitHubID(ctx, 51)
	isErr(t, err, core.ErrNotFound)
}

func TestTx(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 1)
	boom := errors.New("boom")
	err := db.Tx(ctx, func(s store.Store) error {
		if _, err := s.Org(g.org.ID).CreateProject(ctx, &core.Project{Slug: "tx", Name: "tx"}); err != nil {
			return err
		}
		// Nested Tx reuses the outer transaction.
		if err := s.Tx(ctx, func(s2 store.Store) error {
			return s2.System().CreateUser(ctx, &core.User{Email: "tx@example.com"})
		}); err != nil {
			return err
		}
		return boom
	})
	isErr(t, err, boom)
	ps, _ := db.Org(g.org.ID).Projects(ctx)
	if len(ps) != 1 {
		t.Fatal("rollback did not undo project")
	}
	if _, err := db.System().UserByEmail(ctx, "tx@example.com"); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("rollback did not undo user")
	}
	must(t, db.Tx(ctx, func(s store.Store) error {
		_, err := s.Org(g.org.ID).CreateProject(ctx, &core.Project{Slug: "tx", Name: "tx"})
		return err
	}))
	ps, _ = db.Org(g.org.ID).Projects(ctx)
	if len(ps) != 2 {
		t.Fatal("commit lost")
	}
}

func TestConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 1)
	errs := make(chan error, 20)
	for i := range 20 {
		go func(i int) {
			errs <- db.Org(g.org.ID).AppendBuildLog(ctx, g.deployment.ID, []byte("x"))
		}(i)
	}
	for range 20 {
		must(t, <-errs)
	}
	l, _ := db.Org(g.org.ID).BuildLog(ctx, g.deployment.ID)
	if len(l) != len("log acme")+20 {
		t.Fatalf("lost writes: %d", len(l))
	}
}

func TestServiceOwnershipScopedAndImmutable(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "owner-a", 42)
	b := buildGraph(t, db, "owner-b", 43)
	os := db.Org(a.org.ID)
	child := &core.Service{ProjectID: a.project.ID, Slug: "owned-d2", Name: "D2", OwnerServiceID: b.service.ID, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"}}
	child.Defaults()
	isErr(t, os.CreateService(ctx, child), core.ErrNotFound)
	child.OwnerServiceID = a.service.ID
	must(t, os.CreateService(ctx, child))
	got, err := os.Service(ctx, child.ID)
	must(t, err)
	if got.OwnerServiceID != a.service.ID {
		t.Fatal("owner not persisted")
	}
	got.OwnerServiceID = b.service.ID
	must(t, os.UpdateService(ctx, got))
	got, err = os.Service(ctx, child.ID)
	must(t, err)
	if got.OwnerServiceID != a.service.ID {
		t.Fatal("owner changed")
	}
}

// The pause mark is written by SetServicePaused only: a settings save keeps it, a paused
// service takes no deployment, and the autoscaler does not see it.
func TestServicePause(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 42)
	os := db.Org(g.org.ID)

	sv, err := os.Service(ctx, g.service.ID)
	must(t, err)
	if sv.Paused || !sv.PausedAt.IsZero() {
		t.Fatalf("paused by default: %+v", sv)
	}
	sv.Autoscale = &core.Autoscale{Min: 1, Max: 3, CPUPercent: 70}
	must(t, os.UpdateService(ctx, sv))
	at := time.Now().UTC().Truncate(time.Second)
	must(t, os.SetServicePaused(ctx, sv.ID, at))
	must(t, os.SetServicePaused(ctx, sv.ID, at)) // idempotent
	got, err := os.Service(ctx, sv.ID)
	must(t, err)
	if !got.Paused || !got.PausedAt.Equal(at) {
		t.Fatalf("pause: %+v", got)
	}
	// UpdateService with a copy read before the pause must not resume it.
	sv.Name = "renamed"
	must(t, os.UpdateService(ctx, sv))
	if got, _ := os.Service(ctx, sv.ID); !got.Paused || got.Name != "renamed" {
		t.Fatalf("a settings save changed the pause: %+v", got)
	}
	if l, _ := os.Services(ctx, g.project.ID); len(l) != 1 || !l[0].Paused {
		t.Fatalf("list: %+v", l)
	}
	if l, _ := db.System().AutoscaledServices(ctx); len(l) != 0 {
		t.Fatalf("the autoscaler sees a paused service: %+v", l)
	}
	d := &core.Deployment{ServiceID: sv.ID, EnvironmentID: g.prod.ID, Status: core.DeployQueued, Trigger: "manual", CreatedAt: time.Now()}
	isErr(t, os.CreateDeployment(ctx, d), core.ErrServicePaused)
	isErr(t, os.CreateDeployment(ctx, d), core.ErrConflict)

	must(t, os.SetServicePaused(ctx, sv.ID, time.Time{}))
	if got, _ := os.Service(ctx, sv.ID); got.Paused || !got.PausedAt.IsZero() {
		t.Fatalf("resume: %+v", got)
	}
	must(t, os.CreateDeployment(ctx, d))
	if l, _ := db.System().AutoscaledServices(ctx); len(l) != 1 {
		t.Fatalf("AutoscaledServices after the resume: %+v", l)
	}
	isErr(t, os.SetServicePaused(ctx, "svc_missing", at), core.ErrNotFound)
}

func TestDomainDNSAutoAndOwnedRecords(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	os := db.Org(a.org.ID)
	auto := &core.DomainDNSAuto{Status: core.DNSAutoCreated, ProviderID: "dns_1", Zone: "customer.net",
		Records:   []core.DomainDNSRecord{{Type: "A", Value: "203.0.113.7"}},
		UpdatedAt: time.Unix(1700000000, 0).UTC()}
	d := &core.Domain{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Hostname: "shop.customer.net", DNSAuto: auto}
	must(t, os.CreateDomain(ctx, d))
	load := func() core.Domain {
		t.Helper()
		ds, err := os.Domains(ctx, a.service.ID, a.prod.ID)
		must(t, err)
		for _, x := range ds {
			if x.ID == d.ID {
				return x
			}
		}
		t.Fatal("domain missing")
		return core.Domain{}
	}
	if got := load(); !reflect.DeepEqual(got.DNSAuto, auto) {
		t.Fatalf("round trip: %+v want %+v", got.DNSAuto, auto)
	}
	// UpdateDomain leaves dns_auto alone, even from a stale copy without it.
	must(t, os.UpdateDomain(ctx, &core.Domain{ID: d.ID, CertStatus: "failed"}))
	if got := load(); got.CertStatus != "failed" || got.DNSAuto == nil || got.DNSAuto.Zone != "customer.net" {
		t.Fatalf("UpdateDomain clobbered dns_auto: %+v", got)
	}
	auto2 := &core.DomainDNSAuto{Status: core.DNSAutoConflict, Off: true, UpdatedAt: time.Unix(1700000100, 0).UTC()}
	must(t, os.UpdateDomainDNSAuto(ctx, d.ID, auto2))
	if got := load(); !reflect.DeepEqual(got.DNSAuto, auto2) {
		t.Fatalf("update: %+v", got.DNSAuto)
	}
	must(t, os.UpdateDomainDNSAuto(ctx, d.ID, nil))
	if got := load(); got.DNSAuto != nil {
		t.Fatalf("not cleared: %+v", got.DNSAuto)
	}
	isErr(t, os.UpdateDomainDNSAuto(ctx, "dom_missing", nil), core.ErrNotFound)

	t0 := time.Unix(1700000000, 0).UTC()
	add := func(r store.OwnedDNSRecord) {
		t.Helper()
		must(t, os.AddOwnedDNSRecord(ctx, &r))
	}
	add(store.OwnedDNSRecord{Hostname: "shop.customer.net", ProviderID: "dns_1", Zone: "customer.net", Type: "A", Value: "1", RecordID: "b", CreatedAt: t0})
	add(store.OwnedDNSRecord{Hostname: "shop.customer.net", ProviderID: "dns_1", Zone: "customer.net", Type: "AAAA", Value: "2", RecordID: "a", CreatedAt: t0})
	add(store.OwnedDNSRecord{Hostname: "old.customer.net", ProviderID: "dns_1", Zone: "customer.net", Type: "CNAME", Value: "3", RecordID: "c", CreatedAt: t0.Add(-time.Second)})
	add(store.OwnedDNSRecord{Hostname: "shop.customer.net", ProviderID: "dns_1", Zone: "customer.net", Type: "A", Value: "upserted", RecordID: "b", CreatedAt: t0})
	got, err := os.OwnedDNSRecords(ctx)
	must(t, err)
	if len(got) != 3 || got[0].RecordID != "c" || got[1].RecordID != "a" || got[2].RecordID != "b" {
		t.Fatalf("order/count: %+v", got)
	}
	if got[2].Value != "upserted" || got[0].OrgID != a.org.ID || !got[1].CreatedAt.Equal(t0) {
		t.Fatalf("fields: %+v", got)
	}
	// Records outlive their domain.
	must(t, os.DeleteDomain(ctx, d.ID))
	if got, _ = os.OwnedDNSRecords(ctx); len(got) != 3 {
		t.Fatalf("records after domain delete: %+v", got)
	}
	must(t, os.DeleteOwnedDNSRecord(ctx, "dns_1", "a"))
	must(t, os.DeleteOwnedDNSRecord(ctx, "dns_1", "a"))
	must(t, os.DeleteOwnedDNSRecord(ctx, "dns_1", "never"))
	if got, _ = os.OwnedDNSRecords(ctx); len(got) != 2 {
		t.Fatalf("after delete: %+v", got)
	}
}
