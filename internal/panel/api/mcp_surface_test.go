package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/mcp"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
)

// allMCPScopes is everything a third-party MCP grant can hold except the high-risk scopes.
var allMCPScopes = []string{oauth.ScopeAccountRead, oauth.ScopeOrgRead, oauth.ScopeOrgAdmin, oauth.ScopeProjectsRead, oauth.ScopeProjectsWrite,
	oauth.ScopeProjectsDelete, oauth.ScopeServicesRead, oauth.ScopeServicesWrite, oauth.ScopeDeploy, oauth.ScopeLogsRead,
	oauth.ScopeVariablesRead, oauth.ScopeVariablesWrite, oauth.ScopeCapabilitiesRead}

// TestMCPScopeEnforcement: each tool call is held to the grant's scopes by /api/v1, and the
// tool error names the missing one.
func TestMCPScopeEnforcement(t *testing.T) {
	e := newMCPEnv(t, mcp.Settings{})
	w := e.w
	readOnly := []string{oauth.ScopeAccountRead, oauth.ScopeProjectsRead, oauth.ScopeServicesRead, oauth.ScopeVariablesRead}
	tok, _ := mintGrantToken(t, e.h, e.userID, store.OAuthResourceMCP, []string{w.orgA}, readOnly)
	s := e.connect(t, tok, "")
	for _, tc := range []struct {
		tool, command string
		args          map[string]any
		missing       string // "" = allowed
	}{
		{"berth_read", "service get", map[string]any{"org": w.orgA, "service": w.svc}, ""},
		{"berth_read", "variable list", map[string]any{"org": w.orgA, "env": w.prod}, ""},
		{"berth_read", "domain list", map[string]any{"org": w.orgA, "service": w.svc}, ""},
		{"berth_read", "deployment get", map[string]any{"org": w.orgA, "deployment": w.dep}, ""},
		{"berth_read", "org members", map[string]any{"org": w.orgA}, oauth.ScopeOrgRead},
		{"berth_read", "service log-search", map[string]any{"org": w.orgA, "service": w.svc}, oauth.ScopeLogsRead},
		{"berth_read", "deployment log", map[string]any{"org": w.orgA, "deployment": w.dep}, oauth.ScopeLogsRead},
		{"berth_write", "service update", map[string]any{"org": w.orgA, "service": w.svc, "replicas": 2}, oauth.ScopeServicesWrite},
		{"berth_write", "variable set", map[string]any{"org": w.orgA, "env": w.prod, "key": "K", "value": "v"}, oauth.ScopeVariablesWrite},
		{"berth_write", "variable delete", map[string]any{"org": w.orgA, "variable": w.variable}, oauth.ScopeVariablesWrite},
		{"berth_write", "domain add", map[string]any{"org": w.orgA, "service": w.svc, "env": w.prod, "hostname": "x.example.com"}, oauth.ScopeServicesWrite},
		{"berth_write", "deployment rollback", map[string]any{"org": w.orgA, "deployment": w.dep}, oauth.ScopeDeploy},
		{"berth_write", "deployment cancel", map[string]any{"org": w.orgA, "deployment": w.dep}, oauth.ScopeDeploy},
		{"berth_write", "project delete", map[string]any{"org": w.orgA, "project": w.project}, oauth.ScopeProjectsDelete},
	} {
		_, text, isErr := callTool(t, s, tc.tool, map[string]any{"command": tc.command, "args": tc.args})
		switch {
		case tc.missing == "" && isErr:
			t.Errorf("%s: %s", tc.command, text)
		case tc.missing != "" && (!isErr || !strings.Contains(text, "lacks scope "+tc.missing)):
			t.Errorf("%s: want missing %s, got %v %s", tc.command, tc.missing, isErr, text)
		}
	}
	// berth_logs and berth_deploy are held to the same scopes.
	if _, text, isErr := callTool(t, s, "berth_logs", map[string]any{"org": w.orgA, "service": w.svc}); !isErr || !strings.Contains(text, oauth.ScopeLogsRead) {
		t.Errorf("logs: %s", text)
	}
	if _, text, isErr := callTool(t, s, "berth_deploy", map[string]any{"org": w.orgA, "service": w.svc, "env": w.prod, "wait": false}); !isErr || !strings.Contains(text, oauth.ScopeDeploy) {
		t.Errorf("deploy: %s", text)
	}
	// Nothing changed.
	svc, err := e.h.db.Org(w.orgA).Service(t.Context(), w.svc)
	must(t, err)
	if svc.Replicas == 2 {
		t.Fatal("a refused write changed the service")
	}
}

