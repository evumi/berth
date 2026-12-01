package api

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type queryAgent struct {
	request *agentpb.DatabaseQuery
	calls   int
	fail    bool
	code    string
}

func (a *queryAgent) Send(ctx context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	a.calls++
	a.request = m.GetDatabaseQuery()
	if a.code != "" {
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DatabaseQuery{DatabaseQuery: &agentpb.DatabaseQueryResult{ErrorCode: a.code}}}, nil
	}
	if a.fail {
		return &agentpb.CommandResult{Error: "private SQL and password"}, nil
	}
	mode := "read"
	if a.request.Write {
		mode = "write"
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DatabaseQuery{DatabaseQuery: &agentpb.DatabaseQueryResult{Json: []byte(fmt.Sprintf(`{"columns":["x"],"rows":[["private-row"]],"affected_rows":1,"truncated":false,"duration_ms":1,"mode":%q}`, mode))}}}, nil
}
func TestDatabaseQueryPermissionsScopeAndAudit(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	base := "/orgs/" + w.orgA
	var db databaseView
	w.owner.must(201, "POST", base+"/projects/"+w.project+"/services", map[string]any{"name": "query-db", "source": map[string]any{"type": "database", "database_kind": "postgres"}}, &db)
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Trigger: "manual", Status: core.DeployLive}
	must(t, os.CreateDeployment(ctx, dep))
	inst := &core.Instance{DeploymentID: dep.ID, NodeID: "node-query", ContainerID: "ctr-query", State: core.InstanceHealthy, CreatedAt: time.Now()}
	must(t, os.CreateInstance(ctx, inst))
	path := base + "/services/" + db.ID + "/query?environment=" + w.prod
	a := &queryAgent{}
	h.s.d.DatabaseAgent = a
	member := h.login("member@example.com", "member "+"pass"+"word")
	h.createUser("viewer-query@example.com", "viewer password")
	w.owner.must(201, "POST", base+"/members", map[string]string{"email": "viewer-query@example.com", "role": "viewer"}, nil)
	viewer := h.login("viewer-query@example.com", "viewer password")
	viewer.must(403, "POST", path, map[string]any{"sql": "SELECT 1"}, nil)
	h.createUser("qa-query@example.com", "qa password")
	w.owner.must(201, "POST", base+"/members", map[string]string{"email": "qa-query@example.com", "role": "qa"}, nil)
	qa := h.login("qa-query@example.com", "qa password")
	read := map[string]any{"sql": "SELECT 'private-input'"}
	write := map[string]any{"sql": "DELETE FROM things", "mode": "write", "confirm_write": true}
	member.noCSRF = true
	member.must(403, "POST", path, read, nil)
	member.noCSRF = false
	// QA has read-only access to production databases (write is forbidden).
	qa.must(403, "POST", path, write, nil)
	w.owner.must(422, "POST", path, map[string]any{"sql": "DELETE FROM things", "mode": "write"}, nil)
	member.must(422, "POST", path, map[string]any{"sql": "DELETE FROM things", "mode": "write"}, nil)
	member.must(404, "POST", base+"/services/"+db.ID+"/query?environment=foreign", read, nil)
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other query org"}, &other)
	w.owner.must(404, "POST", "/orgs/"+other.ID+"/services/"+db.ID+"/query", read, nil)
	member.must(422, "POST", path, map[string]any{"sql": "SELECT 1; DELETE FROM things"}, nil)
	member.must(422, "POST", path, map[string]any{"sql": "SELECT 1", "host": "evil"}, nil)
	if a.calls != 0 {
		t.Fatal("rejected request reached agent")
	}
	qa.must(200, "POST", path, read, nil)
	res := member.must(200, "POST", strings.Split(path, "?")[0], read, nil)
	if res.header.Get("Cache-Control") != "no-store" || a.request.OrgId != w.orgA || a.request.EnvironmentId != w.prod || a.request.ContainerId != inst.ContainerID || a.request.Write {
		t.Fatal("read scope lost")
	}
	member.must(200, "POST", path, write, nil)
	if !a.request.Write {
		t.Fatal("eng write authorization lost")
	}
	w.owner.must(200, "POST", path, write, nil)
	if !a.request.Write {
		t.Fatal("write authorization lost")
	}
	entries, err := os.AuditLog(ctx, 100, store.AuditCursor{})
	must(t, err)
	found := false
	for _, e := range entries {
		if e.Action == "database.query_requested" {
			found = true
		}
		if strings.Contains(e.Meta, "private-") || strings.Contains(e.Meta, "DELETE") {
			t.Fatal("SQL or result in audit")
		}
	}
	if !found {
		t.Fatal("audit missing")
	}
	a.fail = true
	res = member.must(503, "POST", path, read, nil)
	if strings.Contains(string(res.body), "private") {
		t.Fatal("error leaked")
	}
	res = w.owner.must(503, "POST", path, write, nil)
	if !strings.Contains(string(res.body), "write_outcome_unknown") || res.header.Get("X-Should-Retry") != "false" {
		t.Fatal("ambiguous write not identified")
	}
}

