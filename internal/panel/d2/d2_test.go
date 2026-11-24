package d2

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

type plainBox struct{}

func (plainBox) EncryptVariable(_ context.Context, v *core.Variable, value []byte) error {
	v.Ciphertext, v.Nonce = append([]byte(nil), value...), []byte("n")
	return nil
}

func (plainBox) Resolve(ctx context.Context, os store.OrgStore, envID, serviceID string) (map[string]string, []string, error) {
	vs, err := os.Variables(ctx, envID)
	if err != nil {
		return nil, nil, err
	}
	out := map[string]string{}
	for _, v := range vs {
		if v.ServiceID == "" || v.ServiceID == serviceID {
			out[v.Key] = string(v.Ciphertext)
		}
	}
	return out, nil, nil
}

func (plainBox) SealOrgSecret(_ context.Context, orgID, purpose, id string, value []byte) ([]byte, []byte, error) {
	return append([]byte(nil), value...), []byte(orgID + "|" + purpose + "|" + id), nil
}

func (plainBox) OpenOrgSecret(_ context.Context, orgID, purpose, id string, ct, nonce []byte) ([]byte, error) {
	if string(nonce) != orgID+"|"+purpose+"|"+id {
		return nil, errors.New("org secret: wrong org, purpose or id")
	}
	return append([]byte(nil), ct...), nil
}

type kicks struct{ n int }

func (k *kicks) Kick() { k.n++ }

// teardown runs the same hook the orchestrator runs before it deletes a service.
type teardown struct {
	ms  *memstore.Store
	dbs *databases.Manager
}

func (t teardown) DeleteService(ctx context.Context, orgID, id string) (*core.TeardownReport, error) {
	os := t.ms.Org(orgID)
	svc, err := os.Service(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := t.dbs.ServiceDeleting(ctx, os, svc); err != nil {
		return nil, err
	}
	return &core.TeardownReport{}, os.DeleteService(ctx, id)
}

type env struct {
	t       *testing.T
	ctx     context.Context
	ms      *memstore.Store
	m       *Manager
	dbs     *databases.Manager
	kicks   *kicks
	org     string
	project string
	prod    string
	preview string
	app     *core.Service
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	ms := memstore.New()
	u := &core.User{ID: ids.New(ids.User), Email: "a@example.com"}
	if err := ms.System().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	o := &core.Org{ID: ids.New(ids.Org), Slug: "a"}
	if err := ms.System().CreateOrg(ctx, o, u.ID, &core.OrgKey{}); err != nil {
		t.Fatal(err)
	}
	os := ms.Org(o.ID)
	p := &core.Project{ID: ids.New(ids.Project), Slug: "p"}
	prod, err := os.CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	pr := &core.Environment{ID: ids.New(ids.Environment), ProjectID: p.ID, Kind: core.EnvPreview, Name: "pr-1"}
	if err := os.CreateEnvironment(ctx, pr); err != nil {
		t.Fatal(err)
	}
	app := &core.Service{ID: ids.New(ids.Service), ProjectID: p.ID, Name: "api", Slug: "api", Source: core.Source{Type: core.SourceImage, Image: "nginx:1"}}
	app.Defaults()
	if err := os.CreateService(ctx, app); err != nil {
		t.Fatal(err)
	}
	dbs := &databases.Manager{Store: ms, Secrets: plainBox{}}
	k := &kicks{}
	return &env{t: t, ctx: ctx, ms: ms, dbs: dbs, kicks: k, org: o.ID, project: p.ID, prod: prod.ID, preview: pr.ID, app: app,
		m: &Manager{Store: ms, Databases: dbs, Teardown: teardown{ms: ms, dbs: dbs}, Deploys: k}}
}

func (e *env) store() store.OrgStore { return e.ms.Org(e.org) }

func (e *env) d2Services() []core.Service {
	e.t.Helper()
	svcs, err := e.store().Services(e.ctx, e.project)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []core.Service
	for _, s := range svcs {
		if s.Platform == Platform {
			out = append(out, s)
		}
	}
	return out
}

func (e *env) varsOf(envID, serviceID string) map[string]string {
	e.t.Helper()
	vs, err := e.store().Variables(e.ctx, envID)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]string{}
	for _, v := range vs {
		if v.ServiceID == serviceID {
			out[v.Key] = string(v.Ciphertext)
		}
	}
	return out
}

