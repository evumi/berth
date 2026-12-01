package mcpserver

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/evumi/berth/cli/catalog"
)

// wantHints is every tool with the annotations it must carry. A new tool fails here until it
// is listed, so the hints never go stale.
var wantHints = map[string]struct{ readOnly, destructive, idempotent bool }{
	toolContext: {readOnly: true, idempotent: true},
	toolSearch:  {readOnly: true, idempotent: true},
	toolRead:    {readOnly: true, idempotent: true},
	toolLogs:    {readOnly: true, idempotent: true},
	toolWrite:   {destructive: true},
	toolDeploy:  {destructive: true}, // rollback_of runs deployment rollback
}

func TestEveryToolIsAnnotated(t *testing.T) {
	for _, opts := range []Options{{}, {ReadOnly: true}, {HighRisk: true}, {Surface: SurfaceRemote}, {Surface: SurfaceRemote, HighRisk: true}} {
		opts.Doer = &fakeDoer{}
		res, err := connect(t, opts).ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range res.Tools {
			want, ok := wantHints[tool.Name]
			a := tool.Annotations
			switch {
			case !ok:
				t.Errorf("%s has no expected annotations in wantHints", tool.Name)
			case a == nil || a.DestructiveHint == nil || a.OpenWorldHint == nil:
				t.Errorf("%s: incomplete annotations %+v", tool.Name, a)
			case a.ReadOnlyHint != want.readOnly || *a.DestructiveHint != want.destructive || a.IdempotentHint != want.idempotent || *a.OpenWorldHint:
				t.Errorf("%s: annotations %+v, want %+v", tool.Name, *a, want)
			}
		}
	}
}

// Every command an MCP tool can reach has a scope (the panel test TestCatalogMatchesBearerScopes
// holds it equal to the router's) and hints that agree with the tool it runs under.
func TestEveryReachableCommandHasScopeAndHints(t *testing.T) {
	s := &server{opts: Options{Surface: SurfaceLocal, HighRisk: true}}
	reachable := 0
	for _, c := range catalog.All() {
		a := s.access(c)
		if a.tool == "" {
			continue
		}
		reachable++
		if c.Scope == "" {
			t.Errorf("%s has no scope", c.Name)
		}
		hints := wantHints[a.tool]
		if c.Destructive && !hints.destructive {
			t.Errorf("%s is destructive but runs under %s", c.Name, a.tool)
		}
		if c.Method == "DELETE" && !c.Destructive {
			t.Errorf("%s deletes but is not destructive", c.Name)
		}
		if c.ReadOnly && (c.Destructive || !c.Idempotent) {
			t.Errorf("%s: a read must be non-destructive and idempotent", c.Name)
		}
	}
	if reachable < 200 {
		t.Fatalf("only %d commands reachable", reachable)
	}
	for _, name := range []string{"deployment rollback", "deployment cancel", "variable set", "variable delete", "service delete", "service pause", "project delete", "domain remove", "org-variable set", "domain dns-auto", "https provider-delete", "https certificate-provider",
		"storage member-remove", "storage member-replace", "storage migrate-cancel", "storage archive-rollback", "storage archive-delete", "storage bucket-cache-purge", "storage bucket-cache-set", "storage cluster-set", "waf rule-update", "waf rule-remove"} {
		if c, _ := catalog.Lookup(name); !c.Destructive {
			t.Errorf("%s must be marked destructive", name)
		}
	}
	for _, name := range []string{"org import", "deployment rollback"} {
		if c, _ := catalog.Lookup(name); !c.Destructive {
			t.Errorf("%s must be marked destructive", name)
		}
	}
	for _, name := range []string{"service create", "project create", "domain add", "deployment create", "storage migrate", "storage cluster-repair", "waf rule-add", "waf preset-apply"} {
		if c, _ := catalog.Lookup(name); c.Destructive {
			t.Errorf("%s only adds", name)
		}
	}
}

