package templates

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// ---------- catalog schema validation (load) ----------

func TestMultiDatabaseCatalogValidation(t *testing.T) {
	base := "id: multi\nname: n\nicon: i\ndescription: {en: e, zh: z}\ncompose: |\n  services:\n    app:\n      image: a:1\n      ports: [\"8080\"]\n"
	cases := []struct{ name, extra string }{
		{"database and databases together",
			"database: {name: d, kind: postgres, link_to: [app]}\ndatabases: [{name: d2, kind: redis, env_prefix: CACHE, link_to: [app]}]\n"},
		{"unknown bind",
			"databases: [{name: d, kind: postgres, env_prefix: DB, bind: maybe, link_to: [app]}]\n"},
		{"existing bind for an unsupported kind",
			"databases: [{name: d, kind: mysql, env_prefix: DB, bind: existing, link_to: [app]}]\n"},
		{"either bind for an unsupported kind",
			"databases: [{name: d, kind: mongodb, env_prefix: DB, bind: either, link_to: [app]}]\n"},
		{"missing env_prefix",
			"databases: [{name: d, kind: postgres, link_to: [app]}]\n"},
		{"lowercase env_prefix",
			"databases: [{name: d, kind: postgres, env_prefix: db, link_to: [app]}]\n"},
		{"env_prefix starting with a digit",
			"databases: [{name: d, kind: postgres, env_prefix: \"1DB\", link_to: [app]}]\n"},
		{"duplicate env_prefix",
			"databases: [{name: d, kind: postgres, env_prefix: DB, link_to: [app]}, {name: d2, kind: redis, env_prefix: DB, link_to: [app]}]\n"},
		{"duplicate database name",
			"databases: [{name: d, kind: postgres, env_prefix: DB, link_to: [app]}, {name: d, kind: redis, env_prefix: CACHE, link_to: [app]}]\n"},
		{"env_prefix clashes with a variable",
			"databases: [{name: d, kind: postgres, env_prefix: APIKEY, link_to: [app]}]\nvariables: [{key: APIKEY, description: {en: e, zh: z}}]\n"},
		{"env_prefix clashes with a variable's derived suffix",
			"databases: [{name: d, kind: postgres, env_prefix: DB, link_to: [app]}]\nvariables: [{key: DB_HOST, description: {en: e, zh: z}}]\n"},
		{"env_prefix clashes with a project_variable",
			"databases: [{name: d, kind: postgres, env_prefix: SHARED, link_to: [app]}]\nvariables: [{key: SHARED, description: {en: e, zh: z}}]\nproject_variables: [SHARED]\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(base + tc.extra)}}); err == nil {
				t.Fatal("invalid catalog accepted")
			}
		})
	}
	// A genuinely invalid replicas case: libsql is never clustered.
	bad := base + "databases: [{name: d, kind: libsql, env_prefix: DB, replicas: 2, link_to: [app]}]\n"
	if _, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(bad)}}); err == nil {
		t.Fatal("invalid replicas accepted")
	}
}

func TestMultiDatabaseCatalogAccepts(t *testing.T) {
	good := "id: multi\nname: n\nicon: i\ndescription: {en: e, zh: z}\ncompose: |\n  services:\n    app:\n      image: a:1\n      ports: [\"8080\"]\n" +
		"databases:\n  - {name: pg, kind: postgres, env_prefix: DATABASE, bind: new, link_to: [app]}\n  - {name: rd, kind: redis, env_prefix: CACHE, bind: existing, link_to: [app]}\n  - {name: rd2, kind: redis, env_prefix: CACHE2, bind: either, link_to: [app]}\n"
	all, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(good)}})
	if err != nil || len(all) != 1 {
		t.Fatalf("valid multi-database fixture: %+v %v", all, err)
	}
	tpl := all[0]
	if len(tpl.Databases) != 3 {
		t.Fatalf("databases = %+v", tpl.Databases)
	}
	if tpl.Databases[1].Bind != "existing" || tpl.Databases[2].Bind != "either" {
		t.Fatalf("bind modes not preserved: %+v", tpl.Databases)
	}
}

