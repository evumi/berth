package api

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// memberAgent answers DatabaseControl status (primary for primaryCtr) and browsing.
type memberAgent struct {
	mu         sync.Mutex
	primaryCtr string
	browsed    string
	status     []string
}

func (a *memberAgent) Send(ctx context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if q := m.GetDatabaseControl(); q != nil {
		a.mu.Lock()
		a.status = append(a.status, q.GetOp()+"@"+q.GetContainerId())
		a.mu.Unlock()
		role := "replica"
		if q.GetContainerId() == a.primaryCtr {
			role = "primary"
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Role: role, Ready: true, Lag: 7}}}, nil
	}
	a.browsed = m.GetDatabaseBrowse().GetContainerId()
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DatabaseBrowse{DatabaseBrowse: &agentpb.DatabaseBrowseResult{Json: []byte(`{"columns":[],"rows":[]}`)}}}, nil
}

func TestDatabaseMembers(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	base := "/orgs/" + w.orgA
	var db databaseView
	w.owner.must(201, "POST", base+"/projects/"+w.project+"/services", map[string]any{"name": "pg", "source": map[string]any{"type": "database", "database_kind": "postgres"}}, &db)
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Trigger: "manual", Status: core.DeployLive}
	must(t, os.CreateDeployment(ctx, dep))
	// Newest first in the old picker: the proxy and the replica are newer than the primary.
	for i, in := range []core.Instance{
		{Member: 1, ContainerID: "ctr-m1"},
		{Member: databases.ProxyMember, ContainerID: "ctr-proxy"},
		{Member: 0, ContainerID: "ctr-m0"},
	} {
		in.DeploymentID, in.NodeID, in.State, in.CreatedAt = dep.ID, "node-a", core.InstanceHealthy, time.Now().Add(-time.Duration(i)*time.Minute)
		must(t, os.CreateInstance(ctx, &in))
	}
	for o, r := range []core.DBRole{core.DBPrimary, core.DBReplica} {
		must(t, os.PutDBMember(ctx, &core.DBMember{OrgID: w.orgA, ServiceID: db.ID, EnvironmentID: w.prod, Ordinal: o, NodeID: "node-a", Role: r}))
	}
	a := &memberAgent{primaryCtr: "ctr-m0"}
	h.s.d.DatabaseAgent = a

	var res struct {
		Items   []dbMemberView `json:"items"`
		LagUnit string         `json:"lag_unit"`
	}
	w.owner.must(200, "GET", base+"/services/"+db.ID+"/members", nil, &res)
	if len(res.Items) != 2 || res.LagUnit != "bytes" {
		t.Fatalf("members %+v", res)
	}
	for _, m := range res.Items {
		want := map[int]string{0: "primary", 1: "replica"}[m.Ordinal]
		if string(m.Role) != want || m.Live == nil || m.Live.Role != want || !m.Live.Ready || m.Live.Lag != 7 || m.InstanceID == "" {
			t.Fatalf("member %+v", m)
		}
	}
	for _, s := range a.status {
		if s == "status@ctr-proxy" {
			t.Fatal("the proxy was asked for a member status")
		}
	}

	var insts struct {
		Items []instanceView `json:"items"`
	}
	w.owner.must(200, "GET", base+"/services/"+db.ID+"/instances", nil, &insts)
	roles := map[string]string{}
	for _, in := range insts.Items {
		roles[in.Role] = in.ID
	}
	if len(roles) != 3 || roles["primary"] == "" || roles["replica"] == "" || roles["proxy"] == "" {
		t.Fatalf("instance roles %+v", insts.Items)
	}

	// The workbench runs its client in the primary, never in the (newer) proxy or replica.
	w.owner.must(200, "POST", base+"/services/"+db.ID+"/data", map[string]any{}, nil)
	if a.browsed != "ctr-m0" {
		t.Fatalf("browsed %q", a.browsed)
	}

	w.owner.must(422, "GET", base+"/services/"+w.svc+"/members", nil, nil)

	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	b.must(404, "GET", "/orgs/"+orgB.ID+"/services/"+db.ID+"/members", nil, nil)
	b.must(404, "GET", base+"/services/"+db.ID+"/members", nil, nil)
}

func TestMongoWorkbenchFindsElectedPrimary(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	var db databaseView
	base := "/orgs/" + w.orgA
	w.owner.must(201, "POST", base+"/projects/"+w.project+"/services", map[string]any{"name": "mongo", "source": map[string]any{"type": "database", "database_kind": "mongodb"}}, &db)
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Trigger: "manual", Status: core.DeployLive}
	must(t, os.CreateDeployment(ctx, dep))
	for o, role := range []core.DBRole{core.DBPrimary, core.DBReplica} {
		must(t, os.PutDBMember(ctx, &core.DBMember{ServiceID: db.ID, EnvironmentID: w.prod, Ordinal: o, NodeID: "node-a", Role: role}))
		in := &core.Instance{DeploymentID: dep.ID, NodeID: "node-a", Member: o, ContainerID: []string{"old", "elected"}[o], State: core.InstanceHealthy}
		must(t, os.CreateInstance(ctx, in))
	}
	a := &memberAgent{primaryCtr: "elected"}
	h.s.d.DatabaseAgent = a
	w.owner.must(200, "POST", base+"/services/"+db.ID+"/data", map[string]any{}, nil)
	if a.browsed != "elected" {
		t.Fatalf("browsed %q", a.browsed)
	}
}

func TestPostgresPoolModeAPI(t *testing.T) {
	_, w, _ := p2Harness(t)
	base := "/orgs/" + w.orgA
	var db databaseView
	w.owner.must(201, "POST", base+"/projects/"+w.project+"/services", map[string]any{
		"name": "sessions", "source": map[string]string{"type": "database", "database_kind": "postgres", "database_pool_mode": "session"},
	}, &db)
	if db.Source.DatabasePoolMode != "session" {
		t.Fatal("create lost session mode")
	}
	path := base + "/services/" + db.ID
	var service core.Service
	w.owner.must(200, "PATCH", path, map[string]any{"source": map[string]string{"database_pool_mode": "transaction"}}, &service)
	if service.Source.DatabasePoolMode != "transaction" {
		t.Fatal("PATCH lost transaction mode")
	}
	w.owner.must(422, "PATCH", path, map[string]any{"source": map[string]string{"database_pool_mode": "statement"}}, nil)
	w.owner.must(200, "GET", path, nil, &service)
	if service.Source.DatabasePoolMode != "transaction" {
		t.Fatal("invalid PATCH changed pool mode")
	}
	w.owner.must(422, "POST", base+"/projects/"+w.project+"/services", map[string]any{
		"name": "invalid-cache", "source": map[string]string{"type": "database", "database_kind": "redis", "database_pool_mode": "session"},
	}, nil)
}
