package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type browseAgent struct {
	request *agentpb.DatabaseBrowse
	fail    bool
	calls   int
}

func (b *browseAgent) Send(ctx context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	b.request = m.GetDatabaseBrowse()
	b.calls++
	if b.fail {
		return &agentpb.CommandResult{Error: "raw-private-database-error"}, nil
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DatabaseBrowse{DatabaseBrowse: &agentpb.DatabaseBrowseResult{Json: []byte(`{"columns":["name"],"rows":[["private-row"]],"objects":true,"more":false}`)}}}, nil
}
func TestDatabaseBrowseScopeAndNoStore(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	base := "/orgs/" + w.orgA
	var db databaseView
	w.owner.must(201, "POST", base+"/projects/"+w.project+"/services", map[string]any{"name": "browse-db", "source": map[string]any{"type": "database", "database_kind": "postgres"}}, &db)
	path := base + "/services/" + db.ID + "/data?environment=" + w.prod
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Trigger: "manual", Status: core.DeployLive}
	must(t, os.CreateDeployment(ctx, dep))
	inst := &core.Instance{DeploymentID: dep.ID, NodeID: "node-browse", ContainerID: "ctr-browse", State: core.InstanceHealthy, CreatedAt: time.Now()}
	must(t, os.CreateInstance(ctx, inst))
	a := &browseAgent{}
	h.s.d.DatabaseAgent = a
	member := h.login("member@example.com", "member "+"pass"+"word")
	member.noCSRF = true
	member.must(403, "POST", path, map[string]any{}, nil)
	member.noCSRF = false
	r := member.must(200, "POST", path, map[string]any{}, nil)
	if r.header.Get("Cache-Control") != "no-store" || a.request.OrgId != w.orgA || a.request.ContainerId != inst.ContainerID || a.request.EnvironmentId != w.prod {
		t.Fatal("scope or cache policy lost")
	}
	member.must(404, "POST", base+"/services/"+db.ID+"/data?environment=foreign", map[string]any{}, nil)
	member.must(422, "POST", path, map[string]any{"offset": 10001}, nil)
	if a.calls != 1 {
		t.Fatal("invalid requests reached node")
	}
	entries, err := os.AuditLog(ctx, 100, store.AuditCursor{})
	must(t, err)
	found := false
	for _, e := range entries {
		if e.Action == "database.browsed" {
			found = true
		}
		if strings.Contains(e.Meta, "private-row") {
			t.Fatal("data in audit")
		}
	}
	if !found {
		t.Fatal("missing audit")
	}
	a.fail = true
	r = member.do("POST", path, map[string]any{})
	if r.status < 400 || strings.Contains(string(r.body), "raw-private") {
		t.Fatal("node error leaked")
	}
}
