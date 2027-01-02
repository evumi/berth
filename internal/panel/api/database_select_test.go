package api

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// selectAgent answers like an agent with (or, when old, without) Hello.db_select.
type selectAgent struct {
	old    bool
	names  []string
	browse *agentpb.DatabaseBrowse
	query  *agentpb.DatabaseQuery
	calls  int
}

func (a *selectAgent) SupportsDBSelect(string) bool { return !a.old }

func (a *selectAgent) Send(_ context.Context, _ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	a.calls++
	if q := m.GetDatabaseQuery(); q != nil {
		a.query = q
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DatabaseQuery{DatabaseQuery: &agentpb.DatabaseQueryResult{Json: []byte(`{"columns":[],"rows":[],"mode":"read"}`)}}}, nil
	}
	if m.GetDatabaseControl() != nil { // MongoDB requests look for the primary first
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Role: "primary", Ready: true}}}, nil
	}
	a.browse = m.GetDatabaseBrowse()
	json := `{"columns":["name"],"rows":[],"objects":true,"more":false}`
	if a.browse.GetListDatabases() {
		rows := []string{}
		for _, n := range a.names {
			rows = append(rows, fmt.Sprintf("[%q]", n))
		}
		json = `{"columns":["name"],"rows":[` + strings.Join(rows, ",") + `],"default":"` + a.names[0] + `","more":false}`
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DatabaseBrowse{DatabaseBrowse: &agentpb.DatabaseBrowseResult{Json: []byte(json)}}}, nil
}

