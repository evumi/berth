package databases

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

type pushes struct {
	mu   sync.Mutex
	envs []string
}

func (p *pushes) EnvChanged(_, envID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.envs = append(p.envs, envID)
}

func (p *pushes) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.envs
	p.envs = nil
	slices.Sort(out)
	return slices.Compact(out)
}

func (f *fixture) scopeID() string { return "env_resources_" + f.project.ID }

func (f *fixture) newPreview(t *testing.T, name string) *core.Environment {
	t.Helper()
	e := &core.Environment{ID: ids.New(ids.Environment), ProjectID: f.project.ID, Kind: core.EnvPreview, Name: name, Status: core.EnvActive}
	if err := f.os.CreateEnvironment(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	return e
}

func healthy(t *testing.T, os store.OrgStore, db *core.Service, envID, node, addr string, member int) {
	t.Helper()
	in := &core.Instance{ID: ids.New(ids.Instance), ServiceID: db.ID, EnvironmentID: envID, NodeID: node, BackendAddr: addr,
		State: core.InstanceHealthy, Weight: 100, Member: member}
	if err := os.CreateInstance(context.Background(), in); err != nil {
		t.Fatal(err)
	}
}

// Each kind: one copy in the scope with its own credentials; every pull request preview's link
// variables point at it through the gateway hostname, never at production or at the preview.
func TestSharedPreviewCreateAndLink(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"postgres", "mysql", "redis", "mongodb", "libsql"} {
		t.Run(kind, func(t *testing.T) {
			f := setup(t)
			pr2 := f.newPreview(t, "pr-2")
			db := f.newDB(t, kind, f.app.ID)
			pd, err := f.os.PreviewDatabase(ctx, db.ID)
			if err != nil || pd.Mode != store.PreviewDatabaseShared || pd.GatewayPort != store.PreviewGatewayPortFirst {
				t.Fatalf("mode %+v %v", pd, err)
			}
			prodDB, scopeDB := vars(t, f.os, f.prod.ID, db.ID), vars(t, f.os, f.scopeID(), db.ID)
			pw := credentialKey(kind)
			if scopeDB[pw] == "" || scopeDB[pw] == prodDB[pw] {
				t.Fatalf("scope credentials %v / production %v", scopeDB, prodDB)
			}
			if len(vars(t, f.os, f.preview.ID, db.ID)) != 0 {
				t.Fatal("a pull request preview got its own copy's credentials")
			}
			key := kinds[kind].URLKey
			a1, a2 := vars(t, f.os, f.preview.ID, f.app.ID), vars(t, f.os, pr2.ID, f.app.ID)
			host := GatewayHost(db.ID, f.scopeID()) + ":7310"
			if !strings.Contains(a1[key], host) || a1[key] != a2[key] {
				t.Fatalf("previews do not share %s: %q / %q", key, a1[key], a2[key])
			}
			if strings.Contains(a1[key], prodDB[pw]) || strings.Contains(a1[key], core.ServiceHostname(db.ID, f.prod.ID)) {
				t.Fatalf("preview reaches production: %q", a1[key])
			}
			if kind == "mongodb" && !strings.Contains(a1[key], "directConnection=true") {
				t.Fatalf("mongodb would discover the replica set past the gateway: %q", a1[key])
			}
			if kind == "libsql" && a1[LibSQLTokenKey] != scopeDB[LibSQLTokenKey] {
				t.Fatal("libSQL token is not the scope's")
			}
			if p := vars(t, f.os, f.prod.ID, f.app.ID)[key]; !strings.Contains(p, core.ServiceHostname(db.ID, f.prod.ID)) {
				t.Fatalf("production link %q", p)
			}
			// The database never deploys into a pull request; deploying the app there queues the
			// scope's copy instead.
			if err := f.m.PrepareDeploy(ctx, f.os, db, f.preview); !errors.Is(err, core.ErrConflict) {
				t.Fatalf("shared database prepared in a pull request: %v", err)
			}
			if err := f.m.PrepareDeploy(ctx, f.os, f.app, f.preview); err != nil {
				t.Fatal(err)
			}
			ds, _ := f.os.Deployments(ctx, db.ID, f.scopeID(), 5)
			if len(ds) != 1 || ds[0].Status != core.DeployQueued {
				t.Fatalf("scope deployments %+v", ds)
			}
			if err := f.m.PrepareDeploy(ctx, f.os, f.app, pr2); err != nil {
				t.Fatal(err)
			}
			if ds, _ = f.os.Deployments(ctx, db.ID, f.scopeID(), 5); len(ds) != 1 {
				t.Fatalf("a second preview queued a second scope copy: %d", len(ds))
			}
		})
	}
}

