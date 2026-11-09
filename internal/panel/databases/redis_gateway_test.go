package databases

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

func backendAddrs(e *agentpb.EnvDatabase) []string {
	var out []string
	for _, b := range e.GetBackends() {
		out = append(out, b.GetAddr())
	}
	return out
}

// A shared replicated Redis without proxies (forwarder mode): the preview gateway of the same
// project lists every member, the recorded primary first, with probe credentials derived from
// the scope copy's password; with a proxy it is today's proxy list without a probe. Another
// project's preview gets nothing.
func TestSharedRedisForwarderGateway(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	db := f.newDB(t, "redis", f.app.ID)
	scope := f.scopeID()
	for _, m := range []core.DBMember{{ServiceID: db.ID, EnvironmentID: scope, Ordinal: 0, NodeID: "node1", Role: core.DBReplica},
		{ServiceID: db.ID, EnvironmentID: scope, Ordinal: 1, NodeID: "node2", Role: core.DBPrimary},
		{ServiceID: db.ID, EnvironmentID: scope, Ordinal: 2, NodeID: "node3", Role: core.DBReplica}} {
		if err := f.os.PutDBMember(ctx, &m); err != nil {
			t.Fatal(err)
		}
	}
	healthy(t, f.os, db, scope, "node1", "100.64.0.1:32000", 0)
	healthy(t, f.os, db, scope, "node2", "100.64.0.2:32001", 1)
	healthy(t, f.os, db, scope, "node3", "100.64.0.3:32002", 2)
	es, err := f.m.EnvDatabases(ctx, f.org, f.project.ID, f.preview.ID)
	if err != nil || len(es) != 1 {
		t.Fatalf("entries %v %v", es, err)
	}
	e := es[0]
	if got := memberAddrs(e); !slices.Equal(got, []string{"100.64.0.2:32001", "100.64.0.1:32000", "100.64.0.3:32002"}) {
		t.Fatalf("members %v", got)
	}
	// An agent that predates redis_members dials the recorded primary only, never a replica.
	if got := backendAddrs(e); !slices.Equal(got, []string{"100.64.0.2:32001"}) {
		t.Fatalf("backends %v", got)
	}
	pw := vars(t, f.os, scope, db.ID)["REDIS_PASSWORD"]
	if pw == "" || e.GetRedisProbe().GetUser() != core.RedisProbeUser || e.GetRedisProbe().GetPassword() != core.RedisProbePassword(pw) {
		t.Fatalf("probe %v", e.GetRedisProbe())
	}
	if e.GetWritablePrimaryOnly() {
		t.Fatal("redis marked writable_primary_only")
	}

	// Another project's preview never sees it.
	other := &core.Project{ID: ids.New(ids.Project), Slug: "other"}
	if _, err := f.os.CreateProject(ctx, other); err != nil {
		t.Fatal(err)
	}
	opr := &core.Environment{ID: ids.New(ids.Environment), ProjectID: other.ID, Kind: core.EnvPreview, Name: "pr-9", Status: core.EnvActive}
	if err := f.os.CreateEnvironment(ctx, opr); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.m.EnvDatabases(ctx, f.org, other.ID, opr.ID); len(got) != 0 {
		t.Fatalf("another project's preview reaches the database: %v", got)
	}

	// A live proxy: today's entry (the proxy, no probe).
	healthy(t, f.os, db, scope, "node1", "100.64.0.1:32100", ProxyMember)
	es, _ = f.m.EnvDatabases(ctx, f.org, f.project.ID, f.preview.ID)
	if got := backendAddrs(es[0]); !slices.Equal(got, []string{"100.64.0.1:32100"}) || es[0].GetRedisProbe() != nil {
		t.Fatalf("with a proxy: %v %v", got, es[0].GetRedisProbe())
	}
}

// Org sharing: another project is denied until the owner shares, gets the members with the probe
// while shared and linked, and loses the entry (the agent then closes its connections) once the
// link goes and the database is unshared.
func TestOrgSharedRedisForwarderGateway(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	f.m.Isolator, f.m.Push = &fakeIsolator{}, &pushes{}
	db := f.newDB(t, "redis", f.app.ID)
	bProd, _, api := f.otherProject(t)
	for _, m := range []core.DBMember{{ServiceID: db.ID, EnvironmentID: f.prod.ID, Ordinal: 0, NodeID: "node1", Role: core.DBPrimary},
		{ServiceID: db.ID, EnvironmentID: f.prod.ID, Ordinal: 1, NodeID: "node2", Role: core.DBReplica}} {
		if err := f.os.PutDBMember(ctx, &m); err != nil {
			t.Fatal(err)
		}
	}
	healthy(t, f.os, db, f.prod.ID, "node2", "100.64.0.2:32001", 1)
	healthy(t, f.os, db, f.prod.ID, "node1", "100.64.0.1:32000", 0)

	if err := f.m.Link(ctx, f.org, db.ID, api.ID, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("linked before sharing: %v", err)
	}
	if es, _ := f.m.EnvDatabases(ctx, f.org, bProd.ProjectID, bProd.ID); len(es) != 0 {
		t.Fatalf("entry before sharing: %v", es)
	}
	if _, err := f.m.Share(ctx, f.org, db.ID, "usr_owner"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Link(ctx, f.org, db.ID, api.ID, ""); err != nil {
		t.Fatal(err)
	}
	es, err := f.m.EnvDatabases(ctx, f.org, bProd.ProjectID, bProd.ID)
	if err != nil || len(es) != 1 {
		t.Fatalf("entries %v %v", es, err)
	}
	if got := memberAddrs(es[0]); !slices.Equal(got, []string{"100.64.0.1:32000", "100.64.0.2:32001"}) {
		t.Fatalf("members %v", got)
	}
	if got := backendAddrs(es[0]); !slices.Equal(got, []string{"100.64.0.1:32000"}) {
		t.Fatalf("backends %v", got)
	}
	if pw := vars(t, f.os, f.prod.ID, db.ID)["REDIS_PASSWORD"]; es[0].GetRedisProbe().GetPassword() != core.RedisProbePassword(pw) {
		t.Fatal("probe not derived from the production password")
	}
	if _, err := f.m.ServiceDeleting(ctx, f.os, api); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Unshare(ctx, f.org, db.ID); err != nil {
		t.Fatal(err)
	}
	if es, _ := f.m.EnvDatabases(ctx, f.org, bProd.ProjectID, bProd.ID); len(es) != 0 {
		t.Fatalf("entry after unsharing: %v", es)
	}
}

// Draining the proxies outside a deployment re-pushes the previews that reach the shared copy.
func TestBackendsChangedPushesGateways(t *testing.T) {
	f := setup(t)
	p := &pushes{}
	f.m.Push = p
	db := f.newDB(t, "redis", f.app.ID)
	scope, err := f.os.Environment(context.Background(), f.scopeID())
	if err != nil {
		t.Fatal(err)
	}
	p.take()
	f.m.BackendsChanged(f.org, *db, *scope)
	if got := p.take(); !slices.Contains(got, f.preview.ID) {
		t.Fatalf("pushed %v", got)
	}
}

func memberAddrs(e *agentpb.EnvDatabase) []string {
	var out []string
	for _, b := range e.GetRedisMembers() {
		out = append(out, b.GetAddr())
	}
	return out
}
