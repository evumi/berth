package databases

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// fakeIsolator is a PostgresIsolator that never talks to an agent; it records every call so
// tests can assert how many times, and with what, it was invoked.
type fakeIsolator struct {
	mu            sync.Mutex
	requiredModes []string
	provisioned   []string // "envID/name/password"
	deprovisioned []string // "envID/name"
	fail          bool
}

func (f *fakeIsolator) Provision(_ context.Context, _ *core.Service, envID, name, password, requiredPoolMode string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("isolator unavailable")
	}
	f.provisioned = append(f.provisioned, envID+"/"+name+"/"+password)
	f.requiredModes = append(f.requiredModes, requiredPoolMode)
	return nil
}

func (f *fakeIsolator) Deprovision(_ context.Context, _ *core.Service, envID, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deprovisioned = append(f.deprovisioned, envID+"/"+name)
	return nil
}

func TestIdentifierFor(t *testing.T) {
	pat := regexp.MustCompile(`^t_[a-z0-9_]{1,46}_[a-z0-9]{6}$`)
	a := identifierFor("gitea")
	b := identifierFor("gitea")
	if !pat.MatchString(a) || !pat.MatchString(b) {
		t.Fatalf("identifiers %q / %q do not match the agent's own pattern", a, b)
	}
	if a == b {
		t.Fatal("two calls produced the same identifier")
	}
	if !strings.HasPrefix(a, "t_gitea_") {
		t.Fatalf("identifier %q does not carry the template id", a)
	}
	long := identifierFor(strings.Repeat("a", 40))
	if !pat.MatchString(long) || len(long) > 63 {
		t.Fatalf("long template id produced %q (len %d)", long, len(long))
	}
}

func TestAllocateRedisDB(t *testing.T) {
	idx, err := allocateRedisDB(nil, nil, "p")
	if err != nil || idx != 1 {
		t.Fatalf("first allocation = %d, %v", idx, err)
	}
	links := []store.ServiceLink{{RedisDB: -1}, {RedisDB: 1}, {RedisDB: 3}}
	idx, err = allocateRedisDB(links, nil, "p")
	if err != nil || idx != 2 {
		t.Fatalf("skips used indices = %d, %v", idx, err)
	}
	full := make([]store.ServiceLink, 0, 15)
	for i := 1; i < 16; i++ {
		full = append(full, store.ServiceLink{RedisDB: i})
	}
	if _, err := allocateRedisDB(full, nil, "p"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("full instance: %v", err)
	}
	// An index another project left its keys in is handed out last.
	foreign := map[int]string{1: "other", 2: "p"}
	if idx, err := allocateRedisDB(nil, foreign, "p"); err != nil || idx != 3 {
		t.Fatalf("clean index first = %d, %v", idx, err)
	}
	if idx, err := allocateRedisDB(full[2:], foreign, "p"); err != nil || idx != 2 {
		t.Fatalf("own index next = %d, %v", idx, err)
	}
	if idx, err := allocateRedisDB(full[1:], foreign, "p"); err != nil || idx != 1 {
		t.Fatalf("last one left = %d, %v", idx, err)
	}
}