// TestToolHintsCoverReachableCommands: a tool's annotations hold for every command it can
// run, so a client that auto-approves a non-destructive or read-only tool never runs a
// destructive or changing command through it.
func TestToolHintsCoverReachableCommands(t *testing.T) {
	reach := map[string][]catalog.Command{}
	for _, opts := range []Options{{Surface: SurfaceLocal, HighRisk: true}, {Surface: SurfaceRemote, HighRisk: true}} {
		s := &server{opts: opts}
		for _, c := range catalog.All() {
			if tool := s.access(c).tool; tool != "" && tool != toolDeploy {
				reach[tool] = append(reach[tool], c)
			}
		}
	}
	// berth_deploy runs only these, whatever access() routes to it.
	for _, name := range deployCommands {
		c, ok := catalog.Lookup(name)
		if !ok {
			t.Fatalf("berth_deploy runs unknown command %s", name)
		}
		reach[toolDeploy] = append(reach[toolDeploy], c)
	}
	for tool, cmds := range reach {
		want, ok := wantHints[tool]
		if !ok {
			t.Errorf("%s has no wantHints entry", tool)
			continue
		}
		for _, c := range cmds {
			if c.Destructive && !want.destructive {
				t.Errorf("%s has destructiveHint false but runs destructive %s", tool, c.Name)
			}
			if want.readOnly && !c.ReadOnly {
				t.Errorf("%s has readOnlyHint but runs %s %s", tool, c.Method, c.Name)
			}
			if want.idempotent && !c.Idempotent {
				t.Errorf("%s has idempotentHint but runs non-idempotent %s", tool, c.Name)
			}
		}
	}
}

// The issue's surface: each capability is a catalog command some MCP tool can reach.
func TestIssueSurfaceIsReachable(t *testing.T) {
	local := &server{opts: Options{Surface: SurfaceLocal, HighRisk: true}}
	remote := &server{opts: Options{Surface: SurfaceRemote}}
	for _, name := range []string{
		"whoami", "org get", "org update", "project list", "project get", "project create", "project update", "project delete",
		"service list", "service get", "service create", "service update", "service delete", "service pause", "service resume", "service metrics", "service http-metrics",
		"deployment create", "deployment list", "deployment get", "deployment rollback", "deployment cancel", "deployment log",
		"logs", "service log-search", "service log-context",
		"variable list", "variable set", "variable delete", "org-variable list", "org-variable set", "org-variable delete",
		"database catalog", "database shared", "database connection",
		"domain list", "domain add", "domain remove", "domain dns-check", "domain dns-targets", "https get",
	} {
		c, ok := catalog.Lookup(name)
		if !ok {
			t.Errorf("%s: not in the catalog", name)
			continue
		}
		if local.access(c).tool == "" || remote.access(c).tool == "" {
			t.Errorf("%s: not reachable over MCP (local %q, remote %q)", name, local.access(c).why, remote.access(c).why)
		}
	}
	// Nodes are platform administration: reachable locally with high risk, never remotely.
	for _, name := range []string{"node list", "node resources", "node metrics"} {
		c, _ := catalog.Lookup(name)
		if local.access(c).tool != toolRead || remote.access(c).tool != "" {
			t.Errorf("%s: local %q remote %q", name, local.access(c).tool, remote.access(c).tool)
		}
	}
}

const secret = "s3cr3t-value-do-not-leak"

