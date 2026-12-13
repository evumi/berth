package databases

import (
	"context"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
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
	vars, err := os.Variables(ctx, envID)
	if err != nil {
		return nil, nil, err
	}
	out := map[string]string{}
	// Like the real box: the service's own values override environment-wide ones.
	for pass := range 2 {
		for _, v := range vars {
			if (pass == 0 && v.ServiceID == "") || (pass == 1 && v.ServiceID == serviceID && serviceID != "") {
				out[v.Key] = string(v.Ciphertext)
			}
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

func vars(t *testing.T, os store.OrgStore, envID, serviceID string) map[string]string {
	t.Helper()
	m, _, err := plainBox{}.Resolve(context.Background(), os, envID, serviceID)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestNormalize(t *testing.T) {
	for _, k := range Kinds() {
		s := core.Service{Name: "db", Public: true, Replicas: 3, Port: 80, Health: core.HealthCheck{Path: "/x"},
			Command: []string{"evil"}, Volumes: []core.Volume{{Name: "x", MountPath: "/x"}},
			Source: core.Source{Type: core.SourceDatabase, DatabaseKind: k.Name, Image: "attacker/image:1"}}
		s.Defaults()
		if err := Normalize(&s); err != nil {
			t.Fatal(err)
		}
		wantReplicas, wantStrategy := 1, core.StrategyRecreate
		if Clustered(k.Name) {
			wantReplicas, wantStrategy = 3, core.StrategyRolling
		}
		if s.Public || s.Port != k.Port || s.Replicas != wantReplicas || !s.Stateful || s.Strategy != wantStrategy ||
			s.Health.Path != k.HealthPath || s.Source.Image != k.Image || len(s.Volumes) != 1 || s.Volumes[0].MountPath != k.Mount {
			t.Errorf("%s: %+v", k.Name, s)
		}
		if strings.HasSuffix(k.Image, ":latest") || !strings.Contains(k.Image, ":") {
			t.Errorf("%s image not pinned", k.Name)
		}
		if !reflect.DeepEqual(s.Command, MemberCommand(k.Name)) {
			t.Errorf("%s: command %v", k.Name, s.Command)
		}
	}
	bad := []core.Source{{Type: core.SourceDatabase, DatabaseKind: "oracle"}, {Type: core.SourceDatabase, DatabaseKind: "postgres", DatabaseVersion: "9.6"}}
	for _, src := range bad {
		s := core.Service{Source: src}
		if err := Normalize(&s); err == nil {
			t.Errorf("%+v accepted", src)
		}
	}
}

func TestURLs(t *testing.T) {
	c := Credentials{User: "app", Password: "p@ss/w:rd", Database: "app"}
	for kind, want := range map[string]string{
		"postgres": "postgres://app:p%40ss%2Fw%3Ard@db:5432/app?sslmode=disable",
		"mysql":    "mysql://app:p%40ss%2Fw%3Ard@db:3306/app",
		"redis":    "redis://app:p%40ss%2Fw%3Ard@db:6379/0",
		"mongodb":  "mongodb://app:p%40ss%2Fw%3Ard@db:27017/app?authSource=admin&replicaSet=rs0",
	} {
		got := URL(kind, "db", c)
		if got != want {
			t.Errorf("%s: %s", kind, got)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatal(err)
		}
		if p, _ := u.User.Password(); p != c.Password {
			t.Errorf("%s: password round trip %q", kind, p)
		}
	}
	if p := Password(32); len(p) != 32 || strings.Trim(p, alnum) != "" || p == Password(32) {
		t.Fatal("password")
	}
}

type fixture struct {
	ms      *memstore.Store
	os      store.OrgStore
	org     string
	project *core.Project
	prod    *core.Environment
	preview *core.Environment
	app     *core.Service
	m       *Manager
}

func setup(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	ms := memstore.New()
	u := &core.User{ID: ids.New(ids.User), Email: "a@example.com"}
	_ = ms.System().CreateUser(ctx, u)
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
	app := &core.Service{ID: ids.New(ids.Service), ProjectID: p.ID, Slug: "web", Name: "web", Source: core.Source{Type: core.SourceImage, Image: "a:1"}}
	if err := os.CreateService(ctx, app); err != nil {
		t.Fatal(err)
	}
	return &fixture{ms: ms, os: os, org: o.ID, project: p, prod: prod, preview: pr, app: app, m: &Manager{Store: ms, Secrets: plainBox{}}}
}

func (f *fixture) newDB(t *testing.T, kind string, link ...string) *core.Service {
	t.Helper()
	return f.newDBWith(t, kind, CreateOptions{LinkTo: link})
}

// newEnvDB is a database whose previews each get their own copy.
func (f *fixture) newEnvDB(t *testing.T, kind string, link ...string) *core.Service {
	t.Helper()
	return f.newDBWith(t, kind, CreateOptions{LinkTo: link, PerEnvironmentPreviews: true})
}

func (f *fixture) newDBWith(t *testing.T, kind string, opt CreateOptions) *core.Service {
	t.Helper()
	db := &core.Service{ProjectID: f.project.ID, Name: kind + "-db", Slug: kind + "-db", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: kind}}
	db.Defaults()
	if err := Normalize(db); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Create(context.Background(), f.ms, f.org, db, opt); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestCreateLinksAndPerEnvCredentials(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newDB(t, "postgres", f.app.ID)
	prodDB, prevDB := vars(t, f.os, f.prod.ID, db.ID), vars(t, f.os, f.preview.ID, db.ID)
	if prodDB["POSTGRES_PASSWORD"] == "" || prodDB["POSTGRES_PASSWORD"] == prevDB["POSTGRES_PASSWORD"] {
		t.Fatalf("each environment needs its own password: %v / %v", prodDB, prevDB)
	}
	appProd := vars(t, f.os, f.prod.ID, f.app.ID)
	if !strings.Contains(appProd["POSTGRES_URL"], prodDB["POSTGRES_PASSWORD"]) || !strings.Contains(appProd["POSTGRES_URL"], "@"+core.ServiceHostname(db.ID, f.prod.ID)+":5432/") {
		t.Fatalf("app url %q", appProd["POSTGRES_URL"])
	}
	if strings.Contains(vars(t, f.os, f.preview.ID, f.app.ID)["POSTGRES_URL"], prodDB["POSTGRES_PASSWORD"]) {
		t.Fatal("preview got production credentials")
	}
	// The URL variable is scoped to the app, the credentials to the database.
	all, _ := f.os.Variables(ctx, f.prod.ID)
	for _, v := range all {
		if v.ServiceID == "" {
			t.Fatalf("env-wide variable %s", v.Key)
		}
	}
	if sc, err := f.os.BackupScheduleOf(ctx, db.ID); err != nil || sc.Hour != -1 {
		t.Fatalf("schedule %+v %v", sc, err)
	}
	// Linking a database to a database, or across projects, is refused.
	other := f.newDB(t, "redis")
	if err := f.m.Link(ctx, f.org, db.ID, other.ID, ""); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("db->db link: %v", err)
	}
	if err := f.m.Link(ctx, f.org, f.app.ID, db.ID, ""); !errors.Is(err, ErrNotDatabase) {
		t.Fatalf("app as database: %v", err)
	}
}

func TestLinkLaterAndPrepareDeploy(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newEnvDB(t, "mysql")
	if err := f.m.Link(ctx, f.org, db.ID, f.app.ID, "usr_x"); err != nil {
		t.Fatal(err)
	}
	dbv := vars(t, f.os, f.prod.ID, db.ID)
	if u := vars(t, f.os, f.prod.ID, f.app.ID)["MYSQL_URL"]; !strings.Contains(u, dbv["MYSQL_PASSWORD"]) {
		t.Fatalf("late link url %q", u)
	}
	// A preview created after the database: deploying either service provisions it there.
	pr2 := &core.Environment{ID: ids.New(ids.Environment), ProjectID: f.project.ID, Kind: core.EnvPreview, Name: "pr-2"}
	if err := f.os.CreateEnvironment(ctx, pr2); err != nil {
		t.Fatal(err)
	}
	if err := f.m.PrepareDeploy(ctx, f.os, f.app, pr2); err != nil {
		t.Fatal(err)
	}
	d2 := vars(t, f.os, pr2.ID, db.ID)
	a2 := vars(t, f.os, pr2.ID, f.app.ID)
	if d2["MYSQL_PASSWORD"] == "" || d2["MYSQL_PASSWORD"] == dbv["MYSQL_PASSWORD"] || !strings.Contains(a2["MYSQL_URL"], d2["MYSQL_PASSWORD"]) {
		t.Fatalf("pr-2: db %v app %v", d2, a2)
	}
	// Idempotent: a second prepare keeps the same credentials.
	if err := f.m.PrepareDeploy(ctx, f.os, db, pr2); err != nil {
		t.Fatal(err)
	}
	if vars(t, f.os, pr2.ID, db.ID)["MYSQL_PASSWORD"] != d2["MYSQL_PASSWORD"] {
		t.Fatal("credentials regenerated")
	}
	env, err := f.m.BackupCredentials(ctx, f.os, db, f.prod.ID)
	if err != nil || env["MYSQL_PWD"] != dbv["MYSQL_ROOT_PASSWORD"] || env["BERTH_DB_NAME"] != "app" {
		t.Fatalf("backup env %v %v", env, err)
	}
	if err := f.m.Unlink(ctx, f.org, db.ID, f.app.ID); err != nil {
		t.Fatal(err)
	}
	if l, _ := f.os.ServiceLinks(ctx, db.ID); len(l) != 0 {
		t.Fatal("unlink")
	}
}

func TestCrossOrgLinkIsNotFound(t *testing.T) {
	ctx := context.Background()
	a, b := setup(t), setup(t)
	db := a.newDB(t, "postgres")
	// b's manager over a's store: b's org cannot see a's database or app.
	b.m.Store = a.ms
	other := &core.Org{ID: ids.New(ids.Org), Slug: "b"}
	_ = a.ms.System().CreateOrg(ctx, other, "usr_x", &core.OrgKey{})
	if err := a.m.Link(ctx, other.ID, db.ID, a.app.ID, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org link: %v", err)
	}
}

func TestDefaultBackupHourRequiresOptInAndStorage(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		def    *int
		target bool
		want   int
	}{{nil, false, -1}, {nil, true, -1}, {new(3), false, -1}, {new(0), true, 0}, {new(23), true, 23}} {
		f := setup(t)
		f.m.DefaultBackupHour = tc.def
		if tc.target {
			if err := f.os.PutBackupTarget(ctx, &store.BackupTarget{Endpoint: "https://storage.example", Bucket: "test", SecretCipher: []byte("test")}); err != nil {
				t.Fatal(err)
			}
		}
		db := f.newDB(t, "postgres")
		if sc, err := f.os.BackupScheduleOf(ctx, db.ID); err != nil || sc.Hour != tc.want {
			t.Fatalf("target=%t: want hour %d, got schedule %+v %v", tc.target, tc.want, sc, err)
		}
	}
}

func TestMongoVotingMemberCount(t *testing.T) {
	for _, n := range []int{1, 2, 3, 4, 5} {
		s := core.Service{Replicas: n, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "mongodb"}}
		err := Normalize(&s)
		if (err != nil) != (n == 2) {
			t.Fatalf("members %d: %v", n, err)
		}
	}
}

// The URL a linked service receives names the MongoDB replica set; a shared preview gateway
// connects directly instead.
func TestMongoLinkNamesReplicaSet(t *testing.T) {
	c := Credentials{User: "root", Password: "pw"}
	if got := LinkVariables("mongodb", "", "db", c)["MONGODB_URL"]; got != "mongodb://root:pw@db:27017/?authSource=admin&replicaSet=rs0" {
		t.Fatalf("link URL %q", got)
	}
	if got := SharedLinkVariables("mongodb", "", "gw", 7310, c)["MONGODB_URL"]; strings.Contains(got, "replicaSet") || !strings.Contains(got, "directConnection=true") {
		t.Fatalf("gateway URL %q", got)
	}
	if got := LinkVariables("postgres", "", "db", Credentials{User: "u", Password: "p", Database: "d"})["POSTGRES_URL"]; strings.Contains(got, "replicaSet") {
		t.Fatalf("postgres URL %q", got)
	}
}

// A legacy MongoDB container (running, no member rows: a deployment has not migrated it to a
// replica set yet) is a standalone mongod and rejects a URL that names the set; a database not
// yet deployed, or one with members, gets it.
func TestMongoLinkNamesReplicaSetOnlyWhenItRuns(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newDB(t, "mongodb")
	link := func(t *testing.T) string {
		t.Helper()
		app := &core.Service{ID: ids.New(ids.Service), ProjectID: f.project.ID, Slug: "w" + ids.Random(4), Name: "w", Source: core.Source{Type: core.SourceImage, Image: "a:1"}}
		if err := f.os.CreateService(ctx, app); err != nil {
			t.Fatal(err)
		}
		if err := f.m.Link(ctx, f.org, db.ID, app.ID, "usr_x"); err != nil {
			t.Fatal(err)
		}
		return vars(t, f.os, f.prod.ID, app.ID)["MONGODB_URL"]
	}
	if u := link(t); !strings.Contains(u, "replicaSet=rs0") {
		t.Fatalf("not yet deployed: %q", u)
	}
	if err := f.os.CreateInstance(ctx, &core.Instance{ID: "legacy", ServiceID: db.ID, EnvironmentID: f.prod.ID, OrgID: f.org, State: core.InstanceHealthy, ContainerID: "ctr"}); err != nil {
		t.Fatal(err)
	}
	if u := link(t); strings.Contains(u, "replicaSet") {
		t.Fatalf("legacy standalone container: %q", u)
	}
	if err := f.os.PutDBMember(ctx, &core.DBMember{ServiceID: db.ID, EnvironmentID: f.prod.ID, Ordinal: 0, Role: core.DBPrimary, NodeID: "n"}); err != nil {
		t.Fatal(err)
	}
	if u := link(t); !strings.Contains(u, "replicaSet=rs0") {
		t.Fatalf("with members: %q", u)
	}
}

func TestPasswordHasEveryCharacterClass(t *testing.T) {
	for _, n := range []int{3, 8, 24, 32, 64} {
		for range 5000 {
			p := Password(n)
			if len(p) != n {
				t.Fatalf("len %d, want %d", len(p), n)
			}
			var upper, lower, digit bool
			for _, c := range p {
				switch {
				case c >= 'A' && c <= 'Z':
					upper = true
				case c >= 'a' && c <= 'z':
					lower = true
				case c >= '0' && c <= '9':
					digit = true
				default:
					t.Fatalf("non-alphanumeric %q in %q", c, p)
				}
			}
			if !upper || !lower || !digit {
				t.Fatalf("Password(%d) = %q lacks a character class", n, p)
			}
		}
	}
}

// A MongoDB with an application database names it in every URL and in <PREFIX>_NAME; one without
// (created before MongoDatabaseKey) keeps the URL it always had. The marker is the stored variable.
func TestMongoApplicationDatabase(t *testing.T) {
	legacy := Credentials{User: "root", Password: "pw", RootPassword: "pw"}
	named := legacy
	named.Database = "app"
	for _, tc := range []struct {
		name string
		c    Credentials
		url  string
	}{
		{"legacy", legacy, "mongodb://root:pw@db:27017/?authSource=admin&replicaSet=rs0"},
		{"named", named, "mongodb://root:pw@db:27017/app?authSource=admin&replicaSet=rs0"},
	} {
		if got := LinkVariables("mongodb", "", "db", tc.c)["MONGODB_URL"]; got != tc.url {
			t.Errorf("%s link %q, want %q", tc.name, got, tc.url)
		}
		p := PrefixedLinkVariables("mongodb", "MONGO", "db", 27017, tc.c)
		if p["MONGO_NAME"] != tc.c.Database || !strings.HasPrefix(p["MONGO_URL"], "mongodb://root:pw@db:27017/"+tc.c.Database+"?authSource=admin") {
			t.Errorf("%s prefixed %v", tc.name, p)
		}
		if got := SharedLinkVariables("mongodb", "", "gw", 7310, tc.c)["MONGODB_URL"]; got != "mongodb://root:pw@gw:7310/"+tc.c.Database+"?authSource=admin&directConnection=true" {
			t.Errorf("%s gateway %q", tc.name, got)
		}
		// Stored variables round trip: the marker exists only when a name does.
		vars := ServiceVariables("mongodb", tc.c)
		if _, has := vars[MongoDatabaseKey]; has != (tc.c.Database != "") {
			t.Errorf("%s stores %v", tc.name, vars)
		}
		vars["MONGO_INITDB_ROOT_USERNAME"] = "root"
		back, ok := CredentialsFromEnv("mongodb", vars)
		if !ok || back.Database != tc.c.Database {
			t.Errorf("%s read back %+v", tc.name, back)
		}
	}
	if g := Generate("mongodb"); g.Database != DefaultDatabaseName {
		t.Errorf("a new MongoDB generates database %q", g.Database)
	}
	if URLTemplate("mongodb", "db", 27017) != "mongodb://root:"+PasswordPlaceholder+"@db:27017/?authSource=admin" ||
		URLTemplateIn("mongodb", "db", 27017, "app") != "mongodb://root:"+PasswordPlaceholder+"@db:27017/app?authSource=admin" {
		t.Error("URL templates")
	}
	for _, bad := range []string{"", "a/b", "a b", "a.b", "a$b", "a\"b"} {
		if ValidateCredentialVariable("mongodb", MongoDatabaseKey, bad) == nil {
			t.Errorf("database name %q accepted", bad)
		}
	}
	if err := ValidateCredentialVariable("mongodb", MongoDatabaseKey, "my-app_2"); err != nil {
		t.Error(err)
	}
}

// The application database comes only from the MongoDB's own variable: an environment-wide
// MONGO_INITDB_DATABASE (set for another container) is not its marker or its value.
func TestMongoApplicationDatabaseIsServiceScoped(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newDB(t, "mongodb")
	put := func(serviceID, value string) {
		v := core.Variable{ID: ids.New(ids.Variable), EnvironmentID: f.prod.ID, ProjectID: f.project.ID, ServiceID: serviceID, Key: MongoDatabaseKey, Ciphertext: []byte(value), Nonce: []byte("n")}
		if err := f.os.SetVariable(ctx, &v); err != nil {
			t.Fatal(err)
		}
	}
	got := func() Credentials {
		c, err := f.m.ensureCredentials(ctx, f.os, db, f.prod)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := got(); c.Database != "app" {
		t.Fatalf("a new MongoDB names %q", c.Database)
	}
	if d, err := f.m.ApplicationDatabase(ctx, f.os, db, f.prod.ID); err != nil || d != "app" {
		t.Fatalf("application database %q, %v", d, err)
	}
	// A MongoDB from before the marker, next to an environment-wide variable.
	all, _ := f.os.Variables(ctx, f.prod.ID)
	for _, v := range all {
		if v.ServiceID == db.ID && v.Key == MongoDatabaseKey {
			if err := f.os.DeleteVariable(ctx, v.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	put("", "shared")
	if c := got(); c.Database != "" {
		t.Fatalf("an environment-wide variable named the database %q", c.Database)
	}
	if d, err := f.m.ApplicationDatabase(ctx, f.os, db, f.prod.ID); err != nil || d != "" {
		t.Fatalf("application database of a legacy MongoDB %q, %v", d, err)
	}
	// Its own variable wins over the environment-wide one.
	put(db.ID, "shop")
	if c := got(); c.Database != "shop" {
		t.Fatalf("own variable ignored: %q", c.Database)
	}
}