func TestLinkExistingPostgresIsolatesPerApplication(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	iso := &fakeIsolator{}
	f.m.Isolator = iso
	db := f.newDB(t, "postgres") // no link_to: an "existing" database apps bind to later
	app2 := &core.Service{ID: ids.New(ids.Service), ProjectID: f.project.ID, Slug: "worker", Name: "worker", Source: core.Source{Type: core.SourceImage, Image: "a:1"}}
	if err := f.os.CreateService(ctx, app2); err != nil {
		t.Fatal(err)
	}
	if err := f.m.LinkExisting(ctx, f.ms, f.org, db.ID, f.app.ID, "gitea", "DATABASE", "usr_x"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.LinkExisting(ctx, f.ms, f.org, db.ID, app2.ID, "gitea", "DATABASE", "usr_x"); err != nil {
		t.Fatal(err)
	}
	links, err := f.os.ServiceLinks(ctx, db.ID)
	if err != nil || len(links) != 2 {
		t.Fatalf("links = %+v, %v", links, err)
	}
	var names []string
	for _, l := range links {
		if l.EnvPrefix != "DATABASE" || l.IsolatedDB == "" || l.RedisDB != -1 {
			t.Fatalf("link = %+v", l)
		}
		names = append(names, l.IsolatedDB)
	}
	if names[0] == names[1] {
		t.Fatal("two applications got the same isolated database")
	}
	// Provisioned in both active environments (prod + the fixture's preview), per application.
	if len(iso.provisioned) != 4 {
		t.Fatalf("provisioned %d times, want 4 (2 apps x 2 environments): %v", len(iso.provisioned), iso.provisioned)
	}
	app1Prod := vars(t, f.os, f.prod.ID, f.app.ID)
	if app1Prod["DATABASE_USER"] == "" || app1Prod["DATABASE_USER"] != app1Prod["DATABASE_NAME"] {
		t.Fatalf("app1 vars = %v", app1Prod)
	}
	// Never the bound database's own admin credentials.
	dbCreds := vars(t, f.os, f.prod.ID, db.ID)
	if app1Prod["DATABASE_PASSWORD"] == dbCreds["POSTGRES_PASSWORD"] || app1Prod["DATABASE_USER"] == dbCreds["POSTGRES_USER"] {
		t.Fatal("application received the database's own admin credentials")
	}
	if !strings.Contains(app1Prod["DATABASE_URL"], app1Prod["DATABASE_PASSWORD"]) || !strings.Contains(app1Prod["DATABASE_URL"], "@"+core.ServiceHostname(db.ID, f.prod.ID)+":5432/") {
		t.Fatalf("app1 DATABASE_URL = %q", app1Prod["DATABASE_URL"])
	}
	app2Prod := vars(t, f.os, f.prod.ID, app2.ID)
	if app2Prod["DATABASE_USER"] == app1Prod["DATABASE_USER"] || app2Prod["DATABASE_PASSWORD"] == app1Prod["DATABASE_PASSWORD"] {
		t.Fatal("two applications got the same isolated credentials")
	}
}

func TestLinkExistingPostgresFailsClosedWithoutIsolator(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newDB(t, "postgres")
	if err := f.m.LinkExisting(ctx, f.ms, f.org, db.ID, f.app.ID, "gitea", "DATABASE", "usr_x"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("no isolator: %v", err)
	}
	if links, _ := f.os.ServiceLinks(ctx, db.ID); len(links) != 0 {
		t.Fatal("a link was created despite the failed isolation")
	}
}

func TestLinkExistingRedisAllocatesDistinctIndices(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newDB(t, "redis")
	app2 := &core.Service{ID: ids.New(ids.Service), ProjectID: f.project.ID, Slug: "worker", Name: "worker", Source: core.Source{Type: core.SourceImage, Image: "a:1"}}
	if err := f.os.CreateService(ctx, app2); err != nil {
		t.Fatal(err)
	}
	if err := f.m.LinkExisting(ctx, f.ms, f.org, db.ID, f.app.ID, "cache-app", "REDIS", "usr_x"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.LinkExisting(ctx, f.ms, f.org, db.ID, app2.ID, "cache-app", "REDIS", "usr_x"); err != nil {
		t.Fatal(err)
	}
	links, err := f.os.ServiceLinks(ctx, db.ID)
	if err != nil || len(links) != 2 {
		t.Fatalf("links = %+v, %v", links, err)
	}
	if links[0].RedisDB == links[1].RedisDB || links[0].RedisDB < 1 || links[1].RedisDB < 1 {
		t.Fatalf("redis db indices = %d, %d", links[0].RedisDB, links[1].RedisDB)
	}
	app1Prod := vars(t, f.os, f.prod.ID, f.app.ID)
	dbCreds := vars(t, f.os, f.prod.ID, db.ID)
	// Redis authenticates the connection, not the logical database: the instance's own shared
	// password is reused, but the app's own allocated index, never 0 (the instance's default).
	if app1Prod["REDIS_PASSWORD"] != dbCreds["REDIS_PASSWORD"] {
		t.Fatalf("app did not get the instance's shared password: %v / %v", app1Prod, dbCreds)
	}
	if app1Prod["REDIS_DB"] == "0" || app1Prod["REDIS_DB"] == "" {
		t.Fatalf("redis db index %q", app1Prod["REDIS_DB"])
	}
	wantSuffix := "/" + app1Prod["REDIS_DB"]
	if !strings.HasSuffix(app1Prod["REDIS_URL"], wantSuffix) {
		t.Fatalf("redis url %q does not end with its own index %q", app1Prod["REDIS_URL"], wantSuffix)
	}
}

func TestLinkExistingRejectsUnsupportedKinds(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"mysql", "mongodb"} {
		f := setup(t)
		f.m.Isolator = &fakeIsolator{}
		db := f.newDB(t, kind)
		if err := f.m.LinkExisting(ctx, f.ms, f.org, db.ID, f.app.ID, "t", "P", "usr_x"); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("%s: %v", kind, err)
		}
	}
}

