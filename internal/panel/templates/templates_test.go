package templates

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/compose"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

// plainBox "encrypts" by copying; enough to check what is stored where.
type plainBox struct{}

func (plainBox) EncryptVariable(_ context.Context, v *core.Variable, value []byte) error {
	v.Ciphertext, v.Nonce, v.Last4 = append([]byte(nil), value...), []byte("n"), "last"
	return nil
}

func (plainBox) EncryptServiceFile(_ context.Context, f *core.ServiceFile, content []byte) error {
	f.Ciphertext, f.Nonce, f.Size = append([]byte(nil), content...), []byte("n"), len(content)
	return nil
}

func (plainBox) Resolve(ctx context.Context, os store.OrgStore, envID, serviceID string) (map[string]string, []string, error) {
	vars, err := os.Variables(ctx, envID)
	if err != nil {
		return nil, nil, err
	}
	out := map[string]string{}
	for _, v := range vars {
		if v.ServiceID == "" || v.ServiceID == serviceID {
			out[v.Key] = string(v.Ciphertext)
		}
	}
	return out, nil, nil
}

// SealOrgSecret "seals" by copying, tagged with the AAD parts so a mix-up shows.
func (plainBox) SealOrgSecret(_ context.Context, orgID, purpose, id string, value []byte) ([]byte, []byte, error) {
	return append([]byte(nil), value...), []byte(orgID + "|" + purpose + "|" + id), nil
}

func (plainBox) OpenOrgSecret(_ context.Context, orgID, purpose, id string, ct, nonce []byte) ([]byte, error) {
	if string(nonce) != orgID+"|"+purpose+"|"+id {
		return nil, errors.New("org secret: wrong org, purpose or id")
	}
	return append([]byte(nil), ct...), nil
}

var pinned = regexp.MustCompile(`^[a-z0-9./:-]+(:[A-Za-z0-9_.-]+|@sha256:[a-f0-9]{64})$`)

// validate is a stand-in for the API's normalizeService (the API tests run the real one).
func validate(s *core.Service) error {
	if s.Source.Type == core.SourceImage && (!pinned.MatchString(s.Source.Image) || strings.HasSuffix(s.Source.Image, ":latest")) {
		return errors.New("image not pinned: " + s.Source.Image)
	}
	// The real normalizeService accepts port 0 (a background service), so templates may too.
	if s.Port < 0 {
		return errors.New("negative port")
	}
	return nil
}

func setup(t *testing.T) (*memstore.Store, string, *core.Project, *core.Environment, *Installer) {
	t.Helper()
	ms := memstore.New()
	ctx := context.Background()
	u := &core.User{Email: "a@example.com", Name: "a"}
	if err := ms.System().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	o := &core.Org{ID: "org_a", Slug: "a", Name: "a"}
	if err := ms.System().CreateOrg(ctx, o, u.ID, &core.OrgKey{}); err != nil {
		t.Fatal(err)
	}
	p := &core.Project{ID: "prj_p", Slug: "p", Name: "p"}
	env, err := ms.Org(o.ID).CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	in := &Installer{Store: ms, Fetcher: &fakeFetcher{}, Importer: &compose.Importer{Secrets: plainBox{}, Validate: validate},
		Databases: &databases.Manager{Store: ms, Secrets: plainBox{}}, D2: &fakeD2{}}
	return ms, o.ID, p, env, in
}

func TestCatalog(t *testing.T) {
	all := All()
	if len(all) != 10 {
		t.Fatalf("catalog has %d templates", len(all))
	}
	for _, tpl := range all {
		if tpl.Name == "" || tpl.Description.EN == "" || tpl.Description.ZH == "" || tpl.Icon == "" || tpl.Category == "" || len(tpl.Services) == 0 {
			t.Errorf("%s: incomplete metadata", tpl.ID)
		}
		for _, v := range tpl.Variables {
			if v.Description.EN == "" || v.Description.ZH == "" {
				t.Errorf("%s: variable %s has no description", tpl.ID, v.Key)
			}
		}
	}
}