func TestSecretsNeverReachTheModel(t *testing.T) {
	answers := map[string]string{
		"POST /orgs/org_1/projects/prj_1/api-tokens":      `{"token":{"id":"tok_1","name":"ci"},"secret":"` + secret + `"}`,
		"POST /orgs/org_1/invitations":                    `{"invitation":{"id":"inv_1","email":"a@example.com"},"url":"https://p/invite/` + secret + `","expires_at":"x"}`,
		"POST /orgs/org_1/environments/env_1/share-links": `{"share_link":{"id":"shl_1"},"url":"https://app.example/?_berth_share=` + secret + `"}`,
		"POST /nodes/join-tokens":                         `{"token":"` + secret + `","command":"berth-agent join ` + secret + `","expires_at":"x"}`,
	}
	f := &fakeDoer{do: func(r *catalog.Request) (*Response, error) {
		if a, ok := answers[r.Method+" "+r.Path]; ok {
			return jsonResponse(a), nil
		}
		return jsonResponse(`{"value":"` + secret + `"}`), nil
	}}
	for _, surface := range []string{SurfaceLocal, SurfaceRemote} {
		cs := connect(t, Options{Doer: f, HighRisk: true, Surface: surface})
		// Commands whose answer is a secret are refused before anything is sent.
		for _, args := range []map[string]any{
			{"command": "variable reveal", "args": map[string]any{"org": "org_1", "env": "env_1", "variable": "var_1"}},
			{"command": "org-variable reveal", "args": map[string]any{"org": "org_1", "variable": "ovar_1"}},
			{"command": "database reveal", "args": map[string]any{"org": "org_1", "service": "svc_1"}},
			{"command": "storage presign", "args": map[string]any{"org": "org_1", "project": "prj_1", "bucket": "b", "key": "k"}},
			{"method": "POST", "path": "/orgs/org_1/services/svc_1/connection/reveal"},
			{"method": "POST", "path": "/api/v1/orgs/org_1/org-variables/ovar_1/reveal"},
		} {
			res, text := callTool(t, cs, toolWrite, args)
			if !res.IsError || !strings.Contains(text, "secret value") {
				t.Errorf("%s %v: %v %s", surface, args, res.IsError, text)
			}
		}
		for _, r := range f.requests() {
			if strings.Contains(r, "reveal") || strings.Contains(r, "presign") {
				t.Errorf("%s: a secret command was sent: %s", surface, r)
			}
		}
		// Actions that also hand out a one-time credential work, without it.
		for _, args := range []map[string]any{
			{"command": "api-token create", "args": map[string]any{"org": "org_1", "project": "prj_1", "name": "ci", "env": "env_1", "permissions": "queues:send"}},
			{"command": "org invite", "args": map[string]any{"org": "org_1", "email": "a@example.com", "role": "member"}},
			{"command": "preview share", "args": map[string]any{"org": "org_1", "env": "env_1"}},
			{"command": "node join-token", "args": map[string]any{}},
		} {
			c, _ := catalog.Lookup(args["command"].(string))
			if surface == SurfaceRemote && c.Group == "node" {
				continue // platform administration is not remote
			}
			res, text := callTool(t, cs, toolWrite, args)
			b, _ := json.Marshal(res.StructuredContent)
			if res.IsError || strings.Contains(text, secret) || strings.Contains(string(b), secret) || !strings.Contains(text, redacted) {
				t.Errorf("%s %s: %v %s", surface, c.Name, res.IsError, text)
			}
		}
	}
}

func TestResources(t *testing.T) {
	f := &fakeDoer{
		do: func(r *catalog.Request) (*Response, error) {
			switch {
			case r.Path == "/me":
				return jsonResponse(`{"user":{"id":"usr_1"},"orgs":[]}`), nil
			case strings.HasSuffix(r.Path, "/build-log"):
				return &Response{Status: 200, ContentType: "text/plain", Body: []byte("step 1\nstep 2\n")}, nil
			}
			return jsonResponse(`{"id":"x","path":"` + r.URL() + `"}`), nil
		},
		stream: func(ctx context.Context, r *catalog.Request) (EventReader, error) {
			return &events{ctx: ctx, list: [][2]string{{"log", `{"line":"hello"}`}}}, nil
		},
	}
	cs := connect(t, Options{Doer: f})
	ctx := context.Background()
	tpl, err := cs.ListResourceTemplates(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range tpl.ResourceTemplates {
		names = append(names, r.Name)
	}
	if slices.Contains(names, "node-metrics") || !slices.Contains(names, "service") || !slices.Contains(names, "service-logs") {
		t.Fatalf("templates %v", names)
	}
	for _, tc := range []struct{ uri, want string }{
		{"berth://context", `"usr_1"`},
		{"berth://orgs/org_1/services/svc_1", `/orgs/org_1/services/svc_1"`},
		{"berth://orgs/org_1/services/svc_1/deployments?env=env_2", `environment=env_2`},
		{"berth://orgs/org_1/deployments/dep_1/log", "step 2"},
		{"berth://orgs/org_1/services/svc_1/logs", "hello"},
	} {
		res, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: tc.uri})
		if err != nil {
			t.Errorf("%s: %v", tc.uri, err)
			continue
		}
		if len(res.Contents) != 1 || !strings.Contains(res.Contents[0].Text, tc.want) {
			t.Errorf("%s: %+v", tc.uri, res.Contents)
		}
	}
	before := len(f.requests())
	for _, uri := range []string{
		"berth://orgs/org_1/services/../me",
		"berth://orgs/org_1/services/svc_1?env=env_1",
		"berth://orgs/org_1/services/svc_1/logs?other=1",
		"berth://nodes/nod_1/metrics",
		"https://evil.example/orgs/org_1/services/svc_1",
	} {
		if _, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: uri}); err == nil {
			t.Errorf("%s was read", uri)
		}
	}
	if got := f.requests()[before:]; len(got) != 0 {
		t.Errorf("refused reads were sent: %v", got)
	}
	// Platform admins running locally with high risk get node metrics.
	admin := connect(t, Options{Doer: f, HighRisk: true})
	if _, err := admin.ReadResource(ctx, &mcp.ReadResourceParams{URI: "berth://nodes/nod_1/metrics"}); err != nil {
		t.Errorf("node metrics: %v", err)
	}
}