// TestLinkExistingLibSQLSharesTheDatabase: a libSQL server has one database and one token, so a
// bound application gets both (as an ordinary link would), with no Redis index, and a refresh
// keeps following the database's current token.
func TestLinkExistingLibSQLSharesTheDatabase(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newDB(t, "libsql")
	if err := f.m.LinkExisting(ctx, f.ms, f.org, db.ID, f.app.ID, "sluice", "SLUICE_DB", "usr_x"); err != nil {
		t.Fatal(err)
	}
	links, err := f.os.ServiceLinks(ctx, db.ID)
	if err != nil || len(links) != 1 || links[0].RedisDB != -1 || links[0].EnvPrefix != "SLUICE_DB" {
		t.Fatalf("links = %+v, %v", links, err)
	}
	app := vars(t, f.os, f.prod.ID, f.app.ID)
	dbVars := vars(t, f.os, f.prod.ID, db.ID)
	token := dbVars[LibSQLTokenKey]
	if token == "" || app[LibSQLTokenKey] != token || app["SLUICE_DB_PASSWORD"] != token {
		t.Fatal("app did not get the database's token")
	}
	if !strings.HasPrefix(app[LibSQLURLKey], "http://") || app["SLUICE_DB_URL"] != app[LibSQLURLKey] || app["SLUICE_DB_PORT"] != "8080" {
		t.Fatalf("libsql link variables: url=%q port=%q", app[LibSQLURLKey], app["SLUICE_DB_PORT"])
	}
	setVar(t, f.ms, f.org, f.prod.ID, db.ID, LibSQLTokenKey, "rotated-token")
	if err := f.m.PrepareDeploy(ctx, f.os, f.app, f.prod); err != nil {
		t.Fatal(err)
	}
	if got := vars(t, f.os, f.prod.ID, f.app.ID)[LibSQLTokenKey]; got != "rotated-token" {
		t.Fatal("bound libsql link did not follow the database's token")
	}
}

func TestLinkExistingCrossProjectIsNotFound(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.m.Isolator = &fakeIsolator{}
	db := f.newDB(t, "postgres")
	other := &core.Project{ID: ids.New(ids.Project), Slug: "q"}
	if _, err := f.os.CreateProject(ctx, other); err != nil {
		t.Fatal(err)
	}
	outside := &core.Service{ID: ids.New(ids.Service), ProjectID: other.ID, Slug: "outside", Name: "outside", Source: core.Source{Type: core.SourceImage, Image: "a:1"}}
	if err := f.os.CreateService(ctx, outside); err != nil {
		t.Fatal(err)
	}
	if err := f.m.LinkExisting(ctx, f.ms, f.org, db.ID, outside.ID, "t", "P", "usr_x"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-project bind: %v", err)
	}
}

func TestLinkExistingRejectsBindingADatabaseItself(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.m.Isolator = &fakeIsolator{}
	db := f.newDB(t, "postgres")
	other := f.newDB(t, "redis")
	if err := f.m.LinkExisting(ctx, f.ms, f.org, db.ID, other.ID, "t", "P", "usr_x"); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("binding a database to a database: %v", err)
	}
}

func TestUnbindAppDropsIsolatedDatabaseButKeepsTheBoundOne(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	iso := &fakeIsolator{}
	f.m.Isolator = iso
	db := f.newDB(t, "postgres")
	if err := f.m.LinkExisting(ctx, f.ms, f.org, db.ID, f.app.ID, "gitea", "DATABASE", "usr_x"); err != nil {
		t.Fatal(err)
	}
	has, err := f.m.HasIsolatedLinks(ctx, f.os, f.project.ID, f.app.ID)
	if err != nil || !has {
		t.Fatalf("HasIsolatedLinks = %v, %v", has, err)
	}
	removed, err := f.m.ServiceDeleting(ctx, f.os, f.app)
	if err != nil {
		t.Fatalf("unbindApp: %v", err)
	}
	if len(iso.deprovisioned) != 2 { // production + the fixture's preview
		t.Fatalf("deprovisioned %d times, want 2: %v", len(iso.deprovisioned), iso.deprovisioned)
	}
	if len(removed) != 2 {
		t.Fatalf("removed = %v", removed)
	}
	// The bound database service itself is never touched by unbinding an application.
	if _, err := f.os.Service(ctx, db.ID); err != nil {
		t.Fatalf("bound database was removed: %v", err)
	}
}