func TestDatabaseSelection(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	base := "/orgs/" + w.orgA

	database := func(name, kind string) string {
		t.Helper()
		var db databaseView
		w.owner.must(201, "POST", base+"/projects/"+w.project+"/services", map[string]any{"name": name, "source": map[string]any{"type": "database", "database_kind": kind}}, &db)
		dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Trigger: "manual", Status: core.DeployLive}
		must(t, os.CreateDeployment(ctx, dep))
		must(t, os.CreateInstance(ctx, &core.Instance{DeploymentID: dep.ID, NodeID: "node-" + name, ContainerID: "ctr-" + name, State: core.InstanceHealthy, CreatedAt: time.Now()}))
		return db.ID
	}
	pg, redis, libsql, mongo := database("pick-pg", "postgres"), database("pick-redis", "redis"), database("pick-libsql", "libsql"), database("pick-mongo", "mongodb")

	// Another project of the org uses both instances; an application of this project has its own
	// database too.
	other := &core.Project{Name: "other", Slug: "other-pick"}
	if _, err := os.CreateProject(ctx, other); err != nil {
		t.Fatal(err)
	}
	app := func(project, name string) string {
		t.Helper()
		svc := &core.Service{ProjectID: project, Name: name, Source: core.Source{Type: "image", Image: "nginx"}}
		must(t, os.CreateService(ctx, svc))
		return svc.ID
	}
	foreign, own := app(other.ID, "foreign-app"), app(w.project, "own-app")
	link := func(l *store.ServiceLink) {
		t.Helper()
		l.CreatedAt = time.Now()
		if _, err := os.AddServiceLink(ctx, l); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{pg, redis} {
		must(t, os.ShareDatabase(ctx, &store.SharedDatabase{ServiceID: id}))
	}
	link(&store.ServiceLink{DatabaseID: pg, ServiceID: foreign, IsolatedDB: "t_shared_aaaaaa", RedisDB: -1})
	link(&store.ServiceLink{DatabaseID: pg, ServiceID: own, IsolatedDB: "t_blog_bbbbbb", RedisDB: -1})
	link(&store.ServiceLink{DatabaseID: redis, ServiceID: foreign, RedisDB: 1})

	// An engineer of the project that owns the instances, and of no other.
	must(t, os.UpdateMember(ctx, w.member, core.RoleEng, core.ScopeSelectedProjects))
	must(t, os.PutProjectMembership(ctx, &core.ProjectMembership{ProjectID: w.project, UserID: w.member, Role: core.RoleEng}))
	eng := h.login("member@example.com", "member password")

	a := &selectAgent{names: []string{"app", "postgres", "ttt_backup", "t_blog_bbbbbb", "t_shared_aaaaaa", "t_shared_orphan"}}
	h.s.d.DatabaseAgent = a
	list := func(c *client, id string) databaseListView {
		t.Helper()
		var v databaseListView
		r := c.must(200, "GET", base+"/services/"+id+"/data/databases?environment="+w.prod, nil, &v)
		if r.header.Get("Cache-Control") != "no-store" {
			t.Fatal("list is cacheable")
		}
		return v
	}
	if v := list(eng, pg); !v.Supported || v.Default != "app" || !slices.Equal(v.Databases, []string{"app", "postgres", "ttt_backup", "t_blog_bbbbbb"}) {
		t.Fatalf("engineer: %+v", v)
	}
	if v := list(w.owner, pg); !slices.Equal(v.Databases, []string{"app", "postgres", "ttt_backup", "t_blog_bbbbbb", "t_shared_aaaaaa"}) {
		t.Fatalf("owner: %+v", v)
	}

	data := func(id string) string { return base + "/services/" + id + "/data?environment=" + w.prod }
	query := func(id string) string { return base + "/services/" + id + "/query?environment=" + w.prod }
	eng.must(200, "POST", data(pg), map[string]any{"database": "ttt_backup"}, nil)
	if a.browse.GetDatabase() != "ttt_backup" {
		t.Fatalf("browse: %v", a.browse)
	}
	eng.must(200, "POST", query(pg), map[string]any{"sql": "SELECT 1", "database": "ttt_backup"}, nil)
	if a.query.GetDatabase() != "ttt_backup" {
		t.Fatalf("query: %v", a.query)
	}
	w.owner.must(200, "POST", data(pg), map[string]any{"database": "t_shared_aaaaaa"}, nil)
	eng.must(200, "POST", data(redis), map[string]any{"database": "2"}, nil)

	eng.must(200, "POST", data(mongo), map[string]any{"database": "reports"}, nil)
	a.browse = nil
	for _, name := range []string{"admin", "Config", "local"} {
		w.owner.must(422, "POST", data(mongo), map[string]any{"database": name}, nil)
	}
	if a.browse != nil {
		t.Fatal("a MongoDB system database reached the node")
	}

	// Refused by the panel: nothing reaches the node.
	before := a.calls
	eng.must(404, "POST", data(pg), map[string]any{"database": "t_shared_aaaaaa"}, nil)
	eng.must(404, "POST", query(pg), map[string]any{"sql": "SELECT 1", "database": "t_shared_aaaaaa"}, nil)
	w.owner.must(404, "POST", data(pg), map[string]any{"database": "t_shared_orphan"}, nil)
	eng.must(404, "POST", data(redis), map[string]any{"database": "1"}, nil)
	// Unlinking keeps the keys, so the index stays closed; a new link of this project opens it.
	must(t, os.DeleteServiceLink(ctx, redis, foreign))
	eng.must(404, "POST", data(redis), map[string]any{"database": "1"}, nil)
	eng.must(422, "POST", data(redis), map[string]any{"database": "01"}, nil)
	eng.must(422, "POST", data(redis), map[string]any{"database": "+1"}, nil)
	eng.must(422, "POST", data(pg), map[string]any{"database": "a\nb"}, nil)
	eng.must(422, "POST", query(libsql), map[string]any{"sql": "SELECT 1", "database": "x"}, nil)
	w.owner.must(422, "GET", base+"/services/"+libsql+"/data/databases", nil, nil)
	// An agent that would silently use the default database is never asked to choose one.
	a.old = true
	if v := list(eng, pg); v.Supported || len(v.Databases) != 0 {
		t.Fatalf("old agent: %+v", v)
	}
	w.owner.must(503, "POST", query(pg), map[string]any{"sql": "DELETE FROM t", "mode": "write", "confirm_write": true, "database": "ttt_backup"}, nil)
	eng.must(503, "POST", data(pg), map[string]any{"database": "ttt_backup"}, nil)
	if a.calls != before {
		t.Fatalf("%d refused requests reached the node", a.calls-before)
	}
	eng.must(200, "POST", data(pg), map[string]any{}, nil)

	entries, err := os.AuditLog(ctx, 100, store.AuditCursor{})
	must(t, err)
	if !slices.ContainsFunc(entries, func(e core.AuditEntry) bool {
		return e.Action == "database.query_requested" && strings.Contains(e.Meta, "ttt_backup")
	}) {
		t.Fatal("the audit log does not name the database")
	}
}