// TestEveryTemplateImports dry-runs and then installs every template.
func TestEveryTemplateImports(t *testing.T) {
	ctx := context.Background()
	for _, tpl := range All() {
		t.Run(tpl.ID, func(t *testing.T) {
			ms, org, p, env, in := setup(t)
			given := map[string]string{}
			for _, v := range tpl.Variables {
				if v.Required {
					given[v.Key] = "https://example.com"
					if v.Default != nil {
						given[v.Key] = *v.Default
					}
				}
			}
			dry, err := in.Install(ctx, org, p.ID, "usr_x", &tpl, given, true, nil)
			if err != nil {
				t.Fatalf("dry run: %v", err)
			}
			if len(dry.Planned) != len(tpl.Services) || len(dry.Services) != 0 {
				t.Fatalf("dry run planned %d services", len(dry.Planned))
			}
			for _, w := range dry.Warnings {
				t.Logf("warning: %+v", w)
			}
			if svcs, _ := ms.Org(org).Services(ctx, p.ID); len(svcs) != 0 {
				t.Fatal("dry run created services")
			}
			res, err := in.Install(ctx, org, p.ID, "usr_x", &tpl, given, false, nil)
			if err != nil {
				t.Fatalf("install: %v", err)
			}
			if len(res.Services) != len(tpl.Services) {
				t.Fatalf("created %d services", len(res.Services))
			}
			vars, _ := ms.Org(org).Variables(ctx, env.ID)
			if tpl.Kind == "git" && tpl.Database != nil {
				if res.Database != nil || !res.D2 {
					t.Fatalf("D2 template reported database %+v", res.Database)
				}
			}
			if tpl.Database != nil && tpl.Kind != "git" {
				if res.Database == nil || res.Database.ID == "" || !res.Database.Stateful || res.Database.Public {
					t.Fatalf("database = %+v", res.Database)
				}
				links, _ := ms.Org(org).ServiceLinks(ctx, res.Database.ID)
				if len(links) != len(tpl.Database.LinkTo) {
					t.Fatalf("links = %d", len(links))
				}
				k, _ := databases.Lookup(tpl.Database.Kind)
				// The app's own connection settings use the same password as the database.
				var dbPass, url string
				for _, v := range vars {
					if v.ServiceID == res.Database.ID && strings.HasSuffix(v.Key, "PASSWORD") && v.Key != "MYSQL_ROOT_PASSWORD" {
						dbPass = string(v.Ciphertext)
					}
					if v.ServiceID == links[0].ServiceID && v.Key == k.URLKey {
						url = string(v.Ciphertext)
					}
				}
				if len(dbPass) != 32 || !strings.Contains(url, dbPass) || !strings.Contains(url, "@"+core.ServiceHostname(res.Database.ID, env.ID)+":") {
					t.Fatalf("db password %q, url %q", dbPass, url)
				}
				found := false
				for _, v := range vars {
					if v.ServiceID == links[0].ServiceID && v.Key != k.URLKey && strings.Contains(string(v.Ciphertext), dbPass) {
						found = true
					}
				}
				// Redis apps need only the linked REDIS_URL.
				if !found && tpl.Database.Kind != "redis" {
					t.Error("no app variable carries the database password")
				}
			}
			for _, v := range tpl.Variables {
				if v.Generate == "" {
					continue
				}
				ok := false
				for _, x := range vars {
					if x.Key == v.Key || strings.Contains(x.Key, v.Key) || len(x.Ciphertext) >= 24 {
						ok = true
					}
				}
				if !ok {
					t.Errorf("generated %s not stored", v.Key)
				}
			}
			// A second install conflicts on names instead of duplicating.
			want := core.ErrInvalid
			if tpl.Kind == "git" {
				want = core.ErrConflict
			}
			if _, err := in.Install(ctx, org, p.ID, "usr_x", &tpl, given, false, nil); !errors.Is(err, want) {
				t.Fatalf("second install: %v", err)
			}
		})
	}
}