func TestLegacySingleDatabaseNormalizesIntoDatabases(t *testing.T) {
	good := "id: legacy\nname: n\nicon: i\ndescription: {en: e, zh: z}\ndatabase: {name: d, kind: postgres, link_to: [app]}\ncompose: |\n  services:\n    app:\n      image: a:1\n      ports: [\"8080\"]\n"
	all, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(good)}})
	if err != nil || len(all) != 1 {
		t.Fatalf("valid legacy fixture: %+v %v", all, err)
	}
	tpl := all[0]
	if tpl.Database == nil || tpl.Database.Name != "d" {
		t.Fatalf("legacy Database field lost: %+v", tpl.Database)
	}
	if len(tpl.Databases) != 1 || tpl.Databases[0].EnvPrefix != "DB" || tpl.Databases[0].Bind != "new" || tpl.Databases[0].Name != "d" {
		t.Fatalf("legacy database did not normalize: %+v", tpl.Databases)
	}
}

func TestGitTemplateRejectsDatabasesPlural(t *testing.T) {
	good := "id: fixture\nkind: git\nrepo: https://example.com/repo.git\nbranch: main\nworker_database: libsql\n" +
		"databases: [{name: d, kind: libsql, env_prefix: DB, link_to: [worker]}]\n"
	if _, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(good)}}); err == nil {
		t.Fatal("a git template with databases (plural) was accepted")
	}
}

// ---------- install flow (new vs existing bind) ----------

// fakeIsolator is a databases.PostgresIsolator that never talks to an agent. It records every
// call ("envID/name") so a test can check what was provisioned and, on a later failure, that
// everything provisioned was rolled back again.
type fakeIsolator struct {
	fail                       bool
	provisioned, deprovisioned []string
	requiredModes              []string
}

func (f *fakeIsolator) Provision(_ context.Context, _ *core.Service, envID, name, _, requiredPoolMode string) error {
	if f.fail {
		return errors.New("isolator unavailable")
	}
	f.provisioned = append(f.provisioned, envID+"/"+name)
	f.requiredModes = append(f.requiredModes, requiredPoolMode)
	return nil
}

func (f *fakeIsolator) Deprovision(_ context.Context, _ *core.Service, envID, name string) error {
	f.deprovisioned = append(f.deprovisioned, envID+"/"+name)
	return nil
}

func multiDBCompose() string {
	return `
services:
  app:
    image: sub2api/app:1.0.0
    ports: ["8080"]
    environment:
      DATABASE_HOST: ${DATABASE_HOST}
      DATABASE_PORT: ${DATABASE_PORT}
      DATABASE_USER: ${DATABASE_USER}
      DATABASE_PASSWORD: ${DATABASE_PASSWORD}
      DATABASE_NAME: ${DATABASE_NAME}
      DATABASE_URL: ${DATABASE_URL}
      REDIS_HOST: ${REDIS_HOST}
      REDIS_PORT: ${REDIS_PORT}
      REDIS_PASSWORD: ${REDIS_PASSWORD}
      REDIS_DB: ${REDIS_DB}
`
}

func multiDBTemplate() *Template {
	return &Template{
		ID: "multidb", Name: "Multi DB", Icon: "i", Description: Text{EN: "e", ZH: "z"},
		Databases: []Database{
			{Name: "app-pg", Kind: "postgres", EnvPrefix: "DATABASE", Bind: "new", LinkTo: []string{"app"}},
			{Name: "app-redis", Kind: "redis", EnvPrefix: "REDIS", Bind: "new", LinkTo: []string{"app"}},
		},
		Compose: multiDBCompose(),
	}
}

func appVars(t *testing.T, ms store.Store, org, envID string, services []core.Service) map[string]string {
	t.Helper()
	for _, s := range services {
		if s.Slug == "app" {
			m, _, err := plainBox{}.Resolve(context.Background(), ms.Org(org), envID, s.ID)
			if err != nil {
				t.Fatal(err)
			}
			return m
		}
	}
	t.Fatal("app service not found")
	return nil
}