// Only pull request previews of the database's own project get a gateway entry.
func TestSharedPreviewEnvDatabasesIsolation(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newDB(t, "postgres", f.app.ID)
	healthy(t, f.os, db, f.scopeID(), "node1", "100.64.0.2:32001", 0)
	healthy(t, f.os, db, f.prod.ID, "node1", "100.64.0.2:32002", 0)

	got, err := f.m.EnvDatabases(ctx, f.org, f.project.ID, f.preview.ID)
	if err != nil || len(got) != 1 {
		t.Fatalf("preview entries %v %v", got, err)
	}
	e := got[0]
	if e.GetPort() != 7310 || e.GetResourceEnvironmentId() != f.scopeID() || len(e.GetBackends()) != 1 || e.GetBackends()[0].GetAddr() != "100.64.0.2:32001" {
		t.Fatalf("entry %v", e)
	}
	for name, envID := range map[string]string{"production": f.prod.ID, "scope": f.scopeID()} {
		if got, err := f.m.EnvDatabases(ctx, f.org, f.project.ID, envID); err != nil || len(got) != 0 {
			t.Fatalf("%s got a gateway: %v %v", name, got, err)
		}
	}
	// The wrong project for the environment, another project's preview, another org.
	if got, _ := f.m.EnvDatabases(ctx, f.org, "prj_other", f.preview.ID); len(got) != 0 {
		t.Fatal("entry under another project id")
	}
	other := &core.Project{ID: ids.New(ids.Project), Slug: "other"}
	if _, err := f.os.CreateProject(ctx, other); err != nil {
		t.Fatal(err)
	}
	opr := &core.Environment{ID: ids.New(ids.Environment), ProjectID: other.ID, Kind: core.EnvPreview, Name: "pr-9", Status: core.EnvActive}
	if err := f.os.CreateEnvironment(ctx, opr); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.m.EnvDatabases(ctx, f.org, other.ID, opr.ID); len(got) != 0 {
		t.Fatalf("another project's preview reaches this one's database: %v", got)
	}
	u := &core.User{ID: ids.New(ids.User), Email: "b@example.com"}
	_ = f.ms.System().CreateUser(ctx, u)
	ob := &core.Org{ID: ids.New(ids.Org), Slug: "b"}
	if err := f.ms.System().CreateOrg(ctx, ob, u.ID, &core.OrgKey{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.m.EnvDatabases(ctx, ob.ID, f.project.ID, f.preview.ID); len(got) != 0 {
		t.Fatal("another org reads the gateway entries")
	}
	if hs, _ := f.m.EnvDatabaseHosts(ctx, ob.ID, f.preview.ID); len(hs) != 0 {
		t.Fatal("another org gets database hosts")
	}
	hs, err := f.m.EnvDatabaseHosts(ctx, f.org, f.preview.ID)
	if err != nil || len(hs) != 1 || hs[0] != GatewayHost(db.ID, f.scopeID()) {
		t.Fatalf("hosts %v %v", hs, err)
	}
	// An unlinked shared database has no gateway; a per-environment one never does.
	f.newDB(t, "redis")
	f.newEnvDB(t, "mysql", f.app.ID)
	if got, _ := f.m.EnvDatabases(ctx, f.org, f.project.ID, f.preview.ID); len(got) != 1 {
		t.Fatalf("entries %v", got)
	}
}

// The gateway forwards to the scope's proxies when a cluster has them, else to its single
// primary; never to a replica, and to nothing while a promotion is unconfirmed.
func TestSharedPreviewGatewayBackends(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newDB(t, "postgres")
	scope := f.scopeID()
	member := func(ord int, role core.DBRole, pending bool) {
		if err := f.os.PutDBMember(ctx, &core.DBMember{ServiceID: db.ID, EnvironmentID: scope, Ordinal: ord, NodeID: "node1", Role: role, PromotionPending: pending}); err != nil {
			t.Fatal(err)
		}
	}
	addrs := func() []string {
		bs, err := GatewayBackends(ctx, f.os, db, scope)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, b := range bs {
			out = append(out, b.GetAddr())
		}
		return out
	}
	healthy(t, f.os, db, scope, "node1", "100.64.0.2:32000", 0)
	healthy(t, f.os, db, scope, "node2", "100.64.0.3:32001", 1)
	// Not yet a cluster: the single copy is member 0.
	if got := addrs(); !slices.Equal(got, []string{"100.64.0.2:32000"}) {
		t.Fatalf("single copy %v", got)
	}
	member(0, core.DBReplica, false)
	member(1, core.DBPrimary, false)
	if got := addrs(); !slices.Equal(got, []string{"100.64.0.3:32001"}) {
		t.Fatalf("after failover %v", got)
	}
	member(1, core.DBPrimary, true) // promotion not confirmed (the store refuses two primaries)
	if got := addrs(); len(got) != 0 {
		t.Fatalf("pending promotion %v", got)
	}
	member(1, core.DBPrimary, false)
	healthy(t, f.os, db, scope, "node1", "100.64.0.2:32010", ProxyMember)
	healthy(t, f.os, db, scope, "node2", "100.64.0.3:32011", ProxyMember)
	if got := addrs(); !slices.Equal(got, []string{"100.64.0.2:32010", "100.64.0.3:32011"}) {
		t.Fatalf("proxies %v", got)
	}
	// MongoDB has no proxy: the primary member.
	mg := f.newDB(t, "mongodb")
	healthy(t, f.os, mg, scope, "node1", "100.64.0.2:32020", 0)
	healthy(t, f.os, mg, scope, "node2", "100.64.0.3:32021", 1)
	if err := f.os.PutDBMember(ctx, &core.DBMember{ServiceID: mg.ID, EnvironmentID: scope, Ordinal: 0, NodeID: "node1", Role: core.DBReplica}); err != nil {
		t.Fatal(err)
	}
	if err := f.os.PutDBMember(ctx, &core.DBMember{ServiceID: mg.ID, EnvironmentID: scope, Ordinal: 1, NodeID: "node2", Role: core.DBPrimary}); err != nil {
		t.Fatal(err)
	}
	// MongoDB has no proxy and elects on its own: every member, the recorded primary first; the
	// agent forwards only to the one that reports itself the writable primary.
	bs, _ := GatewayBackends(ctx, f.os, mg, scope)
	if len(bs) != 2 || bs[0].GetAddr() != "100.64.0.3:32021" || bs[1].GetAddr() != "100.64.0.2:32020" {
		t.Fatalf("mongodb %v", bs)
	}
	if err := f.m.Link(ctx, f.org, mg.ID, f.app.ID, ""); err != nil {
		t.Fatal(err)
	}
	es, err := f.m.EnvDatabases(ctx, f.org, f.project.ID, f.preview.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		if e.GetWritablePrimaryOnly() != (e.GetServiceId() == mg.ID) {
			t.Fatalf("writable_primary_only on %s: %v", e.GetServiceId(), e.GetWritablePrimaryOnly())
		}
	}
}

// Switching an existing (per-environment) database to shared and back rewrites only the link
// variables the previous mode set, keeps hand-edited ones, and keeps every preview's own copy's
// credentials (nothing is deleted or merged).
func TestSetPreviewMode(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	p := &pushes{}
	f.m.Push = p
	db := f.newEnvDB(t, "postgres", f.app.ID)
	pr2 := f.newPreview(t, "pr-2")
	if err := f.m.PrepareDeploy(ctx, f.os, f.app, pr2); err != nil {
		t.Fatal(err)
	}
	ownDB := vars(t, f.os, f.preview.ID, db.ID)
	prodApp := vars(t, f.os, f.prod.ID, f.app.ID)
	// pr-2's app variable was edited by hand.
	if err := f.m.setVars(ctx, f.os, pr2, f.app.ID, map[string]string{"POSTGRES_URL": "postgres://mine"}, ""); err != nil {
		t.Fatal(err)
	}
	p.take()
	res, err := f.m.SetPreviewMode(ctx, f.org, db.ID, store.PreviewDatabaseShared, "usr_owner")
	if err != nil {
		t.Fatal(err)
	}
	if res.Previous != store.PreviewDatabaseEnvironment || res.GatewayPort != 7310 || !res.ScopeQueued ||
		!slices.Equal(res.Rewritten, []string{f.app.ID + "/" + f.preview.ID}) || !slices.Equal(res.Customized, []string{f.app.ID + "/" + pr2.ID}) {
		t.Fatalf("change %+v", res)
	}
	if got := p.take(); !slices.Contains(got, f.preview.ID) || !slices.Contains(got, pr2.ID) || slices.Contains(got, f.prod.ID) {
		t.Fatalf("pushed %v", got)
	}
	shared := vars(t, f.os, f.preview.ID, f.app.ID)["POSTGRES_URL"]
	if !strings.Contains(shared, GatewayHost(db.ID, f.scopeID())+":7310") {
		t.Fatalf("rewritten %q", shared)
	}
	if vars(t, f.os, pr2.ID, f.app.ID)["POSTGRES_URL"] != "postgres://mine" {
		t.Fatal("a customized variable was overwritten")
	}
	if !mapsEqual(vars(t, f.os, f.prod.ID, f.app.ID), prodApp) {
		t.Fatal("production changed")
	}
	if !mapsEqual(vars(t, f.os, f.preview.ID, db.ID), ownDB) {
		t.Fatal("the preview's own copy's credentials changed")
	}
	// The same mode again changes nothing.
	again, err := f.m.SetPreviewMode(ctx, f.org, db.ID, store.PreviewDatabaseShared, "")
	if err != nil || len(again.Rewritten) != 0 || again.ScopeQueued {
		t.Fatalf("repeat %+v %v", again, err)
	}
	back, err := f.m.SetPreviewMode(ctx, f.org, db.ID, store.PreviewDatabaseEnvironment, "")
	if err != nil {
		t.Fatal(err)
	}
	if back.GatewayPort != 7310 || !slices.Contains(back.Rewritten, f.app.ID+"/"+f.preview.ID) {
		t.Fatalf("back %+v", back)
	}
	// Each linked preview gets its own copy queued again (none was running while shared).
	if !slices.Equal(back.PreviewsQueued, sortedIDs(f.preview.ID, pr2.ID)) {
		t.Fatalf("previews queued %v", back.PreviewsQueued)
	}
	for _, e := range []string{f.preview.ID, pr2.ID} {
		if ds, _ := f.os.Deployments(ctx, db.ID, e, 5); len(ds) != 1 || ds[0].Status != core.DeployQueued {
			t.Fatalf("preview %s deployments %+v", e, ds)
		}
	}
	if ds, _ := f.os.Deployments(ctx, db.ID, f.prod.ID, 5); len(ds) != 0 {
		t.Fatalf("production redeployed: %+v", ds)
	}
	if u := vars(t, f.os, f.preview.ID, f.app.ID)["POSTGRES_URL"]; !strings.Contains(u, ownDB["POSTGRES_PASSWORD"]) {
		t.Fatalf("switching back did not reuse the preview's own copy: %q", u)
	}
	if len(vars(t, f.os, f.scopeID(), db.ID)) == 0 {
		t.Fatal("the scope's credentials were removed")
	}
	if _, err := f.m.SetPreviewMode(ctx, f.org, db.ID, "merged", ""); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("unknown mode: %v", err)
	}
	if _, err := f.m.SetPreviewMode(ctx, f.org, f.app.ID, store.PreviewDatabaseShared, ""); !errors.Is(err, ErrNotDatabase) {
		t.Fatalf("app: %v", err)
	}
}

// A preview whose per-environment link names its short DNS namespace (environment DNS codes)
// is still recognised as that mode's value: switching to shared rewrites it, and switching back
// issues the hostname serviceaddress chooses, never a customized one.
func TestSetPreviewModeShortHostnames(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newEnvDB(t, "postgres", f.app.ID)
	pr := &core.Environment{ID: ids.New(ids.Environment), ProjectID: f.project.ID, Kind: core.EnvPreview, Name: "pr-7", Status: core.EnvActive, DNSCode: "abcdef"}
	if err := f.os.CreateEnvironment(ctx, pr); err != nil {
		t.Fatal(err)
	}
	if err := f.m.PrepareDeploy(ctx, f.os, f.app, pr); err != nil {
		t.Fatal(err)
	}
	short := pr.ServiceHostname(db.ID)
	if u := vars(t, f.os, pr.ID, f.app.ID)["POSTGRES_URL"]; !strings.Contains(u, short) {
		t.Fatalf("per-environment link %q, want %s", u, short)
	}
	res, err := f.m.SetPreviewMode(ctx, f.org, db.ID, store.PreviewDatabaseShared, "")
	if err != nil {
		t.Fatal(err)
	}
	ref := f.app.ID + "/" + pr.ID
	if !slices.Contains(res.Rewritten, ref) || slices.Contains(res.Customized, ref) {
		t.Fatalf("short-name link not recognised: %+v", res)
	}
	if u := vars(t, f.os, pr.ID, f.app.ID)["POSTGRES_URL"]; !strings.Contains(u, GatewayHost(db.ID, f.scopeID())) {
		t.Fatalf("shared link %q", u)
	}
	if _, err := f.m.SetPreviewMode(ctx, f.org, db.ID, store.PreviewDatabaseEnvironment, ""); err != nil {
		t.Fatal(err)
	}
	if u := vars(t, f.os, pr.ID, f.app.ID)["POSTGRES_URL"]; !strings.Contains(u, short) {
		t.Fatalf("switched back to %q", u)
	}
}

func TestSetPreviewModeCrossTenant(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newEnvDB(t, "redis", f.app.ID)
	u := &core.User{ID: ids.New(ids.User), Email: "b@example.com"}
	_ = f.ms.System().CreateUser(ctx, u)
	ob := &core.Org{ID: ids.New(ids.Org), Slug: "b"}
	if err := f.ms.System().CreateOrg(ctx, ob, u.ID, &core.OrgKey{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.SetPreviewMode(ctx, ob.ID, db.ID, store.PreviewDatabaseShared, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org switched the database: %v", err)
	}
	if pd, _ := f.os.PreviewDatabase(ctx, db.ID); pd.Mode != store.PreviewDatabaseEnvironment {
		t.Fatalf("mode %+v", pd)
	}
}

// An external port published in the gateway range before it was reserved (any org) is never
// handed out as a gateway port: Docker publishes on every address, the bridge gateway included.
func TestSharedPreviewGatewayPortSkipsExternalPorts(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	old := f.newEnvDB(t, "postgres") // reserves 7310 for itself
	if err := f.os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: old.ID, Enabled: true, RequestedPort: 7311, Port: 7311, NodeID: "node1"}); err != nil {
		t.Fatal(err)
	}
	db := f.newDB(t, "redis", f.app.ID)
	if pd, err := f.os.PreviewDatabase(ctx, db.ID); err != nil || pd.GatewayPort != 7312 {
		t.Fatalf("gateway port %+v %v", pd, err)
	}
}

// Linking and unlinking a shared database re-pushes the previews' gateways; a per-environment
// database pushes nothing.
func TestSharedPreviewLinkPushes(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	p := &pushes{}
	f.m.Push = p
	db := f.newDB(t, "redis")
	env := f.newEnvDB(t, "mysql")
	p.take()
	if err := f.m.Link(ctx, f.org, env.ID, f.app.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got := p.take(); len(got) != 0 {
		t.Fatalf("per-environment link pushed %v", got)
	}
	if err := f.m.Link(ctx, f.org, db.ID, f.app.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got := p.take(); !slices.Equal(got, []string{f.preview.ID}) {
		t.Fatalf("link pushed %v", got)
	}
	if err := f.m.Unlink(ctx, f.org, db.ID, f.app.ID); err != nil {
		t.Fatal(err)
	}
	if got := p.take(); !slices.Equal(got, []string{f.preview.ID}) {
		t.Fatalf("unlink pushed %v", got)
	}
	// Deleting it removes the previews' gateway right away.
	if err := f.os.MarkServiceDeleting(ctx, db.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.ServiceDeleting(ctx, f.os, db); err != nil {
		t.Fatal(err)
	}
	if got := p.take(); !slices.Equal(got, []string{f.preview.ID}) {
		t.Fatalf("delete pushed %v", got)
	}
}

func sortedIDs(ids ...string) []string {
	slices.Sort(ids)
	return ids
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// A D2 deployment moves the address Workers reach it at: every environment of the project is
// pushed at once instead of at the next full sync.
func TestD2DeploymentPushesTheProject(t *testing.T) {
	f := setup(t)
	p := &pushes{}
	f.m.Push = p
	d2 := core.Service{ProjectID: f.project.ID, Platform: core.PlatformD2, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"}}
	f.m.DeploymentFinished(f.org, core.Deployment{}, d2, *f.prod, core.DeployLive, "")
	got := p.take()
	if !slices.Contains(got, f.prod.ID) || !slices.Contains(got, f.preview.ID) {
		t.Fatalf("pushed %v, want production and the preview", got)
	}
}