func TestResolve(t *testing.T) {
	tpl := &Template{Variables: []Variable{{Key: "SITE_URL", Required: true}}}
	if _, err := tpl.Resolve(nil); err == nil || !strings.Contains(err.Error(), "SITE_URL is required") {
		t.Fatalf("required: %v", err)
	}
	if _, err := tpl.Resolve(map[string]string{"SITE_URL": "https://x", "NOPE": "1"}); err == nil {
		t.Fatal("unknown variable accepted")
	}
	timezone := "UTC"
	generated := &Template{Variables: []Variable{{Key: "KEY", Generate: "secret"}, {Key: "TIMEZONE", Default: &timezone}}}
	a, err := generated.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := generated.Resolve(nil)
	if len(a["KEY"]) != 64 || a["KEY"] == b["KEY"] || a["TIMEZONE"] != "UTC" {
		t.Fatalf("resolved = %v", a)
	}
	c, _ := generated.Resolve(map[string]string{"KEY": "mine"})
	if c["KEY"] != "mine" {
		t.Fatal("given value must win over generation")
	}
	if g := generate("uuid"); !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(g) {
		t.Fatalf("uuid %s", g)
	}
}

// TestVaultS3 pins what makes the object store usable behind Berth: one routed port for the S3
// API and the dashboard, both data directories on volumes (stateful, never two copies), the
// readiness probe, enough stop grace for in-flight uploads, and admin credentials stored as
// variables of the service.
func TestVaultS3(t *testing.T) {
	tpl, ok := Get("vaults3")
	if !ok {
		t.Fatal("vaults3 missing")
	}
	ctx := context.Background()
	ms, org, p, env, in := setup(t)
	res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, map[string]string{"VAULTS3_DEFAULT_BUCKETS": "uploads"}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Services) != 1 || len(res.Warnings) != 0 {
		t.Fatalf("services %d, warnings %+v", len(res.Services), res.Warnings)
	}
	s := res.Services[0]
	if s.Port != 9000 || !s.Public || !s.Stateful || s.VolumeOverlap || s.Replicas != 1 {
		t.Fatalf("service = port %d public %v stateful %v overlap %v replicas %d", s.Port, s.Public, s.Stateful, s.VolumeOverlap, s.Replicas)
	}
	mounts := map[string]string{}
	for _, v := range s.Volumes {
		mounts[v.MountPath] = v.Name
	}
	if len(mounts) != 2 || mounts["/data"] == "" || mounts["/metadata"] == "" {
		t.Fatalf("volumes = %+v", s.Volumes)
	}
	if s.Health.Path != "/ready" || s.StopGrace != 35 || s.Resources.MemoryMB != 512 || s.Resources.CPUMilli != 500 {
		t.Fatalf("health %q, stop grace %d, resources %+v", s.Health.Path, s.StopGrace, s.Resources)
	}
	vars, _ := ms.Org(org).Variables(ctx, env.ID)
	got := map[string]string{}
	for _, v := range vars {
		if v.ServiceID == s.ID {
			got[v.Key] = string(v.Ciphertext)
		}
	}
	if got["VAULTS3_ACCESS_KEY"] != "vaults3-admin" || len(got["VAULTS3_SECRET_KEY"]) != 24 || got["VAULTS3_DEFAULT_BUCKETS"] != "uploads" {
		t.Fatalf("variables = %v", got)
	}
}