func TestDatabaseQueryErrorContract(t *testing.T) {
	h, w, _ := p2Harness(t)
	os := h.db.Org(w.orgA)
	var db databaseView
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", map[string]any{"name": "error-db", "source": map[string]any{"type": "database", "database_kind": "postgres"}}, &db)
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Trigger: "manual", Status: core.DeployLive}
	must(t, os.CreateDeployment(context.Background(), dep))
	must(t, os.CreateInstance(context.Background(), &core.Instance{DeploymentID: dep.ID, NodeID: "node", ContainerID: "ctr", State: core.InstanceHealthy, CreatedAt: time.Now()}))
	path := "/orgs/" + w.orgA + "/services/" + db.ID + "/query"
	a := &queryAgent{}
	h.s.d.DatabaseAgent = a
	for _, mode := range []string{"read", "write"} {
		for _, tc := range []struct {
			agent, code string
			status      int
		}{{"busy", "database_busy", 409}, {"invalid", "invalid", 422}, {"unavailable", "unavailable", 503}, {"timeout", "query_timeout", 504}, {"syntax_error", "invalid", 422}, {"query_error", "invalid", 422}, {"permission_denied", "database_permission", 403}, {"query_failed", "invalid", 422}, {"write_failed", "invalid", 422}, {"result_too_large", "invalid", 422}, {"future_private_code", "invalid", 422}} {
			a.code = tc.agent
			status, code := tc.status, tc.code
			unknown := mode == "write" && tc.agent != "busy" && tc.agent != "invalid" && tc.agent != "unavailable" && tc.agent != "syntax_error" && tc.agent != "query_error" && tc.agent != "permission_denied"
			if unknown {
				status, code = 503, "write_outcome_unknown"
			}
			res := w.owner.must(status, "POST", path, map[string]any{"sql": "SELECT 1", "mode": mode, "confirm_write": true}, nil)
			if !strings.Contains(string(res.body), `"code":"`+code+`"`) || strings.Contains(string(res.body), "private") {
				t.Fatalf("body=%s", res.body)
			}
			if (res.header.Get("X-Should-Retry") == "false") != unknown {
				t.Fatalf("unexpected retry header for %s/%s", mode, tc.agent)
			}
		}
	}
	// Fill only the query bucket, then prove 429 is pre-dispatch and browse
	// remains independent.
	if a.request.EnvironmentId != w.prod {
		t.Fatal("production default lost")
	}
	for range 60 {
		res := w.owner.do("POST", path, map[string]any{"sql": "SELECT 1"})
		if res.status == 429 {
			seconds, err := strconv.Atoi(res.header.Get("Retry-After"))
			if err != nil || seconds < 1 || seconds > 60 || !strings.Contains(string(res.body), "rate_limited") {
				t.Fatalf("invalid throttle: %s %v", res.body, res.header)
			}
			calls := a.calls
			w.owner.must(429, "POST", path, map[string]any{"sql": "SELECT 1"}, nil)
			if a.calls != calls {
				t.Fatal("throttled query dispatched")
			}
			b := &browseAgent{}
			h.s.d.DatabaseAgent = b
			w.owner.must(200, "POST", strings.TrimSuffix(path, "query")+"data", map[string]any{}, nil)
			return
		}
	}
	t.Fatal("query limiter did not reject")
}
