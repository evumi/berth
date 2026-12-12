package api

import (
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/mcp"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/staticstore"
	"github.com/evumi/berth/internal/panel/store"
)

func TestMCPStaticPublishScopeStreamSnapshotAudit(t *testing.T) {
	e := newMCPEnv(t, mcp.Settings{})
	e.h.s.d.StaticStore = staticstore.New(staticstore.Config{DataDir: t.TempDir()}, e.h.db, nil, nil)
	org := e.w.orgA
	const privateContent = "private-content-only-for-static-file-read"
	input := map[string]any{"org": org, "project": e.w.project, "name": "MCP example", "timeout_seconds": 10, "ttl_seconds": 3600, "files": []map[string]string{
		{"path": "index.html", "content": "<h1>test</h1>"},
		{"path": "assets/test 1.txt", "content": privateContent},
	}}
	for _, tc := range []struct{ have, want string }{{oauth.ScopeDeploy, oauth.ScopeServicesWrite}, {oauth.ScopeServicesWrite, oauth.ScopeDeploy}} {
		token, _ := mintGrantToken(t, e.h, e.userID, store.OAuthResourceMCP, []string{org}, []string{oauth.ScopeAccountRead, tc.have})
		if _, text, isErr := callTool(t, e.connect(t, token, ""), "berth_publish_static", input); !isErr || !strings.Contains(text, tc.want) {
			t.Fatalf("expected %s scope check, got %s", tc.want, text)
		}
	}
	token, grant := mintGrantToken(t, e.h, e.userID, store.OAuthResourceMCP, []string{org}, allMCPScopes)
	client := e.connect(t, token, "")
	if _, text, isErr := callTool(t, client, "berth_publish_static", map[string]any{"org": org, "service": e.w.svc, "dir": "/tmp"}); !isErr || !strings.Contains(text, "stdio") {
		t.Fatalf("remote local access: %s", text)
	}
	// The harness has a fake deployment runner. Use a real SSE subscription and the
	// panel's persisted upload replay, then signal that the runner made it live.
	go func() {
		for range 500 {
			e.h.deploys.mu.Lock()
			var sub chan core.DeployUpdate
			for key, ch := range e.h.deploys.subs {
				if strings.HasPrefix(key, org+"/") {
					sub = ch
				}
			}
			e.h.deploys.mu.Unlock()
			if sub != nil {
				sub <- core.DeployUpdate{BuildLog: []byte("==> Staging\n==> Switching\n==> Live\n")}
				sub <- core.DeployUpdate{Status: core.DeployLive}
				return
			}
			select {
			case <-t.Context().Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	result, text, isErr := callTool(t, client, "berth_publish_static", input)
	if isErr || result["status"] != "live" || result["file_count"] != float64(2) || !strings.Contains(text, "https://") || !strings.Contains(text, "Validate") || !strings.Contains(text, "Live") || strings.Contains(text, privateContent) {
		t.Fatalf("publish: %s", text)
	}
	id, _ := result["deployment_id"].(string)
	dep, err := e.h.db.Org(org).Deployment(t.Context(), id)
	must(t, err)
	if dep.Trigger != "mcp" || result["service_id"] != dep.ServiceID {
		t.Fatal("unexpected deployment channel or service")
	}
	for command, want := range map[string]string{"static files": "assets/test 1.txt", "static file-read": privateContent} {
		args := map[string]any{"org": org, "deployment": id}
		if command == "static file-read" {
			args["path"] = "assets/test 1.txt"
		}
		if _, text, isErr := callTool(t, client, "berth_read", map[string]any{"command": command, "args": args}); isErr || !strings.Contains(text, want) {
			t.Fatalf("%s: %s", command, text)
		}
	}
	must(t, e.h.db.Org(org).UpdateDeploymentStatus(t.Context(), id, core.DeployQueued, core.DeployLive, "", time.Now()))
	patch := map[string]any{"mode": "patch", "service": dep.ServiceID, "org": org, "base_deployment_id": id, "wait": false, "title": "MCP Remix", "upsert": []map[string]string{{"path": "index.html", "content": "<h1>Remix</h1>"}}}
	changed, detail, bad := callTool(t, client, "berth_publish_static", patch)
	if bad || changed["status"] != "queued" || changed["file_count"] != float64(2) {
		t.Fatalf("MCP patch: %s", detail)
	}
	nextID, _ := changed["deployment_id"].(string)
	if _, txt, bad := callTool(t, client, "berth_read", map[string]any{"command": "static diff", "args": map[string]any{"org": org, "service": dep.ServiceID, "from": id, "to": nextID}}); bad || !strings.Contains(txt, "index.html") || !strings.Contains(txt, "modified") {
		t.Fatalf("MCP diff: %s", txt)
	}
	if _, txt, bad := callTool(t, client, "berth_write", map[string]any{"command": "static fork", "args": map[string]any{"org": org, "service": dep.ServiceID, "deployment": nextID, "name": "MCP fork"}}); bad || !strings.Contains(txt, "deployment_id") {
		t.Fatalf("MCP fork: %s", txt)
	}
	entries, err := e.h.db.Org(org).AuditLog(t.Context(), 200, store.AuditCursor{})
	must(t, err)
	audited := false
	for _, entry := range entries {
		if strings.Contains(entry.Meta, privateContent) || strings.Contains(entry.Meta, token) {
			t.Fatalf("secret in %s audit entry", entry.Action)
		}
		if entry.Action == "mcp.tool_called" && strings.Contains(entry.Meta, `"tool":"berth_publish_static"`) && strings.Contains(entry.Meta, `"command":"static publish-files"`) && strings.Contains(entry.Meta, grant) {
			audited = true
		}
	}
	if !audited {
		t.Fatal("missing MCP publish route and grant metadata")
	}
}