func TestMultiDatabaseNewInstall(t *testing.T) {
	ctx := context.Background()
	ms, org, p, env, in := setup(t)
	tpl := multiDBTemplate()
	res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Databases) != 2 || len(res.Bound) != 0 {
		t.Fatalf("databases = %+v bound = %+v", res.Databases, res.Bound)
	}
	kinds := map[string]bool{}
	for _, d := range res.Databases {
		kinds[d.Source.DatabaseKind] = true
	}
	if !kinds["postgres"] || !kinds["redis"] {
		t.Fatalf("expected one postgres and one redis database: %+v", res.Databases)
	}
	v := appVars(t, ms, org, env.ID, res.Services)
	if v["DATABASE_HOST"] == "" || v["DATABASE_PASSWORD"] == "" || v["DATABASE_URL"] == "" {
		t.Fatalf("app did not get baked-in postgres variables: %v", v)
	}
	if v["REDIS_HOST"] == "" || v["REDIS_PASSWORD"] == "" {
		t.Fatalf("app did not get baked-in redis variables: %v", v)
	}
	if strings.Contains(v["DATABASE_HOST"], "redis") {
		t.Fatal("database and redis hosts mixed up")
	}
	// Installing a second time still conflicts on names, like a single-database template.
	if _, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, false, nil); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("second install: %v", err)
	}
}

func TestMultiDatabaseExistingBindRequiresAChoice(t *testing.T) {
	ctx := context.Background()
	_, org, p, _, in := setup(t)
	in.Databases.Isolator = &fakeIsolator{}
	tpl := &Template{
		ID: "bindtpl", Name: "n", Icon: "i", Description: Text{EN: "e", ZH: "z"},
		Databases: []Database{{Name: "db", Kind: "postgres", EnvPrefix: "DATABASE", Bind: "existing", LinkTo: []string{"app"}}},
		Compose:   `services: {app: {image: a:1, ports: ["8080"], environment: {DATABASE_HOST: "${DATABASE_HOST}"}}}`,
	}
	if _, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, true, nil); err == nil {
		t.Fatal("missing bind choice accepted")
	}
	if _, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, true, map[string]DatabaseChoice{"DATABASE": {Mode: "existing"}}); err == nil {
		t.Fatal("choice without a service id accepted")
	}
}

// existingDB creates a database service directly (as if it predates this template install, or
// was created by another template) in p, outside the Installer entirely.
func existingDB(t *testing.T, in *Installer, org string, p *core.Project, kind string) *core.Service {
	t.Helper()
	svc := &core.Service{ID: ids.NewService("a"), ProjectID: p.ID, Name: kind + "-shared", Slug: kind + "-shared", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: kind}}
	svc.Defaults()
	if err := databases.Normalize(svc); err != nil {
		t.Fatal(err)
	}
	if err := in.Databases.Create(context.Background(), in.Store, org, svc, databases.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestMultiDatabaseBindsExistingPostgres(t *testing.T) {
	ctx := context.Background()
	ms, org, p, env, in := setup(t)
	in.Databases.Isolator = &fakeIsolator{}
	pg := existingDB(t, in, org, p, "postgres")
	tpl := &Template{
		ID: "bindtpl", Name: "n", Icon: "i", Description: Text{EN: "e", ZH: "z"},
		Databases: []Database{{Name: "db", Kind: "postgres", EnvPrefix: "DATABASE", Bind: "existing", LinkTo: []string{"app"}}},
		Compose:   `services: {app: {image: a:1, ports: ["8080"], environment: {DATABASE_HOST: "${DATABASE_HOST}"}}}`,
	}
	choices := map[string]DatabaseChoice{"DATABASE": {Mode: "existing", ServiceID: pg.ID}}
	res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, false, choices)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Databases) != 0 || len(res.Bound) != 1 || res.Bound[0].ServiceID != pg.ID || res.Bound[0].EnvPrefix != "DATABASE" {
		t.Fatalf("databases = %+v bound = %+v", res.Databases, res.Bound)
	}
	// The bound database is never created by this install and must still exist, untouched.
	if svc, err := ms.Org(org).Service(ctx, pg.ID); err != nil || svc.Deleting {
		t.Fatalf("bound database affected: %+v %v", svc, err)
	}
	v := appVars(t, ms, org, env.ID, res.Services)
	pgVars, _, err := plainBox{}.Resolve(ctx, ms.Org(org), env.ID, pg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v["DATABASE_HOST"] == "" {
		t.Fatalf("app got no DATABASE_HOST: %v", v)
	}
	if v["DATABASE_PASSWORD"] == pgVars["POSTGRES_PASSWORD"] || v["DATABASE_USER"] == pgVars["POSTGRES_USER"] {
		t.Fatal("application received the bound database's own admin credentials")
	}
}

