package templates

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/compose"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// fakeFetcher serves a minimal app instead of GitHub and records what it was asked for.
type fakeFetcher struct {
	calls int
	err   error
	files map[string]string
}

func (f *fakeFetcher) Fetch(_ context.Context, orgID, repo, branch, subdir string) (*Snapshot, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	files := f.files
	if files == nil {
		files = map[string]string{
			"package.json":  `{"name":"fixture","scripts":{"build":"vite build"}}`,
			"berth.json":    `{"worker":{"framework":"tanstack-start","build":["bun","run","build"],"entry":"dist/server/server.js","assets":"dist/client"},"predeploy":["bun","run","db:migrate"]}`,
			"bun.lock":      "{}",
			"src/server.ts": "export default {}",
		}
	}
	return &Snapshot{Commit: strings.Repeat("a", 40), Files: files}, nil
}

func gitFixture() *Template {
	return &Template{ID: "fixture", Kind: "git", Repo: "https://example.com/fixture.git", Branch: "main", WorkerDatabase: "libsql", Database: &Database{Name: "app-db", Kind: "libsql", LinkTo: []string{"worker"}}, Variables: []Variable{{Key: "SECRET", Generate: "secret"}, {Key: "INPUT", Required: true}}}
}

// fakeD2 creates the hidden database service the real capability would, inside the caller's
// transaction, and records which services it was asked to bind.
type fakeD2 struct {
	attached []string
	err      error
}