func TestPrompts(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		readOnly bool
		want     []string
	}{
		{false, []string{"deploy-repo", "deploy-service", "diagnose-deployment"}},
		{true, []string{"diagnose-deployment"}},
	} {
		cs := connect(t, Options{Doer: &fakeDoer{}, ReadOnly: tc.readOnly})
		res, err := cs.ListPrompts(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, p := range res.Prompts {
			names = append(names, p.Name)
		}
		slices.Sort(names)
		if !slices.Equal(names, tc.want) {
			t.Errorf("read-only %v: prompts %v", tc.readOnly, names)
		}
	}
	cs := connect(t, Options{Doer: &fakeDoer{}})
	p, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "diagnose-deployment", Arguments: map[string]string{"org": "org_1", "deployment": "dep_9"}})
	if err != nil || len(p.Messages) != 1 || !strings.Contains(p.Messages[0].Content.(*mcp.TextContent).Text, "dep_9") {
		t.Fatalf("prompt %v %v", p, err)
	}
}

// A Git access token never passes through a model: connect, rotate and rename (which shares
// rotate's PATCH route) are refused by name and as raw routes, on every surface; listing
// connections and repositories works, and disconnect is a destructive write like any delete.
func TestGitTokensNeverPassThroughAModel(t *testing.T) {
	for _, name := range []string{"git connect", "git rotate", "git rename"} {
		if c, _ := catalog.Lookup(name); !c.SecretInput {
			t.Errorf("%s must be a secret-input command", name)
		}
		c, _ := catalog.Lookup(name)
		for _, p := range c.ToolParams() {
			if p.Name == "token" || strings.HasPrefix(p.Name, "token-") {
				t.Errorf("%s offers tool parameter %s", name, p.Name)
			}
		}
	}
	if c, _ := catalog.Lookup("git disconnect"); !c.Destructive || c.SecretInput {
		t.Errorf("git disconnect: %+v", c)
	}
	f := &fakeDoer{do: func(r *catalog.Request) (*Response, error) { return jsonResponse(`{"connections":[],"repos":[]}`), nil }}
	for _, surface := range []string{SurfaceLocal, SurfaceRemote} {
		cs := connect(t, Options{Doer: f, Surface: surface})
		for _, args := range []map[string]any{
			{"command": "git connect", "args": map[string]any{"org": "org_1", "provider": "gitlab", "url": "https://gitlab.com", "token": secret}},
			{"command": "git rotate", "args": map[string]any{"org": "org_1", "connection": "gcn_1", "token": secret}},
			{"command": "git rename", "args": map[string]any{"org": "org_1", "connection": "gcn_1", "name": "x"}},
			{"method": "POST", "path": "/orgs/org_1/git/connections", "body": map[string]any{"provider": "gitlab", "base_url": "https://gitlab.com", "token": secret}},
			{"method": "PATCH", "path": "/api/v1/orgs/org_1/git/connections/gcn_1", "body": map[string]any{"token": secret}},
		} {
			res, text := callTool(t, cs, toolWrite, args)
			if !res.IsError || !strings.Contains(text, "access token") {
				t.Errorf("%s %v: %v %s", surface, args, res.IsError, text)
			}
		}
		for _, r := range f.requests() {
			if strings.Contains(r, "git/connections") && !strings.HasPrefix(r, "GET ") && !strings.HasPrefix(r, "DELETE ") {
				t.Errorf("%s: a token route was sent: %s", surface, r)
			}
		}
		for _, args := range []map[string]any{
			{"command": "git connections", "args": map[string]any{"org": "org_1"}},
			{"command": "git repos", "args": map[string]any{"org": "org_1", "connection": "gcn_1"}},
		} {
			if res, text := callTool(t, cs, toolRead, args); res.IsError {
				t.Errorf("%s %v: %s", surface, args, text)
			}
		}
		if res, text := callTool(t, cs, toolWrite, map[string]any{"command": "git disconnect", "args": map[string]any{"org": "org_1", "connection": "gcn_1"}}); res.IsError {
			t.Errorf("%s disconnect: %s", surface, text)
		}
	}
	// A read-only server offers no write tool, so it cannot disconnect.
	tools, err := connect(t, Options{Doer: f, ReadOnly: true}).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == toolWrite {
			t.Error("read-only server offers berth_write")
		}
	}
}