// failingEncrypter forces compose.Importer.Apply to fail inside Install's write transaction -
// standing in for any failure there, once a postgres bind's isolated database/role has already
// been provisioned outside the transaction (databases.PrepareLinkExistingPostgres runs before
// the transaction opens; see Install).
type failingEncrypter struct{}

func (failingEncrypter) EncryptVariable(context.Context, *core.Variable, []byte) error {
	return errors.New("injected transaction failure")
}

// A write transaction that fails after a postgres bind's isolated database/role was already
// provisioned must not leave it orphaned: Install rolls it back
// (databases.RollbackLinkExistingPostgres -> Isolator.Deprovision) once the transaction itself
// returns an error. Nothing is linked either, since the transaction never reaches that point.
//
// Before the two-phase split, Provision ran inside the same transaction as Apply, after it
// succeeded; a failure in Apply meant Provision was never even attempted, so there was nothing
// to roll back. This test fails against that code (iso.provisioned stays empty - the fix is
// what moves provisioning ahead of Apply in the first place).
func TestMultiDatabaseBindExistingPostgresRollsBackOnTxFailure(t *testing.T) {
	ctx := context.Background()
	ms, org, p, _, in := setup(t)
	iso := &fakeIsolator{}
	in.Databases.Isolator = iso
	pg := existingDB(t, in, org, p, "postgres")
	in.Importer.Secrets = failingEncrypter{}
	tpl := &Template{
		ID: "bindtpl", Name: "n", Icon: "i", Description: Text{EN: "e", ZH: "z"},
		Databases: []Database{{Name: "db", Kind: "postgres", EnvPrefix: "DATABASE", Bind: "existing", LinkTo: []string{"app"}}},
		Compose:   `services: {app: {image: a:1, ports: ["8080"], environment: {DATABASE_HOST: "${DATABASE_HOST}"}}}`,
	}
	choices := map[string]DatabaseChoice{"DATABASE": {Mode: "existing", ServiceID: pg.ID}}
	if _, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, false, choices); err == nil {
		t.Fatal("injected transaction failure was not surfaced")
	}
	if len(iso.provisioned) == 0 {
		t.Fatal("setup: nothing was provisioned before the transaction failed - test exercises nothing")
	}
	if len(iso.deprovisioned) != len(iso.provisioned) {
		t.Fatalf("provisioned %v, deprovisioned %v: the failed transaction's rollback did not undo everything prepared before it ran",
			iso.provisioned, iso.deprovisioned)
	}
	for i, prov := range iso.provisioned {
		if iso.deprovisioned[i] != prov {
			t.Fatalf("deprovisioned %v does not match provisioned %v", iso.deprovisioned, iso.provisioned)
		}
	}
	// Nothing was linked: the transaction never got past Apply, which failed first.
	if links, err := ms.Org(org).ServiceLinks(ctx, pg.ID); err != nil || len(links) != 0 {
		t.Fatalf("a link was recorded despite the failed transaction: %+v %v", links, err)
	}
}