func TestServiceDeletingIgnoresOrdinaryApps(t *testing.T) {
	// unbindApp must be a cheap no-op for the overwhelming majority of deleted services, which
	// never bound anything (ServiceDeleting is called for every deleted service).
	ctx := context.Background()
	f := setup(t)
	if removed, err := f.m.ServiceDeleting(ctx, f.os, f.app); err != nil || len(removed) != 0 {
		t.Fatalf("removed = %v, %v", removed, err)
	}
	if has, err := f.m.HasIsolatedLinks(ctx, f.os, f.project.ID, f.app.ID); err != nil || has {
		t.Fatalf("HasIsolatedLinks = %v, %v", has, err)
	}
}

// TestBoundRedisLinkRefreshesOnRotation: PrepareDeploy always recomputes a bound redis link's
// variables, so a rotated shared password (the instance's own, changed here by directly editing
// the stored variable to simulate an out-of-band rotation) reaches the application again.
func TestBoundRedisLinkRefreshesOnRotation(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newDB(t, "redis")
	if err := f.m.LinkExisting(ctx, f.ms, f.org, db.ID, f.app.ID, "cache-app", "REDIS", "usr_x"); err != nil {
		t.Fatal(err)
	}
	before := vars(t, f.os, f.prod.ID, f.app.ID)
	// Simulate the instance's password rotating (never done automatically by this feature;
	// something external changed it) by overwriting its stored variable directly.
	rotated := "rotated-password-0123456789"
	setVar(t, f.ms, f.org, f.prod.ID, db.ID, "REDIS_PASSWORD", rotated)
	if err := f.m.PrepareDeploy(ctx, f.os, f.app, f.prod); err != nil {
		t.Fatal(err)
	}
	after := vars(t, f.os, f.prod.ID, f.app.ID)
	if after["REDIS_PASSWORD"] != rotated {
		t.Fatalf("link variable did not follow rotation: %v", after)
	}
	if after["REDIS_DB"] != before["REDIS_DB"] {
		t.Fatal("the allocated index changed across a refresh")
	}
	if !strings.Contains(after["REDIS_URL"], rotated) {
		t.Fatalf("redis url %q", after["REDIS_URL"])
	}
}

// TestBoundPostgresLinkKeepsItsOwnPasswordStable: unlike redis, a bound postgres link's
// isolated role is this application's alone; PrepareDeploy must never regenerate it, even
// though it always refreshes the link (to follow the bound database if it moves).
func TestBoundPostgresLinkKeepsItsOwnPasswordStable(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.m.Isolator = &fakeIsolator{}
	db := f.newDB(t, "postgres")
	if err := f.m.LinkExisting(ctx, f.ms, f.org, db.ID, f.app.ID, "gitea", "DATABASE", "usr_x"); err != nil {
		t.Fatal(err)
	}
	before := vars(t, f.os, f.prod.ID, f.app.ID)
	if err := f.m.PrepareDeploy(ctx, f.os, f.app, f.prod); err != nil {
		t.Fatal(err)
	}
	after := vars(t, f.os, f.prod.ID, f.app.ID)
	if after["DATABASE_PASSWORD"] != before["DATABASE_PASSWORD"] || after["DATABASE_USER"] != before["DATABASE_USER"] {
		t.Fatalf("isolated credentials changed across a refresh: %v -> %v", before, after)
	}
}