func (e *env) makeService(name, platform string, project string, kind string) *core.Service {
	e.t.Helper()
	s := &core.Service{ID: ids.New(ids.Service), ProjectID: project, Name: name, Slug: name, Platform: platform, Source: core.Source{Type: core.SourceImage, Image: "nginx:1"}}
	if kind != "" {
		s = &core.Service{ID: ids.New(ids.Service), ProjectID: project, Name: name, Slug: name, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: kind}}
		s.Defaults()
		if err := databases.Normalize(s); err != nil {
			e.t.Fatal(err)
		}
		if err := e.dbs.Create(e.ctx, e.ms, e.org, s, databases.CreateOptions{}); err != nil {
			e.t.Fatal(err)
		}
		return s
	}
	s.Defaults()
	if err := e.store().CreateService(e.ctx, s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func TestEnableIsIdempotent(t *testing.T) {
	e := newEnv(t)
	v1, err := e.m.Enable(e.ctx, e.org, e.project, "u")
	if err != nil {
		t.Fatal(err)
	}
	if !v1.Enabled || v1.Status != "provisioning" || len(v1.EnvKeys) != 2 {
		t.Fatalf("first enable view = %+v", v1)
	}
	first := e.d2Services()
	if len(first) != 1 {
		t.Fatalf("hidden services = %d, want 1", len(first))
	}
	if got := e.varsOf(e.prod, first[0].ID); got[databases.LibSQLTokenKey] == "" {
		t.Fatalf("database credentials not provisioned: %v", got)
	}
	if _, err := e.m.Enable(e.ctx, e.org, e.project, "u"); err != nil {
		t.Fatal(err)
	}
	second := e.d2Services()
	if len(second) != 1 || second[0].ID != first[0].ID {
		t.Fatalf("second enable changed the service: %+v", second)
	}
	if e.kicks.n != 1 {
		t.Fatalf("kicks = %d, want 1", e.kicks.n)
	}
	deps, _ := e.store().Deployments(e.ctx, first[0].ID, e.prod, 10)
	if len(deps) != 1 {
		t.Fatalf("deployments = %d, want 1", len(deps))
	}
}

func TestBindUnbindAppliesVariablesEverywhere(t *testing.T) {
	e := newEnv(t)
	if _, err := e.m.Enable(e.ctx, e.org, e.project, "u"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Bind(e.ctx, e.org, e.project, e.app.ID, "u"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Bind(e.ctx, e.org, e.project, e.app.ID, "u"); err != nil {
		t.Fatalf("second bind: %v", err)
	}
	v, err := e.m.Get(e.ctx, e.org, e.project, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Bindings) != 1 || v.Bindings[0].ServiceID != e.app.ID {
		t.Fatalf("bindings = %+v", v.Bindings)
	}
	for _, env := range []string{e.prod, e.preview} {
		got := e.varsOf(env, e.app.ID)
		if got[databases.LibSQLURLKey] == "" || got[databases.LibSQLTokenKey] == "" {
			t.Fatalf("env %s: app variables = %v", env, got)
		}
	}
	if err := e.m.Unbind(e.ctx, e.org, e.project, e.app.ID); err != nil {
		t.Fatal(err)
	}
	for _, env := range []string{e.prod, e.preview} {
		if got := e.varsOf(env, e.app.ID); len(got) != 0 {
			t.Fatalf("env %s: variables left after unbind: %v", env, got)
		}
	}
	if v, _ := e.m.Get(e.ctx, e.org, e.project, ""); len(v.Bindings) != 0 {
		t.Fatalf("bindings after unbind = %+v", v.Bindings)
	}
}

func TestBindRejectsTargets(t *testing.T) {
	cases := []struct {
		name    string
		target  func(e *env) string
		wantErr error
	}{
		{"platform service", func(e *env) string {
			return e.makeService("storage", "storage", e.project, "").ID
		}, core.ErrNotFound},
		{"other project", func(e *env) string {
			p2 := &core.Project{ID: ids.New(ids.Project), Slug: "other"}
			if _, err := e.store().CreateProject(e.ctx, p2); err != nil {
				e.t.Fatal(err)
			}
			return e.makeService("foreign", "", p2.ID, "").ID
		}, core.ErrNotFound},
		{"database service", func(e *env) string {
			return e.makeService("pg", "", e.project, "postgres").ID
		}, core.ErrInvalid},
		{"deleting service", func(e *env) string {
			s := e.makeService("gone", "", e.project, "")
			if err := e.store().MarkServiceDeleting(e.ctx, s.ID); err != nil {
				e.t.Fatal(err)
			}
			return s.ID
		}, core.ErrNotFound},
		{"unknown service", func(e *env) string { return "svc_missing" }, core.ErrNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if _, err := e.m.Enable(e.ctx, e.org, e.project, "u"); err != nil {
				t.Fatal(err)
			}
			err := e.m.Bind(e.ctx, e.org, e.project, tc.target(e), "u")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Bind error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestCrossTenantIsNotFound(t *testing.T) {
	e := newEnv(t)
	if _, err := e.m.Enable(e.ctx, e.org, e.project, "u"); err != nil {
		t.Fatal(err)
	}
	ctx := e.ctx
	o2 := &core.Org{ID: ids.New(ids.Org), Slug: "b"}
	if err := e.ms.System().CreateOrg(ctx, o2, "", &core.OrgKey{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Enable(ctx, o2.ID, e.project, "u"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("enable across tenants = %v", err)
	}
	if _, err := e.m.Get(ctx, o2.ID, e.project, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("get across tenants = %v", err)
	}
	if err := e.m.Bind(ctx, o2.ID, e.project, e.app.ID, "u"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("bind across tenants = %v", err)
	}
	if _, _, _, err := e.m.Target(ctx, o2.ID, e.project, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("target across tenants = %v", err)
	}
}

func TestDisableRemovesBindingsAndService(t *testing.T) {
	e := newEnv(t)
	if _, err := e.m.Enable(e.ctx, e.org, e.project, "u"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Bind(e.ctx, e.org, e.project, e.app.ID, "u"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Disable(e.ctx, e.org, e.project); err != nil {
		t.Fatal(err)
	}
	if n := len(e.d2Services()); n != 0 {
		t.Fatalf("hidden services after disable = %d", n)
	}
	if got := e.varsOf(e.prod, e.app.ID); len(got) != 0 {
		t.Fatalf("app variables after disable: %v", got)
	}
	v, err := e.m.Get(e.ctx, e.org, e.project, "")
	if err != nil {
		t.Fatal(err)
	}
	if v.Enabled || v.Status != "disabled" {
		t.Fatalf("view after disable = %+v", v)
	}
	if err := e.m.Disable(e.ctx, e.org, e.project); err != nil {
		t.Fatalf("second disable: %v", err)
	}
}

func TestUnbindKeepsKeysAnotherDatabaseSupplies(t *testing.T) {
	e := newEnv(t)
	if _, err := e.m.Enable(e.ctx, e.org, e.project, "u"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Bind(e.ctx, e.org, e.project, e.app.ID, "u"); err != nil {
		t.Fatal(err)
	}
	other := e.makeService("other-libsql", "", e.project, "libsql")
	if err := e.dbs.Link(e.ctx, e.org, other.ID, e.app.ID, "u"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.Unbind(e.ctx, e.org, e.project, e.app.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.varsOf(e.prod, e.app.ID); got[databases.LibSQLURLKey] == "" {
		t.Fatalf("shared key removed: %v", got)
	}
}

func TestAttachInsideTransaction(t *testing.T) {
	e := newEnv(t)
	e.app.Source.Type = core.SourceWorker
	if err := e.store().UpdateService(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	var first string
	err := e.ms.Tx(e.ctx, func(tx store.Store) error {
		id, err := e.m.Attach(e.ctx, tx, e.org, e.project, e.app.ID, "u")
		first = id
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(e.d2Services()); n != 1 {
		t.Fatalf("hidden services = %d, want 1", n)
	}
	v, err := e.m.Get(e.ctx, e.org, e.project, "")
	if err != nil {
		t.Fatal(err)
	}
	if !v.Enabled || len(v.Bindings) != 1 || v.Bindings[0].ServiceID != e.app.ID || !v.Bindings[0].Locked {
		t.Fatalf("view after attach = %+v", v)
	}
	if err := e.m.Unbind(e.ctx, e.org, e.project, e.app.ID); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("owned binding removed: %v", err)
	}
	if err := e.m.Disable(e.ctx, e.org, e.project); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("owned database disabled: %v", err)
	}
	if v.OwnerServiceID != "" {
		t.Fatalf("view owner = %q", v.OwnerServiceID)
	}
	err = e.ms.Tx(e.ctx, func(tx store.Store) error {
		id, err := e.m.Attach(e.ctx, tx, e.org, e.project, e.app.ID, "u")
		if id != first {
			t.Fatalf("second attach id = %s, want %s", id, first)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestQuotaBlocksNewDatabase(t *testing.T) {
	e := newEnv(t)
	e.m.Quota = func(context.Context, store.OrgStore, *core.Service) error { return core.ErrQuotaExceeded }
	if _, err := e.m.Enable(e.ctx, e.org, e.project, "u"); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("enable over quota = %v", err)
	}
	err := e.ms.Tx(e.ctx, func(tx store.Store) error {
		_, err := e.m.Attach(e.ctx, tx, e.org, e.project, e.app.ID, "u")
		return err
	})
	if !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("attach over quota = %v", err)
	}
	if n := len(e.d2Services()); n != 0 {
		t.Fatalf("hidden services created over quota: %d", n)
	}
}

func TestAttachRejectsDatabaseAndPlatformTargets(t *testing.T) {
	cases := []struct {
		name    string
		target  func(e *env) string
		wantErr error
	}{
		{"database", func(e *env) string { return e.makeService("pg", "", e.project, "postgres").ID }, core.ErrInvalid},
		{"platform", func(e *env) string { return e.makeService("s3", "storage", e.project, "").ID }, core.ErrNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			err := e.ms.Tx(e.ctx, func(tx store.Store) error {
				_, err := e.m.Attach(e.ctx, tx, e.org, e.project, tc.target(e), "u")
				return err
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Attach error = %v, want %v", err, tc.wantErr)
			}
			if n := len(e.d2Services()); n != 0 {
				t.Fatalf("hidden services created by rejected attach: %d", n)
			}
		})
	}
}

func TestTargetScopesEnvironment(t *testing.T) {
	e := newEnv(t)
	if _, _, _, err := e.m.Target(e.ctx, e.org, e.project, ""); !errors.Is(err, ErrDisabled) {
		t.Fatalf("target before enable = %v", err)
	}
	if _, err := e.m.Enable(e.ctx, e.org, e.project, "u"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		env     string
		wantEnv string
		wantErr error
	}{
		{"default is production", "", e.prod, nil},
		{"preview", e.preview, "env_resources_" + e.project, nil},
		{"unknown environment", "env_missing", "", core.ErrNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, svc, env, err := e.m.Target(e.ctx, e.org, e.project, tc.env)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			if env.ID != tc.wantEnv || svc.Platform != Platform {
				t.Fatalf("target = env %s svc %+v", env.ID, svc)
			}
		})
	}
}

func TestDeployState(t *testing.T) {
	cases := []struct {
		name string
		ds   []core.Deployment
		want string
	}{
		{"none", nil, "provisioning"},
		{"queued", []core.Deployment{{Status: core.DeployQueued}}, "provisioning"},
		{"live", []core.Deployment{{Status: core.DeployLive}}, "ready"},
		{"failed newest", []core.Deployment{{Status: core.DeployFailed}, {Status: core.DeployLive}}, "failed"},
		{"redeploy over live", []core.Deployment{{Status: core.DeployBuilding}, {Status: core.DeployLive}}, "ready"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := deployState(tc.ds); got != tc.want {
				t.Fatalf("deployState = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestEnableDeploysIntoRunningPreviewsOnly(t *testing.T) {
	e := newEnv(t)
	os := e.store()
	active, err := os.Environment(e.ctx, e.preview)
	if err != nil {
		t.Fatal(err)
	}
	active.Status = core.EnvActive
	if err := os.UpdateEnvironment(e.ctx, active); err != nil {
		t.Fatal(err)
	}
	sleeping := &core.Environment{ID: ids.New(ids.Environment), ProjectID: e.project, Kind: core.EnvPreview, Name: "pr-2", Status: core.EnvSleeping}
	if err := os.CreateEnvironment(e.ctx, sleeping); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.Enable(e.ctx, e.org, e.project, "u"); err != nil {
		t.Fatal(err)
	}
	db := e.d2Services()[0]
	for envID, want := range map[string]int{e.prod: 1, e.preview: 0, sleeping.ID: 0, "env_resources_" + e.project: 1} {
		deps, err := os.Deployments(e.ctx, db.ID, envID, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(deps) != want {
			t.Fatalf("env %s: deployments = %d, want %d", envID, len(deps), want)
		}
	}
}

func TestGetReportsTheRequestedEnvironment(t *testing.T) {
	e := newEnv(t)
	if _, err := e.m.Enable(e.ctx, e.org, e.project, "u"); err != nil {
		t.Fatal(err)
	}
	db := e.d2Services()[0]
	deps, err := e.store().Deployments(e.ctx, db.ID, e.prod, 1)
	if err != nil || len(deps) != 1 {
		t.Fatalf("production deployment: %v %v", deps, err)
	}
	if err := e.store().UpdateDeploymentStatus(e.ctx, deps[0].ID, deps[0].Status, core.DeployLive, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	prod, err := e.m.Get(e.ctx, e.org, e.project, "")
	if err != nil {
		t.Fatal(err)
	}
	if prod.Environment != e.prod || prod.Status != "ready" {
		t.Fatalf("production view = %+v", prod)
	}
	// The preview has no D2 deployment of its own yet, so it is not ready just because production is.
	pv, err := e.m.Get(e.ctx, e.org, e.project, e.preview)
	if err != nil {
		t.Fatal(err)
	}
	if pv.Environment != "env_resources_"+e.project || pv.Status == "ready" {
		t.Fatalf("preview view = %+v", pv)
	}
}

func TestMultiServicePreviewInjectionUsesSharedD2(t *testing.T) {
	e := newEnv(t)
	os := e.store()
	ctx := e.ctx
	if _, err := e.m.Enable(ctx, e.org, e.project, ""); err != nil {
		t.Fatal(err)
	}
	second := e.makeService("second", "", e.project, "")
	pr2 := &core.Environment{ID: "env_second_preview", ProjectID: e.project, Kind: core.EnvPreview, Name: "compose-preview", Status: core.EnvActive}
	if err := os.CreateEnvironment(ctx, pr2); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*core.Service{e.app, second} {
		if err := e.m.Bind(ctx, e.org, e.project, s.ID, ""); err != nil {
			t.Fatal(err)
		}
	}
	firstEnv, _ := os.Environment(ctx, e.preview)
	prodEnv, _ := os.Environment(ctx, e.prod)
	if err := e.dbs.PrepareDeploy(ctx, os, e.app, firstEnv); err != nil {
		t.Fatal(err)
	}
	if err := e.dbs.PrepareDeploy(ctx, os, second, pr2); err != nil {
		t.Fatal(err)
	}
	if err := e.dbs.PrepareDeploy(ctx, os, e.app, prodEnv); err != nil {
		t.Fatal(err)
	}
	a, b, p := e.varsOf(e.preview, e.app.ID), e.varsOf(pr2.ID, second.ID), e.varsOf(e.prod, e.app.ID)
	if a[databases.LibSQLTokenKey] == "" || a[databases.LibSQLTokenKey] != b[databases.LibSQLTokenKey] || a[databases.LibSQLURLKey] != b[databases.LibSQLURLKey] {
		t.Fatal("preview bindings disagree")
	}
	if a[databases.LibSQLTokenKey] == p[databases.LibSQLTokenKey] || a[databases.LibSQLURLKey] == p[databases.LibSQLURLKey] {
		t.Fatal("production credentials injected into preview")
	}
	if err := e.m.Unbind(ctx, e.org, e.project, second.ID); err != nil {
		t.Fatal(err)
	}
	if len(e.d2Services()) != 1 {
		t.Fatal("unbind removed database")
	}
	if got := e.varsOf(pr2.ID, second.ID); got[databases.LibSQLTokenKey] != "" {
		t.Fatal("unbound variables remain")
	}
	if got := e.varsOf(e.preview, e.app.ID); got[databases.LibSQLTokenKey] != a[databases.LibSQLTokenKey] {
		t.Fatal("other service lost binding")
	}
}

func TestEnvD2PrefersTheReplicatedPrimary(t *testing.T) {
	e := newEnv(t)
	if _, err := e.m.Enable(e.ctx, e.org, e.project, "u"); err != nil {
		t.Fatal(err)
	}
	db := e.d2Services()[0]
	db.Replicas = 3
	if err := e.store().UpdateService(e.ctx, &db); err != nil {
		t.Fatal(err)
	}
	for o := range 3 {
		if err := e.store().CreateInstance(e.ctx, &core.Instance{ID: ids.New(ids.Instance), ServiceID: db.ID, EnvironmentID: e.prod, NodeID: fmt.Sprintf("node%d", o),
			Member: o, State: core.InstanceHealthy, Weight: 1, BackendAddr: fmt.Sprintf("127.0.0.1:%d", 20000+o)}); err != nil {
			t.Fatal(err)
		}
		role := core.DBReplica
		if o == 0 {
			role = core.DBPrimary
		}
		if err := e.store().PutDBMember(e.ctx, &core.DBMember{ServiceID: db.ID, EnvironmentID: e.prod, Ordinal: o, NodeID: fmt.Sprintf("node%d", o), Role: role}); err != nil {
			t.Fatal(err)
		}
	}
	route := func() string {
		t.Helper()
		r, err := e.m.EnvD2(e.ctx, e.org, e.project, e.prod)
		if err != nil {
			t.Fatal(err)
		}
		return r.GetBackend()
	}
	if got := route(); got != "127.0.0.1:20000" {
		t.Fatalf("backend %s, want the primary", got)
	}
	if err := e.store().SetDBPrimary(e.ctx, db.ID, e.prod, 2); err != nil {
		t.Fatal(err)
	}
	if got := route(); got != "127.0.0.1:20002" {
		t.Fatalf("backend %s, want the new primary", got)
	}
}

// A replicated D2 database's backend for a node's agent is the nearest healthy member: one on the
// node itself, else one in its region, else the primary; a member behind another node's loopback
// is never chosen for it; without a node (EnvD2) the primary still wins.
func TestEnvD2OnPicksTheNearestMember(t *testing.T) {
	e := newEnv(t)
	if _, err := e.m.Enable(e.ctx, e.org, e.project, "u"); err != nil {
		t.Fatal(err)
	}
	db := e.d2Services()[0]
	db.Replicas = 4
	if err := e.store().UpdateService(e.ctx, &db); err != nil {
		t.Fatal(err)
	}
	regions := map[string]string{"nodeA": "nrt", "nodeB": "nrt", "nodeC": "sgp", "nodeD": "sgp", "nodeE": "sgp"}
	for n, r := range regions {
		if err := e.ms.System().UpsertNode(e.ctx, &core.Node{ID: n, Name: n}); err != nil {
			t.Fatal(err)
		}
		if err := e.ms.System().SetNodeRegion(e.ctx, n, r); err != nil {
			t.Fatal(err)
		}
	}
	// member 0 (primary) on nodeA, 1 on nodeB, 2 on nodeC (sgp), 3 on nodeD behind a loopback.
	members := []struct {
		node, addr string
	}{{"nodeA", "10.0.0.1:20000"}, {"nodeB", "10.0.0.2:20001"}, {"nodeC", "10.0.0.3:20002"}, {"nodeD", "127.0.0.1:20003"}}
	for o, m := range members {
		if err := e.store().CreateInstance(e.ctx, &core.Instance{ID: ids.New(ids.Instance), ServiceID: db.ID, EnvironmentID: e.prod, NodeID: m.node,
			Member: o, State: core.InstanceHealthy, Weight: 1, BackendAddr: m.addr}); err != nil {
			t.Fatal(err)
		}
		role := core.DBReplica
		if o == 0 {
			role = core.DBPrimary
		}
		if err := e.store().PutDBMember(e.ctx, &core.DBMember{ServiceID: db.ID, EnvironmentID: e.prod, Ordinal: o, NodeID: m.node, Role: role}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		node, want, wantNode string
	}{
		{"nodeB", "10.0.0.2:20001", "nodeB"},  // a replica on the node itself
		{"nodeA", "10.0.0.1:20000", "nodeA"},  // the primary is on the node itself
		{"nodeD", "127.0.0.1:20003", "nodeD"}, // its own loopback
		{"nodeE", "10.0.0.3:20002", "nodeC"},  // no member on nodeE: the one in its region (sgp), not the loopback one on nodeD
		{"nodeZ", "10.0.0.1:20000", "nodeA"},  // an unknown node: the primary
		{"", "10.0.0.1:20000", "nodeA"},       // EnvD2: the primary, as before
	} {
		r, err := e.m.EnvD2On(e.ctx, e.org, e.project, e.prod, tc.node)
		if err != nil {
			t.Fatal(err)
		}
		if r.GetBackend() != tc.want || r.GetNodeId() != tc.wantNode {
			t.Errorf("node %q: backend %s on %s, want %s on %s", tc.node, r.GetBackend(), r.GetNodeId(), tc.want, tc.wantNode)
		}
	}
	// A node in a region with no member of its own and only loopback members elsewhere falls
	// back to the primary rather than to a backend it cannot reach.
	if err := e.ms.System().UpsertNode(e.ctx, &core.Node{ID: "nodeF", Name: "nodeF"}); err != nil {
		t.Fatal(err)
	}
	if err := e.ms.System().SetNodeRegion(e.ctx, "nodeF", "fra"); err != nil {
		t.Fatal(err)
	}
	if r, _ := e.m.EnvD2On(e.ctx, e.org, e.project, e.prod, "nodeF"); r.GetBackend() != "10.0.0.1:20000" {
		t.Errorf("a node with no member in its region got %s, want the primary", r.GetBackend())
	}
}