func TestMultiDatabaseBindExistingRejectsWrongKind(t *testing.T) {
	ctx := context.Background()
	_, org, p, _, in := setup(t)
	in.Databases.Isolator = &fakeIsolator{}
	redis := existingDB(t, in, org, p, "redis")
	tpl := &Template{
		ID: "bindtpl", Name: "n", Icon: "i", Description: Text{EN: "e", ZH: "z"},
		Databases: []Database{{Name: "db", Kind: "postgres", EnvPrefix: "DATABASE", Bind: "existing", LinkTo: []string{"app"}}},
		Compose:   `services: {app: {image: a:1, ports: ["8080"], environment: {DATABASE_HOST: "${DATABASE_HOST}"}}}`,
	}
	choices := map[string]DatabaseChoice{"DATABASE": {Mode: "existing", ServiceID: redis.ID}}
	if _, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, true, choices); err == nil {
		t.Fatal("kind mismatch accepted")
	}
}

func TestMultiDatabaseBindExistingRejectsNonDatabase(t *testing.T) {
	ctx := context.Background()
	ms, org, p, _, in := setup(t)
	in.Databases.Isolator = &fakeIsolator{}
	notDB := &core.Service{ID: ids.NewService("a"), ProjectID: p.ID, Name: "web", Slug: "web2", Source: core.Source{Type: core.SourceImage, Image: "a:1"}}
	if err := ms.Org(org).CreateService(ctx, notDB); err != nil {
		t.Fatal(err)
	}
	tpl := &Template{
		ID: "bindtpl", Name: "n", Icon: "i", Description: Text{EN: "e", ZH: "z"},
		Databases: []Database{{Name: "db", Kind: "postgres", EnvPrefix: "DATABASE", Bind: "existing", LinkTo: []string{"app"}}},
		Compose:   `services: {app: {image: a:1, ports: ["8080"], environment: {DATABASE_HOST: "${DATABASE_HOST}"}}}`,
	}
	choices := map[string]DatabaseChoice{"DATABASE": {Mode: "existing", ServiceID: notDB.ID}}
	if _, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, true, choices); err == nil {
		t.Fatal("non-database target accepted")
	}
}

func TestMultiDatabaseBindExistingRejectsCrossProject(t *testing.T) {
	ctx := context.Background()
	ms, org, p, _, in := setup(t)
	in.Databases.Isolator = &fakeIsolator{}
	other := &core.Project{ID: ids.New(ids.Project), Slug: "other", Name: "other"}
	if _, err := ms.Org(org).CreateProject(ctx, other); err != nil {
		t.Fatal(err)
	}
	pg := existingDB(t, in, org, other, "postgres")
	tpl := &Template{
		ID: "bindtpl", Name: "n", Icon: "i", Description: Text{EN: "e", ZH: "z"},
		Databases: []Database{{Name: "db", Kind: "postgres", EnvPrefix: "DATABASE", Bind: "existing", LinkTo: []string{"app"}}},
		Compose:   `services: {app: {image: a:1, ports: ["8080"], environment: {DATABASE_HOST: "${DATABASE_HOST}"}}}`,
	}
	choices := map[string]DatabaseChoice{"DATABASE": {Mode: "existing", ServiceID: pg.ID}}
	if _, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, true, choices); err == nil {
		t.Fatal("cross-project bind accepted")
	}
}

func TestMultiDatabaseBindExistingRejectsCrossOrg(t *testing.T) {
	ctx := context.Background()
	_, org, p, _, in := setup(t)
	in.Databases.Isolator = &fakeIsolator{}
	// A different org entirely (its own store, like TestCrossOrgLinkIsNotFound in the databases
	// package): from org's own org-scoped store, its database simply does not exist.
	_, otherOrg, otherProject, _, otherIn := setup(t)
	pg := existingDB(t, otherIn, otherOrg, otherProject, "postgres")
	tpl := &Template{
		ID: "bindtpl", Name: "n", Icon: "i", Description: Text{EN: "e", ZH: "z"},
		Databases: []Database{{Name: "db", Kind: "postgres", EnvPrefix: "DATABASE", Bind: "existing", LinkTo: []string{"app"}}},
		Compose:   `services: {app: {image: a:1, ports: ["8080"], environment: {DATABASE_HOST: "${DATABASE_HOST}"}}}`,
	}
	choices := map[string]DatabaseChoice{"DATABASE": {Mode: "existing", ServiceID: pg.ID}}
	if _, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, true, choices); err == nil {
		t.Fatal("cross-org bind accepted")
	}
}