func TestEvumiDuckDB(t *testing.T) {
	tpl, ok := Get("evumi")
	if !ok {
		t.Fatal("evumi missing")
	}
	ctx := context.Background()
	analytics := func(res *Result) core.Service {
		for _, s := range res.Services {
			if s.Source.ComposeService == "analytics" {
				return s
			}
		}
		t.Fatal("no analytics service")
		return core.Service{}
	}
	base := map[string]string{"APP_URL": "https://evumi.example.com"}

	ms, org, p, env, in := setup(t)
	res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, base, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	a := analytics(res)
	if a.DuckDB == nil || a.DuckDB.Storage != core.DuckDBStorageLocal || a.DuckDB.MountPath != "/data/analytics" || a.DuckDB.Writer != "handoff-v1" ||
		len(a.Volumes) != 1 || a.Replicas != 1 || a.Strategy != core.StrategyBlueGreen || a.Public {
		t.Fatalf("local analytics %+v (duckdb %+v)", a, a.DuckDB)
	}
	if !a.VolumeOverlap || a.Stateful || a.StopGrace != 60 || a.Health.Path != "/_evumi/ready" {
		t.Fatalf("analytics writer/probe contract: %+v", a)
	}
	if res.Database == nil || res.Database.Replicas != 3 || res.Database.Strategy != core.StrategyRolling || res.Database.Source.DatabaseKind != "redis" {
		t.Fatalf("Redis HA contract: %+v", res.Database)
	}
	var app *core.Service
	for i := range res.Services {
		if res.Services[i].Source.ComposeService == "app" {
			app = &res.Services[i]
		}
	}
	if app == nil || app.Strategy != core.StrategyBlueGreen || !app.VolumeOverlap || app.Stateful || app.Replicas != 1 ||
		app.Health.Path != "/_evumi/ready" || app.StopGrace != 60 || len(app.Volumes) != 2 {
		t.Fatalf("app overlap/readiness contract: %+v", app)
	}
	vars, _ := ms.Org(org).Variables(ctx, env.ID)
	linked := map[string]bool{}
	for _, v := range vars {
		if v.Key == "REDIS_URL" && strings.HasPrefix(string(v.Ciphertext), "redis://") {
			linked[v.ServiceID] = true
		}
		if v.Key == "TOKEN_ENCRYPTION_KEY" && len(v.Ciphertext) != 44 {
			t.Fatalf("TOKEN_ENCRYPTION_KEY is not a base64 32-byte key: %d chars", len(v.Ciphertext))
		}
	}

	if !linked[app.ID] || !linked[a.ID] {
		t.Fatalf("Redis URL missing from linked services: %v", linked)
	}

	r2 := map[string]string{"APP_URL": base["APP_URL"], "R2_BUCKET": "evumi-data", "R2_ENDPOINT": "acct.r2.cloudflarestorage.com"}
	_, org, p, _, in = setup(t)
	if _, err := in.Install(ctx, org, p.ID, "usr_x", tpl, r2, true, nil); !errors.Is(err, core.ErrInvalid) || !strings.Contains(err.Error(), "R2_ACCESS_KEY_ID") {
		t.Fatalf("r2 without credentials: %v", err)
	}
	r2["R2_ACCESS_KEY_ID"], r2["R2_SECRET_ACCESS_KEY"] = "id", "secret"
	res, err = in.Install(ctx, org, p.ID, "usr_x", tpl, r2, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	a = analytics(res)
	if a.Strategy != core.StrategyBlueGreen || !a.VolumeOverlap || a.Replicas != 1 || a.Stateful || a.StopGrace != 60 {
		t.Fatalf("R2 must retain a single stop-first writer: %+v", a)
	}
	if a.DuckDB.Storage != core.DuckDBStorageR2 || *a.DuckDB.R2 != (core.DuckDBR2{Bucket: "evumi-data", Endpoint: "acct.r2.cloudflarestorage.com", Region: "auto", Prefix: "evumi"}) {
		t.Fatalf("r2 analytics %+v", a.DuckDB)
	}
	r2["R2_ENDPOINT"] = "https://acct.r2.cloudflarestorage.com"
	_, org, p, _, in = setup(t)
	if _, err := in.Install(ctx, org, p.ID, "usr_x", tpl, r2, true, nil); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("endpoint with scheme: %v", err)
	}
}

func TestCatalogRolloutValidation(t *testing.T) {
	for _, tc := range []struct{ name, extra string }{
		{"missing service", "rollouts: {missing: {strategy: bluegreen}}"},
		{"bad strategy", "rollouts: {app: {strategy: magic}}"},
		{"bad health path", "rollouts: {app: {strategy: bluegreen, health_path: ready}}"},
		{"DuckDB overlap", "duckdb: {service: app}\nrollouts: {app: {strategy: bluegreen, volume_overlap: true}}"},
		{"too many members", "database: {name: db, kind: redis, replicas: 6}"},
		{"even redis members", "database: {name: db, kind: redis, replicas: 2}"},
		{"negative members", "database: {name: db, kind: redis, replicas: -1}"},
		{"nonclustered members", "database: {name: db, kind: libsql, replicas: 2}"},
		{"MongoDB majority", "database: {name: db, kind: mongodb, replicas: 2}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := "id: test\nname: test\ncompose: |\n  services:\n    app:\n      image: example/app:1\n" + tc.extra + "\n"
			_, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(data)}})
			if err == nil {
				t.Fatal("invalid catalog accepted")
			}
		})
	}
}