func (f *fakeD2) Attach(ctx context.Context, st store.Store, orgID, projectID, serviceID, by string) (string, error) {
	f.attached = append(f.attached, serviceID)
	if f.err != nil {
		return "", f.err
	}
	db := &core.Service{ID: ids.New(ids.Service), ProjectID: projectID, Name: "D2", Slug: "d2", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"}}
	db.Defaults()
	if err := st.Org(orgID).CreateService(ctx, db); err != nil {
		return "", err
	}
	return db.ID, nil
}

func gitSetup(t *testing.T) (store.Store, string, *core.Project, *core.Environment, *Installer) {
	t.Helper()
	db, err := sqlite.Open(testDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	u := &core.User{Email: "template@example.com", Name: "Template"}
	if err = db.System().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	org := &core.Org{Name: "Templates", Slug: "templates"}
	if err = db.System().CreateOrg(ctx, org, u.ID, &core.OrgKey{WrappedDEK: []byte("test-key"), KEKVersion: 1}); err != nil {
		t.Fatal(err)
	}
	p := &core.Project{Name: "App", Slug: "app"}
	prod, err := db.Org(org.ID).CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	in := &Installer{Store: db, Importer: &compose.Importer{Secrets: plainBox{}, Validate: validate}, Databases: &databases.Manager{Store: db, Secrets: plainBox{}}, D2: &fakeD2{}, Fetcher: &fakeFetcher{}}
	return db, org.ID, p, prod, in
}
func TestGitCatalogValidation(t *testing.T) {
	good := "id: fixture\nkind: git\nrepo: https://example.com/repo.git\nbranch: main\nworker_database: none\n"
	cases := []struct{ name, body string }{
		{"multiple documents", good + "---\nid: hidden\n"},
		{"unknown kind", strings.Replace(good, "kind: git", "kind: other", 1)},
		{"credentials", strings.Replace(good, "https://example.com", "https://user:secret@example.com", 1)},
		{"branch traversal", strings.Replace(good, "branch: main", "branch: ../head", 1)},
		{"branch lock", strings.Replace(good, "branch: main", "branch: a.lock/b", 1)},
		{"absolute subdir", good + "subdir: /app\n"},
		{"traversal subdir", good + "subdir: ../app\n"},
		{"mixed compose", good + "compose: services\n"},
		{"unknown field", good + "reop: typo\n"},
		{"unknown database", strings.Replace(good, "worker_database: none", "worker_database: sqlite", 1)},
		{"wrong linked database", good + "database: {name: db, kind: postgres, link_to: [worker]}\n"},
		{"D2 needs libsql worker", good + "database: {name: d2, kind: libsql, link_to: [worker]}\n"},
		{"D2 reserves LIBSQL variables", strings.Replace(good, "none", "libsql", 1) + "database: {name: d2, kind: libsql, link_to: [worker]}\nvariables: [{key: LIBSQL_URL}]\n"},
		{"duplicate variables", good + "variables: [{key: TOKEN}, {key: TOKEN}]\n"},
		{"reserved variables", good + "variables: [{key: BERTH_TOKEN}]\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(tc.body)}}); err == nil {
				t.Fatal("invalid catalog accepted")
			}
		})
	}
	all, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(good)}})
	if err != nil || len(all) != 1 || len(all[0].Services) != 1 {
		t.Fatalf("valid Git fixture: %+v %v", all, err)
	}
	if _, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(good + "variables: [{key: discovery.type}, {key: my-key}]\n")}}); err != nil {
		t.Fatalf("dotted variable names are valid: %v", err)
	}
	if _, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(good + "variables:\n  - {key: PW, generate: password_symbols}\n  - {key: KEY, generate: base64}\n  - {key: PW_HASH, generate: bcrypt, from: PW}\n")}}); err != nil {
		t.Fatalf("git templates must accept password_symbols, base64, and bcrypt generators: %v", err)
	}
}
func TestGitInstallIsolationAndQueueOrder(t *testing.T) {
	ctx := context.Background()
	st, org, p, prod, in := gitSetup(t)
	d2 := in.D2.(*fakeD2)
	var queued []string
	var deployRevision string
	in.Queue = func(ctx context.Context, os store.OrgStore, s *core.Service, e *core.Environment) (*core.Deployment, error) {
		// Queue must observe the committed document and variables through the outer store.
		if _, err := st.Org(org).WorkerDocument(ctx, p.ID); err != nil {
			t.Fatalf("queued before commit: %v", err)
		}
		vars, err := st.Org(org).Variables(ctx, e.ID)
		if err != nil || len(vars) == 0 {
			t.Fatal("production variables absent")
		}
		if e.Kind != core.EnvProduction {
			t.Fatalf("queued to %s, want production", e.Kind)
		}
		if s.Slug == "worker" {
			doc, _ := st.Org(org).WorkerDocument(ctx, p.ID)
			deployRevision = doc.Revision
		}
		queued = append(queued, s.Slug)
		return &core.Deployment{ID: "dep-" + s.Slug, ServiceID: s.ID, EnvironmentID: e.ID}, nil
	}
	res, err := in.Install(ctx, org, p.ID, "", gitFixture(), map[string]string{"INPUT": "production input"}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(queued, ",") != "d2,worker" || res.Deployment == nil || res.Preview != nil || res.Environment == nil || res.Environment.ID != prod.ID || res.Commit != strings.Repeat("a", 40) {
		t.Fatalf("queue/result: %v %+v", queued, res)
	}
	if res.Database != nil || !res.D2 {
		t.Fatalf("D2 result: database %+v d2 %v", res.Database, res.D2)
	}
	doc, err := st.Org(org).WorkerDocument(ctx, p.ID)
	if err != nil || doc.Mode != store.WorkerModeApp || doc.ServiceID != res.Services[0].ID || len(doc.Files) != 4 || len(doc.Dependencies) != 0 || doc.Revision != deployRevision {
		t.Fatalf("document: %+v %v", doc, err)
	}
	if envs, _ := st.Org(org).Environments(ctx, p.ID); len(envs) != 1 {
		t.Fatalf("install created %d environments, want production only", len(envs))
	}
	if len(d2.attached) != 1 || d2.attached[0] != res.Services[0].ID {
		t.Fatalf("D2 attached to %v, want the worker once", d2.attached)
	}
	services, _ := st.Org(org).Services(ctx, p.ID)
	if len(services) != 2 {
		t.Fatalf("services %d, want the worker and the D2 service only", len(services))
	}
	svc := res.Services[0]
	if svc.Source.Type != core.SourceWorker || svc.Source.RepoURL != "" || svc.Stateful || len(svc.Volumes) != 0 || svc.Resources.MemoryMB != 512 {
		t.Fatalf("service: %+v", svc)
	}
	vals := func(env string) map[string]string {
		t.Helper()
		v, err := st.Org(org).Variables(ctx, env)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, x := range v {
			if x.ServiceID == svc.ID {
				out[x.Key] = string(x.Ciphertext)
			}
		}
		return out
	}
	if a := vals(prod.ID); a["INPUT"] != "production input" || len(a["SECRET"]) != 64 {
		t.Fatalf("production inputs not stored")
	}
	if _, err = in.Install(ctx, org, p.ID, "", gitFixture(), map[string]string{"INPUT": "x"}, false, nil); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("duplicate Worker: %v", err)
	}
	if len(d2.attached) != 1 {
		t.Fatalf("duplicate install reached D2: %v", d2.attached)
	}
}