func TestPrefixedLinkVariablesIncludesBaseAndSplitKeys(t *testing.T) {
	c := Credentials{User: "app", Password: "pw", Database: "3"}
	got := PrefixedLinkVariables("redis", "CACHE", "db", 6379, c)
	want := map[string]string{
		"REDIS_URL": "redis://app:pw@db:6379/3", "CACHE_HOST": "db", "CACHE_PORT": "6379",
		"CACHE_USER": "app", "CACHE_PASSWORD": "pw", "CACHE_NAME": "3", "CACHE_URL": "redis://app:pw@db:6379/3", "CACHE_DB": "3",
		// A bound link has no read route of its own: the read URL is the link's one address.
		"REDIS_READ_URL": "redis://app:pw@db:6379/3",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if keys := LinkKeys("redis", "CACHE"); len(keys) != len(want) {
		t.Fatalf("LinkKeys = %v", keys)
	}
	// prefix "" is the ordinary, unprefixed shape every pre-existing link still gets: index 0,
	// exactly like every other redis URL this package has ever produced (URLAt), regardless of
	// c.Database. Only a prefixed (bound) link ever points at a different index.
	if got := PrefixedLinkVariables("redis", "", "db", 6379, c); len(got) != 2 || got["REDIS_URL"] != "redis://app:pw@db:6379/0" || got["REDIS_READ_URL"] != got["REDIS_URL"] {
		t.Fatalf("unprefixed = %v", got)
	}
}

// setVar overwrites one variable directly (bypassing the Manager), to simulate an externally
// rotated credential in a test.
func setVar(t *testing.T, st store.Store, orgID, envID, serviceID, key, value string) {
	t.Helper()
	os := st.Org(orgID)
	vs, err := os.Variables(context.Background(), envID)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vs {
		if v.ServiceID == serviceID && v.Key == key {
			v.Ciphertext = []byte(value)
			if err := os.SetVariable(context.Background(), &v); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("variable %s/%s/%s not found", envID, serviceID, key)
}

type poolModeAgents struct {
	versions map[string]string
	checked  []string
	err      error
	failed   bool
}

func (a *poolModeAgents) Send(_ context.Context, _ string, message *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	q := message.GetDatabaseControl()
	a.checked = append(a.checked, q.GetInstanceId())
	if a.err != nil {
		return nil, a.err
	}
	return &agentpb.CommandResult{Ok: !a.failed, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Position: a.versions[q.GetInstanceId()]}}}, nil
}

func TestPoolModeBindingChecksServingProxies(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newDB(t, "postgres")
	db.Source.DatabasePoolMode = "session"
	agents := &poolModeAgents{versions: map[string]string{}}
	isolator := &ControlIsolator{Store: f.ms, Agents: agents}
	if err := isolator.checkPoolMode(ctx, db, f.prod.ID, "session"); err == nil {
		t.Fatal("accepted missing proxy")
	}
	for _, id := range []string{"first", "second"} {
		if err := f.os.CreateInstance(ctx, &core.Instance{ID: id, ServiceID: db.ID, EnvironmentID: f.prod.ID, Member: ProxyMember, State: core.InstanceHealthy, Weight: 100}); err != nil {
			t.Fatal(err)
		}
		agents.versions[id] = ServiceProxyConfigVersion(db)
	}
	if err := isolator.checkPoolMode(ctx, db, f.prod.ID, "session"); err != nil {
		t.Fatal(err)
	}
	agents.versions["second"] = ProxyConfigVersion("postgres")
	if err := isolator.checkPoolMode(ctx, db, f.prod.ID, "session"); err == nil {
		t.Fatal("accepted a saved setting with a stale transaction proxy")
	}
}

func TestProvisionPoolModeRequirement(t *testing.T) {
	for _, tt := range []struct {
		name, saved, required, deployed        string
		proxy, failed, transportError, wantErr bool
	}{
		{name: "unspecified accepts saved session without proxy", saved: "session"},
		{name: "unspecified accepts saved transaction without proxy", saved: "transaction"},
		{name: "unspecified accepts stale session proxy", saved: "session", deployed: "transaction", proxy: true},
		{name: "required transaction checks empty saved mode", required: "transaction", deployed: "session", proxy: true, wantErr: true},
		{name: "required transaction accepts empty saved mode", required: "transaction", deployed: "transaction", proxy: true},
		{name: "required transaction rejects missing proxy", required: "transaction", wantErr: true},
		{name: "required session rejects missing proxy", saved: "session", required: "session", wantErr: true},
		{name: "required session rejects stale proxy", saved: "session", required: "session", deployed: "transaction", proxy: true, wantErr: true},
		{name: "required session accepts deployed mode", saved: "session", required: "session", deployed: "session", proxy: true},
		{name: "required mode rejects saved mismatch", required: "session", deployed: "session", proxy: true, wantErr: true},
		{name: "required mode rejects agent failure", required: "transaction", deployed: "transaction", proxy: true, failed: true, wantErr: true},
		{name: "required mode rejects transport error", required: "transaction", deployed: "transaction", proxy: true, transportError: true, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			f := setup(t)
			db := f.newDB(t, "postgres")
			db.Source.DatabasePoolMode = tt.saved
			primary := &core.Instance{ID: "primary", ServiceID: db.ID, EnvironmentID: f.prod.ID, NodeID: "node", ContainerID: "primary-container", State: core.InstanceHealthy, Weight: 100}
			if err := f.os.CreateInstance(ctx, primary); err != nil {
				t.Fatal(err)
			}
			agents := &poolModeAgents{versions: map[string]string{}, failed: tt.failed}
			if tt.transportError {
				agents.err = errors.New("agent disconnected")
			}
			if tt.proxy {
				if err := f.os.CreateInstance(ctx, &core.Instance{ID: "proxy", ServiceID: db.ID, EnvironmentID: f.prod.ID, Member: ProxyMember, State: core.InstanceHealthy, Weight: 100}); err != nil {
					t.Fatal(err)
				}
				deployed := *db
				deployed.Source.DatabasePoolMode = tt.deployed
				agents.versions["proxy"] = ServiceProxyConfigVersion(&deployed)
			}
			isolator := &ControlIsolator{Store: f.ms, Agents: agents}
			err := isolator.Provision(ctx, db, f.prod.ID, "t_app_abcdef", "password", tt.required)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Provision error = %v, wantErr %v", err, tt.wantErr)
			}
			provisioned := false
			for _, id := range agents.checked {
				if id == "primary" {
					provisioned = true
				}
				if tt.required == "" && id == "proxy" {
					t.Fatal("checked proxy without a template requirement")
				}
			}
			if provisioned == tt.wantErr {
				t.Fatalf("provisioned = %v, want %v", provisioned, !tt.wantErr)
			}
		})
	}
}