// TestMCPCrossOrgIsNotFound: another org's IDs, reached through the caller's own org, are
// "not found" for every tool and resource, exactly as on /api/v1 (CLAUDE.md hard rule 2).
func TestMCPCrossOrgIsNotFound(t *testing.T) {
	e := newMCPEnv(t, mcp.Settings{})
	w := e.w
	e.h.createUser("b@example.com", "b password!")
	b := e.h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	var projB struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	b.must(201, "POST", "/orgs/"+orgB.ID+"/projects", map[string]string{"name": "B"}, &projB)
	var svcB core.Service
	b.must(201, "POST", "/orgs/"+orgB.ID+"/projects/"+projB.Project.ID+"/services",
		map[string]any{"name": "b", "source": map[string]any{"type": "image", "image": "nginx"}}, &svcB)
	var varsB list[variableView]
	b.must(200, "PUT", "/orgs/"+orgB.ID+"/environments/"+projB.Env.ID+"/variables", map[string]any{"items": []map[string]any{{"key": "B_SECRET", "value": "bravo-secret-value"}}}, &varsB)
	var depB core.Deployment
	b.must(201, "POST", "/orgs/"+orgB.ID+"/services/"+svcB.ID+"/deployments", map[string]string{"environment_id": projB.Env.ID}, &depB)

	tok, _ := mintGrantToken(t, e.h, e.userID, store.OAuthResourceMCP, []string{w.orgA}, allMCPScopes)
	s := e.connect(t, tok, "")
	a := w.orgA
	for _, tc := range []struct {
		tool, command string
		args          map[string]any
	}{
		{"berth_read", "service get", map[string]any{"org": a, "service": svcB.ID}},
		{"berth_read", "project get", map[string]any{"org": a, "project": projB.Project.ID}},
		{"berth_read", "service list", map[string]any{"org": a, "project": projB.Project.ID}},
		{"berth_read", "deployment get", map[string]any{"org": a, "deployment": depB.ID}},
		{"berth_read", "deployment list", map[string]any{"org": a, "service": svcB.ID}},
		{"berth_read", "variable list", map[string]any{"org": a, "env": projB.Env.ID}},
		{"berth_read", "domain list", map[string]any{"org": a, "service": svcB.ID}},
		{"berth_read", "database connection", map[string]any{"org": a, "service": svcB.ID}},
		{"berth_read", "service log-search", map[string]any{"org": a, "service": svcB.ID}},
		{"berth_read", "deployment log", map[string]any{"org": a, "deployment": depB.ID}},
		{"berth_write", "service update", map[string]any{"org": a, "service": svcB.ID, "replicas": 3}},
		{"berth_write", "service delete", map[string]any{"org": a, "service": svcB.ID}},
		{"berth_write", "variable set", map[string]any{"org": a, "env": projB.Env.ID, "key": "K", "value": "v"}},
		{"berth_write", "variable delete", map[string]any{"org": a, "variable": varsB.Items[0].ID}},
		{"berth_write", "deployment rollback", map[string]any{"org": a, "deployment": depB.ID}},
		{"berth_write", "deployment cancel", map[string]any{"org": a, "deployment": depB.ID}},
		{"berth_write", "domain add", map[string]any{"org": a, "service": svcB.ID, "env": projB.Env.ID, "hostname": "x.example.com"}},
	} {
		_, text, isErr := callTool(t, s, tc.tool, map[string]any{"command": tc.command, "args": tc.args})
		if !isErr || !strings.Contains(text, "HTTP 404") || strings.Contains(text, "bravo-secret-value") {
			t.Errorf("%s: %v %s", tc.command, isErr, text)
		}
	}
	if _, text, isErr := callTool(t, s, "berth_logs", map[string]any{"org": a, "service": svcB.ID}); !isErr || !strings.Contains(text, "404") {
		t.Errorf("logs: %s", text)
	}
	for _, uri := range []string{"berth://orgs/" + a + "/services/" + svcB.ID, "berth://orgs/" + a + "/deployments/" + depB.ID,
		"berth://orgs/" + a + "/deployments/" + depB.ID + "/log", "berth://orgs/" + a + "/services/" + svcB.ID + "/logs"} {
		if _, err := s.ReadResource(t.Context(), &sdk.ReadResourceParams{URI: uri}); err == nil || !strings.Contains(err.Error(), "404") {
			t.Errorf("%s: %v", uri, err)
		}
	}
	// Org B itself is outside the grant (and the user is not a member).
	if _, text, isErr := callTool(t, s, "berth_read", map[string]any{"command": "service get", "args": map[string]any{"org": orgB.ID, "service": svcB.ID}}); !isErr || strings.Contains(text, svcB.Name+`"`) {
		t.Errorf("org B: %s", text)
	}
	got, err := e.h.db.Org(orgB.ID).Service(context.Background(), svcB.ID)
	if err != nil || got.Replicas == 3 {
		t.Fatalf("org B's service changed: %+v %v", got, err)
	}
}