func TestGitD2MissingCapability(t *testing.T) {
	ctx := context.Background()
	st, org, p, _, in := gitSetup(t)
	in.D2 = nil
	for _, dry := range []bool{true, false} {
		if _, err := in.Install(ctx, org, p.ID, "", gitFixture(), map[string]string{"INPUT": "x"}, dry, nil); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("dry=%v: %v", dry, err)
		}
	}
	services, _ := st.Org(org).Services(ctx, p.ID)
	if _, err := st.Org(org).WorkerDocument(ctx, p.ID); len(services) != 0 || !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing D2 wrote state: %d services, %v", len(services), err)
	}
}

func TestGitWithoutDatabaseNeedsNoD2(t *testing.T) {
	ctx := context.Background()
	_, org, p, _, in := gitSetup(t)
	in.D2 = nil
	tpl := gitFixture()
	tpl.Database = nil
	tpl.WorkerDatabase = "none"
	tpl.Variables = nil
	res, err := in.Install(ctx, org, p.ID, "", tpl, nil, false, nil)
	if err != nil || res.D2 || res.Database != nil || len(res.Services) != 1 {
		t.Fatalf("Worker without D2: %+v %v", res, err)
	}
}

type failingBox struct{ plainBox }

func (failingBox) EncryptVariable(context.Context, *core.Variable, []byte) error {
	return errors.New("encryption unavailable")
}
func TestGitInstallAtomicity(t *testing.T) {
	ctx := context.Background()
	st, org, p, _, in := gitSetup(t)
	in.Importer.Secrets = failingBox{}
	if _, err := in.Install(ctx, org, p.ID, "", gitFixture(), map[string]string{"INPUT": "x"}, false, nil); err == nil {
		t.Fatal("expected encryption failure")
	}
	services, _ := st.Org(org).Services(ctx, p.ID)
	envs, _ := st.Org(org).Environments(ctx, p.ID)
	if len(services) != 0 || len(envs) != 1 {
		t.Fatalf("partial install: services %d envs %d", len(services), len(envs))
	}
	if _, err := st.Org(org).WorkerDocument(ctx, p.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("document survived rollback: %v", err)
	}
	if len(in.D2.(*fakeD2).attached) != 0 {
		t.Fatal("D2 attached before variables were written")
	}
}
func TestGitInstallQuotaAndDryRun(t *testing.T) {
	for _, kind := range []string{"services", "preview", "dry"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			st, org, p, _, in := gitSetup(t)
			called := false
			if kind == "services" {
				in.Quota = func(_ context.Context, _ store.OrgStore, s ...*core.Service) error {
					called = true
					if len(s) != 1 {
						t.Fatalf("quota saw %d services, want the Worker only", len(s))
					}
					return errors.New("quota")
				}
			}
			if kind == "preview" {
				in.VariableEnvironment = "preview"
				in.PreviewQuota = func(context.Context, store.OrgStore) error { called = true; return errors.New("quota") }
			}
			res, err := in.Install(ctx, org, p.ID, "", gitFixture(), map[string]string{"INPUT": "x"}, kind == "dry", nil)
			if kind == "dry" {
				if err != nil || len(res.Planned) != 1 || !res.D2 || res.Database != nil {
					t.Fatalf("dry run: %+v %v", res, err)
				}
				if len(in.D2.(*fakeD2).attached) != 0 || in.Fetcher.(*fakeFetcher).calls != 0 {
					t.Fatal("dry run attached D2 or fetched the template")
				}
			} else if err == nil || !called {
				t.Fatal("quota bypass")
			}
			services, _ := st.Org(org).Services(ctx, p.ID)
			envs, _ := st.Org(org).Environments(ctx, p.ID)
			if len(services) != 0 || len(envs) != 1 {
				t.Fatal("preflight wrote state")
			}
		})
	}
}
func TestGitQueueFailureLeavesReviewableInstall(t *testing.T) {
	ctx := context.Background()
	_, org, p, _, in := gitSetup(t)
	calls := 0
	in.Queue = func(context.Context, store.OrgStore, *core.Service, *core.Environment) (*core.Deployment, error) {
		calls++
		return nil, errors.New("secret internal error")
	}
	res, err := in.Install(ctx, org, p.ID, "", gitFixture(), map[string]string{"INPUT": "x"}, false, nil)
	if err != nil || calls != 1 || res.Deployment != nil || len(res.Services) != 1 || len(res.Warnings) != 1 || strings.Contains(res.Warnings[0].Message, "secret") {
		t.Fatalf("queue failure: %+v %v", res, err)
	}
}