func TestMultiDatabaseEitherBindChoosesCaller(t *testing.T) {
	ctx := context.Background()
	ms, org, p, env, in := setup(t)
	in.Databases.Isolator = &fakeIsolator{}
	pg := existingDB(t, in, org, p, "postgres")
	tpl := &Template{
		ID: "eithertpl", Name: "n", Icon: "i", Description: Text{EN: "e", ZH: "z"},
		Databases: []Database{{Name: "db", Kind: "postgres", EnvPrefix: "DATABASE", Bind: "either", LinkTo: []string{"app"}}},
		Compose:   `services: {app: {image: a:1, ports: ["8080"], environment: {DATABASE_HOST: "${DATABASE_HOST}"}}}`,
	}
	// No choice at all: defaults to "new", exactly like a template that always says "new".
	resNew, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, true, nil)
	if err != nil {
		t.Fatalf("either without a choice: %v", err)
	}
	if len(resNew.Planned) == 0 {
		t.Fatal("dry run planned nothing")
	}
	choices := map[string]DatabaseChoice{"DATABASE": {Mode: "existing", ServiceID: pg.ID}}
	res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, false, choices)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Bound) != 1 || res.Bound[0].ServiceID != pg.ID {
		t.Fatalf("either did not bind the chosen existing database: %+v", res.Bound)
	}
	v := appVars(t, ms, org, env.ID, res.Services)
	if v["DATABASE_HOST"] == "" {
		t.Fatal("bound app got no host")
	}
}

func TestMultiDatabaseBindsExistingLibSQL(t *testing.T) {
	ctx := context.Background()
	ms, org, p, env, in := setup(t)
	db := existingDB(t, in, org, p, "libsql")
	tpl := &Template{
		ID: "libsqltpl", Name: "n", Icon: "i", Description: Text{EN: "e", ZH: "z"},
		Databases: []Database{{Name: "db", Kind: "libsql", EnvPrefix: "SLUICE_DB", Bind: "either", LinkTo: []string{"app"}}},
		Compose:   `services: {app: {image: a:1, ports: ["8080"]}}`,
	}
	res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, false, map[string]DatabaseChoice{"SLUICE_DB": {Mode: "existing", ServiceID: db.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Databases) != 0 || len(res.Bound) != 1 || res.Bound[0].ServiceID != db.ID {
		t.Fatalf("databases = %+v bound = %+v", res.Databases, res.Bound)
	}
	v := appVars(t, ms, org, env.ID, res.Services)
	if v["LIBSQL_URL"] == "" || v["LIBSQL_AUTH_TOKEN"] == "" || v["SLUICE_DB_URL"] != v["LIBSQL_URL"] {
		t.Fatal("bound app did not get LIBSQL_URL and LIBSQL_AUTH_TOKEN")
	}
}

func TestTemplatePostgresPoolMode(t *testing.T) {
	for _, mode := range []string{"new", "existing"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			ms, org, project, _, in := setup(t)
			in.Databases.Isolator = &fakeIsolator{}
			tpl := &Template{ID: "session-app", Databases: []Database{{Name: "pg", Kind: "postgres", PoolMode: "session", EnvPrefix: "DATABASE", Bind: "either", LinkTo: []string{"app"}}}, Compose: "services:\n  app:\n    image: app:1\n    ports: [8080]\n    environment:\n      DATABASE_URL: ${DATABASE_URL}\n"}
			choice := DatabaseChoice{Mode: mode}
			if mode == "existing" {
				pg := existingDB(t, in, org, project, "postgres")
				choice.ServiceID = pg.ID
				if _, err := in.Install(ctx, org, project.ID, "usr_x", tpl, nil, false, map[string]DatabaseChoice{"DATABASE": choice}); err == nil {
					t.Fatal("accepted transaction pool for session application")
				}
				pg.Source.DatabasePoolMode = "session"
				if err := ms.Org(org).UpdateService(ctx, pg); err != nil {
					t.Fatal(err)
				}
			}
			res, err := in.Install(ctx, org, project.ID, "usr_x", tpl, nil, false, map[string]DatabaseChoice{"DATABASE": choice})
			if err != nil {
				t.Fatal(err)
			}
			if mode == "new" && res.Database.Source.DatabasePoolMode != "session" {
				t.Fatal("new database lost session pooling")
			}
		})
	}
}