func TestPercentEncodedRawPathsCannotBypassCatalogSafety(t *testing.T) {
	f := &fakeDoer{do: func(r *catalog.Request) (*Response, error) {
		if strings.HasSuffix(r.Path, "/api-tokens") {
			return jsonResponse(`{"id":"tok_1","secret":"` + secret + `"}`), nil
		}
		return jsonResponse(`{"value":"` + secret + `"}`), nil
	}}
	cs := connect(t, Options{Doer: f, Surface: SurfaceLocal})
	// Percent-encoded reveal path must still be matched and refused.
	res, text := callTool(t, cs, toolWrite, map[string]any{
		"method": "POST",
		"path":   "/orgs/org_1/environments/env_1/variables/var_1/%72eveal",
	})
	if !res.IsError || strings.Contains(text, secret) {
		t.Fatalf("encoded reveal was not blocked: isErr=%v text=%s", res.IsError, text)
	}
	// Encoded slashes and double slashes must be refused.
	for _, bad := range []string{"/orgs/org_1/%2f/variables", "/orgs//org_1/projects"} {
		res, _ := callTool(t, cs, toolRead, map[string]any{"path": bad})
		if !res.IsError {
			t.Fatalf("expected error for path %q", bad)
		}
	}
	// Percent-encoded one-time-credential route must still be matched and redacted.
	res, text = callTool(t, cs, toolWrite, map[string]any{
		"method": "POST",
		"path":   "/orgs/org_1/projects/prj_1/api-%74okens",
		"body":   map[string]any{"name": "ci"},
	})
	if res.IsError || strings.Contains(text, secret) {
		t.Fatalf("encoded api-tokens bypassed redaction: isErr=%v text=%s", res.IsError, text)
	}
}

func TestOTelDestinationHeadersRedactedInCLIOutput(t *testing.T) {
	f := &fakeDoer{do: func(r *catalog.Request) (*Response, error) {
		return jsonResponse(`{"id":"otd_1","name":"axiom","headers":[{"name":"Authorization","last4":"leak"}]}`), nil
	}}
	cs := connect(t, Options{Doer: f, Surface: SurfaceLocal})
	for _, args := range []map[string]any{
		{
			"command": "otel-destinations create",
			"args": map[string]any{
				"org":      "org_1",
				"name":     "axiom",
				"endpoint": "https://api.axiom.co",
				"headers":  []any{map[string]any{"name": "Authorization", "value": "Bearer " + secret}},
			},
		},
		{
			"command": "otel-destinations update",
			"args": map[string]any{
				"org":         "org_1",
				"destination": "otd_1",
				"name":        "axiom",
				"endpoint":    "https://api.axiom.co",
				"headers":     []any{map[string]any{"name": "Authorization", "value": "Bearer " + secret}},
			},
		},
	} {
		res, text := callTool(t, cs, toolWrite, args)
		if res.IsError {
			t.Fatalf("%v failed: %s", args["command"], text)
		}
		if strings.Contains(text, secret) || !strings.Contains(text, "--headers <redacted>") {
			t.Fatalf("%v leaked headers in cli output: %s", args["command"], text)
		}
	}
}