func TestGitD2FailureRollsBackWorkerAndVariables(t *testing.T) {
	ctx := context.Background()
	st, org, p, prod, in := gitSetup(t)
	in.D2.(*fakeD2).err = errors.New("d2 unavailable")
	if _, err := in.Install(ctx, org, p.ID, "", gitFixture(), map[string]string{"INPUT": "x"}, false, nil); err == nil {
		t.Fatal("expected D2 attach failure")
	}
	services, _ := st.Org(org).Services(ctx, p.ID)
	envs, _ := st.Org(org).Environments(ctx, p.ID)
	vars, _ := st.Org(org).Variables(ctx, prod.ID)
	if len(services) != 0 || len(envs) != 1 || len(vars) != 0 {
		t.Fatalf("partial install: %d services %d envs %d vars", len(services), len(envs), len(vars))
	}
	if _, err := st.Org(org).WorkerDocument(ctx, p.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("document survived rollback: %v", err)
	}
}

func TestGitExplicitPreviewInputsAndPreviewReuse(t *testing.T) {
	ctx := context.Background()
	st, org, p, prod, in := gitSetup(t)
	preview := &core.Environment{ProjectID: p.ID, Name: "preview", Kind: core.EnvPreview, Status: core.EnvActive}
	if err := st.Org(org).CreateEnvironment(ctx, preview); err != nil {
		t.Fatal(err)
	}
	in.PreviewQuota = func(context.Context, store.OrgStore) error {
		t.Fatal("reused preview must not consume quota")
		return nil
	}
	var target string
	in.Queue = func(_ context.Context, _ store.OrgStore, s *core.Service, e *core.Environment) (*core.Deployment, error) {
		target = e.ID
		return &core.Deployment{ServiceID: s.ID, EnvironmentID: e.ID}, nil
	}
	in.VariableEnvironment = "preview"
	res, err := in.Install(ctx, org, p.ID, "", gitFixture(), map[string]string{"INPUT": "preview only", "SECRET": "explicit preview secret"}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Preview == nil || res.Preview.ID != preview.ID || target != preview.ID {
		t.Fatal("preview not reused")
	}
	for _, e := range []*core.Environment{prod, preview} {
		vars, err := st.Org(org).Variables(ctx, e.ID)
		if err != nil {
			t.Fatal(err)
		}
		values := map[string]string{}
		for _, v := range vars {
			if v.ServiceID == res.Services[0].ID {
				values[v.Key] = string(v.Ciphertext)
			}
		}
		if e.ID == preview.ID {
			if values["INPUT"] != "preview only" || values["SECRET"] != "explicit preview secret" {
				t.Fatal("preview input not stored")
			}
		} else if values["INPUT"] != "" || len(values["SECRET"]) != 64 {
			t.Fatal("preview values leaked to production")
		}
	}
}

func TestGitFetchFailureLeavesNothing(t *testing.T) {
	cases := map[string]*fakeFetcher{
		"unreachable":   {err: &FetchError{"could not reach GitHub"}},
		"no berth.json": {files: map[string]string{"package.json": "{}"}},
		"binary":        {files: map[string]string{"package.json": "{}", "berth.json": "{}", "logo.png": "\x89PNG\x00"}},
	}
	for name, f := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			st, org, p, _, in := gitSetup(t)
			in.Fetcher = f
			_, err := in.Install(ctx, org, p.ID, "", gitFixture(), map[string]string{"INPUT": "x"}, false, nil)
			if _, ok := errors.AsType[*FetchError](err); !ok {
				t.Fatalf("want a FetchError, got %v", err)
			}
			services, _ := st.Org(org).Services(ctx, p.ID)
			envs, _ := st.Org(org).Environments(ctx, p.ID)
			if _, err := st.Org(org).WorkerDocument(ctx, p.ID); len(services) != 0 || len(envs) != 1 || !errors.Is(err, core.ErrNotFound) || len(in.D2.(*fakeD2).attached) != 0 {
				t.Fatalf("fetch failure wrote state: %d services, %d envs, %v", len(services), len(envs), err)
			}
		})
	}
}