func TestExistingPostgresPassesTemplatePoolRequirement(t *testing.T) {
	for _, tt := range []struct{ name, saved, required string }{
		{"session requirement", "session", "session"},
		{"transaction requirement with default setting", "", "transaction"},
		{"explicit transaction requirement", "transaction", "transaction"},
		{"no requirement with session setting", "session", ""},
		{"no requirement with transaction setting", "transaction", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			ms, org, project, _, in := setup(t)
			iso := &fakeIsolator{}
			in.Databases.Isolator = iso
			pg := existingDB(t, in, org, project, "postgres")
			pg.Source.DatabasePoolMode = tt.saved
			if err := ms.Org(org).UpdateService(ctx, pg); err != nil {
				t.Fatal(err)
			}
			tpl := &Template{ID: "pool-app", Databases: []Database{{Name: "pg", Kind: "postgres", PoolMode: tt.required, EnvPrefix: "DATABASE", Bind: "existing", LinkTo: []string{"app"}}}, Compose: "services: {app: {image: app:1, ports: [8080]}}"}
			if _, err := in.Install(ctx, org, project.ID, "usr_x", tpl, nil, false, map[string]DatabaseChoice{"DATABASE": {ServiceID: pg.ID}}); err != nil {
				t.Fatal(err)
			}
			if len(iso.requiredModes) == 0 {
				t.Fatal("existing binding was not provisioned")
			}
			for _, mode := range iso.requiredModes {
				if mode != tt.required {
					t.Fatalf("provision requirement = %q, want %q", mode, tt.required)
				}
			}
		})
	}
}

// Real provisioning checks must not visit a dormant preview scope in a production-only project.
type productionBindingAgents struct{ environments []string }

func (a *productionBindingAgents) Send(_ context.Context, _ string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	a.environments = append(a.environments, msg.GetDatabaseControl().GetEnvironmentId())
	return &agentpb.CommandResult{Ok: true}, nil
}