func TestRolloutRequiresExplicitVolumeOverlap(t *testing.T) {
	tpl, _ := Get("evumi")
	tpl.Rollouts = map[string]Rollout{"app": {Strategy: core.StrategyBlueGreen}}
	_, org, p, _, in := setup(t)
	_, err := in.Install(context.Background(), org, p.ID, "usr_x", tpl,
		map[string]string{"APP_URL": "https://evumi.example.com"}, true, nil)
	if !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("missing overlap contract: %v", err)
	}
}

type templateKeySource struct{ key *core.OrgKey }

func (s templateKeySource) OrgKey(context.Context, string) (*core.OrgKey, error) { return s.key, nil }

func TestEvumiProjectProductionVariables(t *testing.T) {
	ctx := context.Background()
	ms, org, p, prod, in := setup(t)
	generator, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := generator.NewOrgKey(org)
	if err != nil {
		t.Fatal(err)
	}
	box, err := secrets.New(make([]byte, 32), templateKeySource{key})
	if err != nil {
		t.Fatal(err)
	}
	in.Importer.Secrets = box
	in.Databases.Secrets = box
	tpl, _ := Get("evumi")
	res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, map[string]string{"APP_URL": "https://evumi.example.com"}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	os := ms.Org(org)
	vars, err := os.Variables(ctx, prod.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range tpl.ProjectVariables {
		count := 0
		for _, v := range vars {
			if v.Key == k {
				count++
				if v.ServiceID != "" {
					t.Fatalf("%s shadows project scope", k)
				}
			}
		}
		if count != 1 {
			t.Fatalf("%s has %d copies", k, count)
		}
	}
	var expected string
	for _, svc := range res.Services {
		env, _, err := box.Resolve(ctx, os, prod.ID, svc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if env["INTERNAL_API_SECRET"] == "" {
			t.Fatal("missing shared secret")
		}
		if expected != "" && expected != env["INTERNAL_API_SECRET"] {
			t.Fatal("secrets differ")
		}
		expected = env["INTERNAL_API_SECRET"]
		if !strings.HasPrefix(env["REDIS_URL"], "redis://") {
			t.Fatal("missing automatic Redis link")
		}
		if env["APP_URL"] != "https://evumi.example.com" {
			t.Fatal("missing project config")
		}
		if svc.Source.ComposeService == "analytics" && env["ANALYTICS_DATA_DIR"] != "/data/analytics" {
			t.Fatal("missing analytics path")
		}
		if svc.Source.ComposeService == "app" && env["SQLITE_PATH"] != "/data/control/control.sqlite" {
			t.Fatal("missing control path")
		}
	}
	// Rotation updates both processes without any service-level shadow value.
	for i := range vars {
		v := &vars[i]
		if v.Key == "INTERNAL_API_SECRET" {
			if err := box.EncryptVariable(ctx, v, []byte("rotated-test-secret")); err != nil {
				t.Fatal(err)
			}
			if err := os.SetVariable(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	preview := &core.Environment{ID: "env_preview", ProjectID: p.ID, Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1}
	if err := os.CreateEnvironment(ctx, preview); err != nil {
		t.Fatal(err)
	}
	for _, svc := range res.Services {
		env, _, err := box.Resolve(ctx, os, prod.ID, svc.ID)
		if err != nil || env["INTERNAL_API_SECRET"] != "rotated-test-secret" {
			t.Fatalf("rotation failed: %v", err)
		}
		env, _, err = box.Resolve(ctx, os, preview.ID, svc.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range tpl.ProjectVariables {
			if _, ok := env[k]; ok {
				t.Fatalf("production %s leaked to preview", k)
			}
		}
		if _, ok := env["REDIS_URL"]; ok {
			t.Fatal("production Redis URL inherited by preview")
		}
	}
}

func TestOTelLGTM(t *testing.T) {
	tpl, ok := Get("otel-lgtm")
	if !ok {
		t.Fatal("otel-lgtm missing")
	}
	ctx := context.Background()
	ms, org, p, env, in := setup(t)
	res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Services) != 1 || len(res.Warnings) != 0 {
		t.Fatalf("services=%d warnings=%+v", len(res.Services), res.Warnings)
	}
	s := res.Services[0]
	if s.Port != 3000 || !s.Public || !s.Stateful || s.Replicas != 1 || s.Health.Path != "/api/health" {
		t.Fatalf("otel-lgtm service = %+v", s)
	}
	if len(s.Volumes) != 1 || s.Volumes[0].MountPath != "/data" {
		t.Fatalf("volumes = %+v", s.Volumes)
	}
	vars, _ := ms.Org(org).Variables(ctx, env.ID)
	got := map[string]string{}
	for _, v := range vars {
		if v.ServiceID == s.ID {
			got[v.Key] = string(v.Ciphertext)
		}
	}
	if got["GF_SECURITY_ADMIN_USER"] != "admin" || len(got["GF_SECURITY_ADMIN_PASSWORD"]) != 24 {
		t.Fatalf("variables = %v", got)
	}
}

func loadOne(t *testing.T, compose, extra string) (*Template, error) {
	t.Helper()
	data := "id: test\nname: test\ncompose: |\n" + compose + extra + "\n"
	all, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(data)}})
	if err != nil {
		return nil, err
	}
	return &all[0], nil
}

const rolloutCompose = "  services:\n    app:\n      image: example/app:1\n      ports: ['8080']\n    worker:\n      image: example/app:1\n      volumes: ['qvol:/data']\n  volumes:\n    qvol: {}\n"

func TestRolloutOptionalStrategyAndStartTimeout(t *testing.T) {
	tpl, err := loadOne(t, rolloutCompose, "rollouts: {app: {health_path: /up, start_timeout_seconds: 600}, worker: {volume_overlap: true}}")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, org, p, _, in := setup(t)
	res, err := in.Install(ctx, org, p.ID, "usr_x", tpl, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range res.Services {
		switch s.Name {
		case "app":
			if s.Strategy != core.StrategyBlueGreen || s.Health.Path != "/up" || s.Health.StartTimeoutSecs != 600 {
				t.Fatalf("app = %+v %+v", s.Strategy, s.Health)
			}
		case "worker":
			if s.Strategy != core.StrategyBlueGreen || s.Stateful || s.Port != 0 {
				t.Fatalf("worker overlap = %+v stateful=%v port=%d", s.Strategy, s.Stateful, s.Port)
			}
		}
	}
}

func TestRolloutEmptyStrategyUsesDefaultsForVolumes(t *testing.T) {
	tpl, err := loadOne(t, rolloutCompose, "rollouts: {worker: {health_path: /x}}")
	if err != nil {
		t.Fatal(err)
	}
	_, org, p, _, in := setup(t)
	res, err := in.Install(context.Background(), org, p.ID, "usr_x", tpl, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range res.Services {
		if s.Name == "worker" && s.Strategy != core.StrategyRecreate {
			t.Fatalf("worker strategy = %s", s.Strategy)
		}
	}
}

func TestRolloutStrategyAndTimeoutValidation(t *testing.T) {
	_, err := loadOne(t, rolloutCompose, "rollouts: {app: {strategy: magic}}")
	if err == nil || !strings.Contains(err.Error(), "bluegreen, rolling or recreate") {
		t.Fatalf("bad strategy: %v", err)
	}
	for _, n := range []string{"5", "119", "3601", "-1"} {
		if _, err := loadOne(t, rolloutCompose, "rollouts: {app: {start_timeout_seconds: "+n+"}}"); err == nil {
			t.Errorf("start_timeout_seconds %s accepted", n)
		}
	}
	if _, err := loadOne(t, rolloutCompose, "rollouts: {app: {start_timeout_seconds: 3600}}"); err != nil {
		t.Fatal(err)
	}
}

// A template service without ports or expose is a background service, as in a plain import.
func TestTemplatePortlessServiceInstalls(t *testing.T) {
	tpl, err := loadOne(t, "  services:\n    worker:\n      image: example/app:1\n", "")
	if err != nil {
		t.Fatal(err)
	}
	_, org, p, _, in := setup(t)
	res, err := in.Install(context.Background(), org, p.ID, "usr_x", tpl, nil, false, nil)
	if err != nil || len(res.Services) != 1 || res.Services[0].Port != 0 {
		t.Fatalf("install: %v %+v", err, res)
	}
}

func TestLoadRejectsSystemMountPath(t *testing.T) {
	for _, tc := range []struct {
		name, vol, want string
		ok              bool
	}{
		{"system dir", "data:/etc/app/data", "outside system directories", false},
		{"long syntax", "{type: volume, source: data, target: /usr/share/x}", "outside system directories", false},
		{"anonymous", "/proc/x", "outside system directories", false},
		{"bind short abs", "/host/data:/data", "bind mount", false},
		{"bind short rel", "./local:/data", "bind mount", false},
		{"bind long", "{type: bind, source: /host, target: /data}", "not allowed", false},
		{"tmpfs", "{type: tmpfs, target: /tmp/cache}", "", true},
		{"interpolated target", `"data:/data/${SUBDIR}"`, "", true},
		{"data", "data:/data", "", true},
		{"mode suffix", "data:/data:ro", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := "id: test\nname: test\ncompose: |\n  services:\n    app:\n      image: example/app:1\n      volumes: [" + tc.vol + "]\n"
			_, err := load(fstest.MapFS{"catalog/test.yaml": &fstest.MapFile{Data: []byte(data)}})
			if tc.ok != (err == nil) {
				t.Fatalf("err = %v", err)
			}
			if err != nil && tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("unclear message: %v (want %q)", err, tc.want)
			}
		})
	}
}

func TestPasswordWithSymbolsShortLength(t *testing.T) {
	for _, n := range []int{-1, 0, 1, 3, 4, 24} {
		pw := passwordWithSymbols(n)
		wantLen := max(n, 4)
		if len(pw) != wantLen {
			t.Fatalf("passwordWithSymbols(%d) len = %d, want %d", n, len(pw), wantLen)
		}
		var upper, lower, digit, symbol bool
		for i := range len(pw) {
			switch c := pw[i]; {
			case c >= 'A' && c <= 'Z':
				upper = true
			case c >= 'a' && c <= 'z':
				lower = true
			case c >= '0' && c <= '9':
				digit = true
			default:
				symbol = true
			}
		}
		if !upper || !lower || !digit || !symbol {
			t.Fatalf("passwordWithSymbols(%d) = %q missing a character class", n, pw)
		}
	}
}

func TestTemplateVariableAndBcryptCaps(t *testing.T) {
	var b strings.Builder
	b.WriteString("id: caps\nname: caps\ncompose: |\n  services:\n    app:\n      image: example/app:1\nvariables:\n")
	for i := range maxTemplateVariables + 1 {
		b.WriteString("  - key: V" + strings.Repeat("A", i/26) + string(rune('A'+i%26)) + "\n")
	}
	if _, err := ParseCustom([]byte(b.String())); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("expected variable cap error, got %v", err)
	}

	b.Reset()
	b.WriteString("id: bcaps\nname: bcaps\ncompose: |\n  services:\n    app:\n      image: example/app:1\nvariables:\n  - key: SRC\n    generate: password\n")
	for i := range maxTemplateBcryptVariables + 1 {
		b.WriteString("  - key: H" + string(rune('A'+i)) + "\n    generate: bcrypt\n    from: SRC\n")
	}
	if _, err := ParseCustom([]byte(b.String())); err == nil || !strings.Contains(err.Error(), "bcrypt") {
		t.Fatalf("expected bcrypt cap error, got %v", err)
	}
}