// TestMCPNoSecretLeakage: variable values written or read through MCP never come back, nor
// reach the audit log; database connection info has no credentials.
func TestMCPNoSecretLeakage(t *testing.T) {
	e := newMCPEnv(t, mcp.Settings{})
	w := e.w
	tok, grant := mintGrantToken(t, e.h, e.userID, store.OAuthResourceMCP, []string{w.orgA}, append(allMCPScopes, oauth.ScopeSecretsReveal))
	const value = "mcp-written-secret-77c1"
	for _, q := range []string{"", "?high_risk=1"} {
		s := e.connect(t, tok, q)
		var all strings.Builder
		record := func(out map[string]any, text string) {
			b, _ := json.Marshal(out)
			all.Write(b)
			all.WriteString(text)
		}
		out, text, isErr := callTool(t, s, "berth_write", map[string]any{"command": "variable set", "args": map[string]any{"org": w.orgA, "env": w.prod, "key": "MCP_KEY", "value": value}})
		if isErr {
			t.Fatalf("variable set: %s", text)
		}
		record(out, text)
		for _, c := range []map[string]any{
			{"command": "variable list", "args": map[string]any{"org": w.orgA, "env": w.prod}},
			{"command": "variable inherited", "args": map[string]any{"org": w.orgA, "env": w.prod, "service": w.svc}},
			{"command": "org-variable list", "args": map[string]any{"org": w.orgA}},
			{"command": "service get", "args": map[string]any{"org": w.orgA, "service": w.svc}},
			{"command": "deployment get", "args": map[string]any{"org": w.orgA, "deployment": w.dep}},
		} {
			out, text, isErr := callTool(t, s, "berth_read", c)
			if isErr && c["command"] != "variable inherited" {
				t.Errorf("%v: %s", c["command"], text)
			}
			record(out, text)
		}
		res, err := s.ReadResource(t.Context(), &sdk.ReadResourceParams{URI: "berth://orgs/" + w.orgA + "/services/" + w.svc})
		must(t, err)
		all.WriteString(res.Contents[0].Text)
		for _, v := range []string{value, secretA, secretB} {
			if strings.Contains(all.String(), v) {
				t.Fatalf("%q: a variable value reached the client", q)
			}
		}
		if !strings.Contains(all.String(), "MCP_KEY") {
			t.Fatal("variable list did not list the key")
		}
	}
	entries, err := e.h.db.Org(w.orgA).AuditLog(t.Context(), 200, store.AuditCursor{})
	must(t, err)
	audited := false
	for _, en := range entries {
		if strings.Contains(en.Meta, value) {
			t.Fatalf("audit %s carries the value", en.Action)
		}
		if en.Action == "mcp.tool_called" && strings.Contains(en.Meta, `"command":"variable set"`) && strings.Contains(en.Meta, grant) {
			audited = true
		}
	}
	if !audited {
		t.Fatal("variable set through MCP was not audited with its grant")
	}
}

// TestMCPResourcesAndPrompts: resources and prompts are served by /mcp too.
func TestMCPResourcesAndPrompts(t *testing.T) {
	e := newMCPEnv(t, mcp.Settings{})
	w := e.w
	tok, _ := mintGrantToken(t, e.h, e.userID, store.OAuthResourceMCP, []string{w.orgA}, allMCPScopes)
	s := e.connect(t, tok, "")
	tpl, err := s.ListResourceTemplates(t.Context(), nil)
	must(t, err)
	for _, r := range tpl.ResourceTemplates {
		if strings.HasPrefix(r.URITemplate, "berth://nodes") {
			t.Errorf("remote MCP offers %s", r.URITemplate)
		}
	}
	for uri, want := range map[string]string{
		"berth://context": e.userID,
		"berth://orgs/" + w.orgA + "/services/" + w.svc:                                w.svc,
		"berth://orgs/" + w.orgA + "/services/" + w.svc + "/deployments?env=" + w.prod: w.dep,
		"berth://orgs/" + w.orgA + "/deployments/" + w.dep:                             w.dep,
		"berth://orgs/" + w.orgA + "/services/" + w.svc + "/logs":                      "hello from " + w.svc,
	} {
		res, err := s.ReadResource(t.Context(), &sdk.ReadResourceParams{URI: uri})
		if err != nil || !strings.Contains(res.Contents[0].Text, want) {
			t.Errorf("%s: %v %v", uri, err, res)
		}
	}
	p, err := s.ListPrompts(t.Context(), nil)
	if err != nil || len(p.Prompts) != 5 {
		t.Fatalf("prompts %v %v", p, err)
	}
	if _, err := s.GetPrompt(t.Context(), &sdk.GetPromptParams{Name: "remix-artifact", Arguments: map[string]string{"org": "org_1", "service": "svc_1", "name": "Remix"}}); err != nil {
		t.Fatal(err)
	}
}