func TestInstallExistingPostgresWithoutPreviewInstance(t *testing.T) {
	ctx := context.Background()
	ms, org, project, env, in := setup(t)
	pg := existingDB(t, in, org, project, "postgres")
	pg.Source.DatabasePoolMode = "session"
	if err := ms.Org(org).UpdateService(ctx, pg); err != nil {
		t.Fatal(err)
	}
	agents := &productionBindingAgents{}
	in.Databases.Isolator = &databases.ControlIsolator{Store: ms, Agents: agents}
	if err := ms.Org(org).CreateInstance(ctx, &core.Instance{ID: "primary", ServiceID: pg.ID, EnvironmentID: env.ID, NodeID: "node", ContainerID: "container", State: core.InstanceHealthy, Weight: 100}); err != nil {
		t.Fatal(err)
	}
	tpl := &Template{ID: "sluice", Databases: []Database{{Name: "pg", Kind: "postgres", EnvPrefix: "DATABASE", Bind: "existing", LinkTo: []string{"app"}}}, Compose: `services: {app: {image: app:1, ports: [8080]}}`}
	res, err := in.Install(ctx, org, project.ID, "usr_x", tpl, nil, false, map[string]DatabaseChoice{"DATABASE": {Mode: "existing", ServiceID: pg.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Services) != 1 || len(agents.environments) != 1 || agents.environments[0] != env.ID {
		t.Fatalf("services=%d environments=%v", len(res.Services), agents.environments)
	}
	v := appVars(t, ms, org, env.ID, res.Services)
	if !strings.HasPrefix(v["DATABASE_USER"], "t_sluice_") || v["DATABASE_PASSWORD"] == "" || v["DATABASE_NAME"] != v["DATABASE_USER"] {
		t.Fatal("missing isolated application credentials")
	}
	links, err := ms.Org(org).ServiceLinks(ctx, pg.ID)
	if err != nil || len(links) != 1 || links[0].IsolatedDB != v["DATABASE_NAME"] {
		t.Fatalf("isolated link not saved: %v", err)
	}
}

// The node runs CREATE DATABASE to its end even when the panel stops waiting for the answer.
type ctxIsolator struct {
	mu      sync.Mutex
	bad     string
	started func() // called once a database is being created
	created []string
	dropped []string
	wg      sync.WaitGroup
}

func (f *ctxIsolator) Provision(ctx context.Context, db *core.Service, env, name, _, _ string) error {
	if db.ID == f.bad {
		time.Sleep(20 * time.Millisecond)
		return errors.New("second database refused")
	}
	if f.started != nil {
		f.started()
	}
	done := make(chan struct{})
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		time.Sleep(60 * time.Millisecond)
		f.mu.Lock()
		f.created = append(f.created, env+"/"+name)
		f.mu.Unlock()
		close(done)
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return nil
	}
}

func (f *ctxIsolator) Deprovision(ctx context.Context, _ *core.Service, env, name string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropped = append(f.dropped, env+"/"+name)
	return nil
}

func TestFailedBindLeavesNoOrphanedDatabase(t *testing.T) {
	tpl := &Template{
		ID: "bindtpl", Name: "n", Icon: "i", Description: Text{EN: "e", ZH: "z"},
		Databases: []Database{
			{Name: "db", Kind: "postgres", EnvPrefix: "DATABASE", Bind: "existing", LinkTo: []string{"app"}},
			{Name: "db2", Kind: "postgres", EnvPrefix: "OTHER", Bind: "existing", LinkTo: []string{"app"}},
		},
		Compose: `services: {app: {image: a:1, ports: ["8080"], environment: {DATABASE_HOST: "${DATABASE_HOST}", OTHER_HOST: "${OTHER_HOST}"}}}`,
	}
	for _, tc := range []struct {
		name      string
		refuse    bool // the second instance refuses
		cancelled bool // the browser disconnects while the first database is being created
	}{
		{name: "another bind fails", refuse: true},
		{name: "request cancelled", cancelled: true},
		{name: "request cancelled and another bind fails", refuse: true, cancelled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, org, p, _, in := setup(t)
			first, second := existingDB(t, in, org, p, "postgres"), existingDB(t, in, org, p, "postgres")
			iso := &ctxIsolator{}
			if tc.refuse {
				iso.bad = second.ID
			}
			if tc.cancelled {
				iso.started = cancel
			}
			in.Databases.Isolator = iso
			// The in-memory store ignores a cancelled context; a real transaction does not start.
			in.Store = ctxTxStore{in.Store}
			_, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, false, map[string]DatabaseChoice{
				"DATABASE": {Mode: "existing", ServiceID: first.ID}, "OTHER": {Mode: "existing", ServiceID: second.ID}})
			if err == nil {
				t.Fatal("the install succeeded")
			}
			iso.wg.Wait()
			if len(iso.created) == 0 {
				t.Fatal("setup: no database was created")
			}
			for _, c := range iso.created {
				if !slices.Contains(iso.dropped, c) {
					t.Errorf("database and role %s left on the instance (dropped %v)", c, iso.dropped)
				}
			}
		})
	}
}

type ctxTxStore struct{ store.Store }

func (s ctxTxStore) Tx(ctx context.Context, fn func(store.Store) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.Tx(ctx, fn)
}