func TestExistingPostgresPreviewHosts(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(map[bool]string{false: "deleted preview", true: "active preview"}[active], func(t *testing.T) {
			ctx := context.Background()
			f := setup(t)
			if !active {
				f.preview.Status = core.EnvDeleted
				if err := f.os.UpdateEnvironment(ctx, f.preview); err != nil {
					t.Fatal(err)
				}
			}
			db := f.newDB(t, "postgres")
			f.m.Isolator = &ControlIsolator{Store: f.ms, Agents: &poolModeAgents{}}
			if err := f.os.CreateInstance(ctx, &core.Instance{ID: "primary", ServiceID: db.ID, EnvironmentID: f.prod.ID, NodeID: "node", ContainerID: "container", State: core.InstanceHealthy, Weight: 100}); err != nil {
				t.Fatal(err)
			}
			p, err := f.m.PrepareLinkExistingPostgres(ctx, f.ms, f.org, db.ID, "app", "")
			if active {
				var conflict *LinkConflictError
				if !errors.As(err, &conflict) || !strings.Contains(conflict.Message, "no running primary") {
					t.Fatalf("missing preview primary must fail clearly: %v", err)
				}
			} else if err != nil || len(p.envIDs) != 1 || p.envIDs[0] != f.prod.ID {
				t.Fatalf("unused preview blocked production: %v", err)
			}
		})
	}
}

// lostIsolator fails after the node may have started, like a timed-out agent call.
type lostIsolator struct {
	fakeIsolator
	failEnv string
	err     error
	onFail  func()
}

func (f *lostIsolator) Provision(ctx context.Context, db *core.Service, envID, name, password, mode string) error {
	if envID == f.failEnv {
		f.onFail()
		return f.err
	}
	return f.fakeIsolator.Provision(ctx, db, envID, name, password, mode)
}

func (f *lostIsolator) Deprovision(ctx context.Context, db *core.Service, envID, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return f.fakeIsolator.Deprovision(ctx, db, envID, name)
}

func TestFailedPostgresBindUndoesEveryHostItReached(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want int // hosts undone
	}{
		"lost answer":  {err: context.DeadlineExceeded, want: 2},
		"nothing sent": {err: &LinkConflictError{Message: "no running primary"}, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := setup(t)
			db := f.newDB(t, "postgres")
			_, hosts, _, _, _, err := linkExistingHosts(ctx, f.os, db)
			if err != nil || len(hosts) != 2 {
				t.Fatalf("hosts = %d, %v; want 2", len(hosts), err)
			}
			iso := &lostIsolator{failEnv: hosts[1].ID, err: tc.err, onFail: cancel}
			f.m.Isolator = iso
			if _, err := f.m.PrepareLinkExistingPostgres(ctx, f.ms, f.org, db.ID, "app", ""); !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if len(iso.deprovisioned) != tc.want {
				t.Fatalf("undone on %v, want %d hosts", iso.deprovisioned, tc.want)
			}
		})
	}
}
