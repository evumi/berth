package mcpserver

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/evumi/berth/cli/catalog"
)

func TestStaticToolTransportAndPrompt(t *testing.T) {
	for _, surface := range []string{SurfaceLocal, SurfaceRemote} {
		t.Run(surface, func(t *testing.T) {
			f := &fakeDoer{do: func(r *catalog.Request) (*Response, error) {
				if r.Path != "/orgs/org_1/services/svc_1/static-files" {
					t.Errorf("unexpected %s", r.Path)
				}
				var payload map[string]any
				if json.Unmarshal(r.Body, &payload) != nil || payload["source"] != "mcp" || payload["files"] == nil || !strings.Contains(string(r.Body), secret) {
					t.Error("missing MCP source or files")
				}
				return jsonResponse(`{"id":"dep_1","url":"https://docs.example","static_file_count":1,"static_bundle_size":123,"status":"queued"}`), nil
			}}
			cs := connect(t, Options{Doer: f, Surface: surface, Defaults: func(context.Context) map[string]string { return map[string]string{"org": "org_1"} }})
			list, err := cs.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			var schema string
			for _, tool := range list.Tools {
				if tool.Name == toolPublishStatic {
					b, _ := json.Marshal(tool.InputSchema)
					schema = string(b)
				}
			}
			if !strings.Contains(schema, `"files"`) || strings.Contains(schema, `"dir"`) != (surface == SurfaceLocal) {
				t.Fatalf("schema: %s", schema)
			}
			prompt, err := cs.GetPrompt(t.Context(), &mcp.GetPromptParams{Name: "publish-static-site", Arguments: map[string]string{"org": "org_1", "service": "svc_1"}})
			if err != nil {
				t.Fatal(err)
			}
			text := prompt.Messages[0].Content.(*mcp.TextContent).Text
			if !strings.Contains(text, "berth_publish_static") || !strings.Contains(text, "static stats") || !strings.Contains(text, "svc_1") || strings.Contains(text, "Use dir") != (surface == SurfaceLocal) {
				t.Fatal(text)
			}
			files := []any{map[string]string{"path": "index.html", "content": secret}}
			for _, bad := range []map[string]any{
				{"service": "svc_1", "files": files, "dir": "."},
				{"service": "svc_1", "files": []any{}},
				{"service": "svc_1", "files": files, "ttl_seconds": 31536001},
				{"service": "svc_1", "files": []any{map[string]string{"path": "../x", "content": secret}}},
				{"service": "svc_1", "files": files, "unknown": secret},
				{"service": "../svc", "files": files},
				{"service": "svc_1", "dir": "."},
			} {
				res, text := callTool(t, cs, toolPublishStatic, bad)
				if !res.IsError || strings.Contains(text, secret) {
					t.Errorf("invalid input accepted or echoed: %s", text)
				}
			}
			if len(f.requests()) != 0 {
				t.Fatalf("sent invalid input: %v", f.requests())
			}
			res, text := callTool(t, cs, toolPublishStatic, map[string]any{"service": "svc_1", "files": files, "wait": false})
			if res.IsError || !strings.Contains(text, `"deployment_id":"dep_1"`) || strings.Contains(text, secret) {
				t.Fatalf("publish: %s", text)
			}
			res, text = callTool(t, cs, toolWrite, map[string]any{"command": "static publish-files", "args": map[string]any{"service": "svc_1", "files": files}})
			if res.IsError || !strings.Contains(text, "--files <omitted>") || strings.Contains(text, secret) {
				t.Fatalf("CLI echo: %s", text)
			}
		})
	}
}

func TestStaticToolGrantPreflightAndForce(t *testing.T) {
	f := &fakeDoer{do: func(r *catalog.Request) (*Response, error) {
		if r.Method == "GET" {
			return &Response{ContentType: "text/plain", Body: []byte("==> Live\n")}, nil
		}
		if strings.Contains(string(r.Body), "base_deployment_id") || !strings.Contains(string(r.Body), `"force":true`) {
			t.Error("force sent a stale base")
		}
		return jsonResponse(`{"id":"dep_live","status":"live","static_file_count":1,"url":"https://docs.example"}`), nil
	}}
	args := map[string]any{"org": "org_1", "project": "prj_1", "name": "docs", "files": []map[string]string{{"path": "index.html", "content": "hi"}}}
	var missing string
	cs := connect(t, Options{Doer: f, Surface: SurfaceRemote, GrantedScopes: []string{"services:write"}, MissingScope: func(s string) { missing = s }})
	if res, _ := callTool(t, cs, toolPublishStatic, args); !res.IsError || missing != "deploy" || len(f.requests()) > 0 {
		t.Fatal("missing deploy scope did not stop auto-create")
	}
	args["service"] = "svc_1"
	args["force"] = true
	args["base_deployment_id"] = "dep_old"
	cs = connect(t, Options{Doer: f, Surface: SurfaceRemote, GrantedScopes: []string{"deploy", "logs:read"}})
	res, text := callTool(t, cs, toolPublishStatic, args)
	if res.IsError || !strings.Contains(text, "Live") || len(f.requests()) != 2 {
		t.Fatalf("terminal log: %s %v", text, f.requests())
	}
}

func TestStaticPublishSettingsRequireWriteScope(t *testing.T) {
	files := []map[string]string{{"path": "index.html", "content": secret}}
	for _, surface := range []string{SurfaceLocal, SurfaceRemote} {
		t.Run(surface, func(t *testing.T) {
			f := &fakeDoer{do: func(r *catalog.Request) (*Response, error) {
				return jsonResponse(`{"id":"dep_live","status":"live"}`), nil
			}}
			var missing string
			deploy := connect(t, Options{Doer: f, Surface: surface, GrantedScopes: []string{"deploy"}, MissingScope: func(scope string) { missing = scope }})
			write := connect(t, Options{Doer: f, Surface: surface, GrantedScopes: []string{"deploy", "services:write"}})
			deny := func(tool string, args map[string]any) {
				t.Helper()
				before := len(f.requests())
				missing = ""
				res, text := callTool(t, deploy, tool, args)
				if !res.IsError || missing != "services:write" || !strings.Contains(text, "services:write") || strings.Contains(text, secret) || len(f.requests()) != before {
					t.Fatalf("expected write scope check before dispatch, got %q %q %v", missing, text, f.requests())
				}
			}
			for _, option := range []struct {
				key   string
				value any
			}{
				{"ttl_seconds", 0}, {"ttl_seconds", 3600}, {"spa_fallback", false},
				{"clean_urls", true}, {"auto_viewer", false}, {"directory_listing", true},
				{"auto_evumi", true}, {"auto_evumi", false},
			} {
				args := map[string]any{"org": "org_1", "service": "svc_1", "files": files, option.key: option.value, "wait": false}
				deny(toolPublishStatic, args)
				if res, text := callTool(t, write, toolPublishStatic, args); res.IsError {
					t.Fatalf("both scopes with %s: %s", option.key, text)
				}
			}
			if surface == SurfaceLocal {
				deny(toolPublishStatic, map[string]any{"org": "org_1", "service": "svc_1", "dir": ".", "ttl_seconds": 0})
			}
			deny(toolWrite, map[string]any{"command": "static publish-files", "args": map[string]any{"org": "org_1", "service": "svc_1", "files": files, "spa": false}})
			deny(toolWrite, map[string]any{"command": "static publish-files", "args": map[string]any{"org": "org_1", "service": "svc_1", "data": map[string]any{"files": files, "ttl_seconds": 0}}})
			deny(toolWrite, map[string]any{"method": "POST", "path": "/orgs/org_1/services/svc_1/static-files", "body": map[string]any{"files": files, "directory_listing": false}})
			deny(toolPublishStatic, map[string]any{"org": "org_1", "service": "svc_1", "mode": "patch", "upsert": files, "auto_evumi": false})
			deny(toolWrite, map[string]any{"command": "static patch", "args": map[string]any{"org": "org_1", "service": "svc_1", "upsert": files, "auto-evumi": true}})
			deny(toolWrite, map[string]any{"method": "POST", "path": "/orgs/org_1/services/svc_1/static-files", "body": map[string]any{"files": files, "auto_evumi": false}})
			content := map[string]any{"org": "org_1", "service": "svc_1", "files": files}
			if res, text := callTool(t, deploy, toolPublishStatic, content); res.IsError {
				t.Fatalf("content-only publish: %s", text)
			}
			if res, text := callTool(t, deploy, toolWrite, map[string]any{"command": "static publish-files", "args": content}); res.IsError {
				t.Fatalf("content-only command: %s", text)
			}
		})
	}
}

func TestStaticPublishLocalScopeHintFromPanel(t *testing.T) {
	f := &fakeDoer{do: func(r *catalog.Request) (*Response, error) {
		return nil, &APIError{Status: 403, ContentType: "application/json", Body: []byte(`{"error":{"code":"forbidden","message":"missing scope","required_scope":"services:write"}}`)}
	}}
	cs := connect(t, Options{Doer: f, Surface: SurfaceLocal})
	res, text := callTool(t, cs, toolPublishStatic, map[string]any{
		"org": "org_1", "service": "svc_1", "ttl_seconds": 0, "files": []map[string]string{{"path": "index.html", "content": secret}},
	})
	if !res.IsError || !strings.Contains(text, "berth login --scopes services:write") || strings.Contains(text, secret) {
		t.Fatal(text)
	}
}

func TestStaticPublishLocalStreamScope(t *testing.T) {
	for _, tc := range []struct {
		mode, key, scope string
	}{
		{"replace", "files", "logs:read"},
		{"patch", "upsert", "logs:read"},
		{"patch", "upsert", "services:read"},
	} {
		t.Run(tc.mode+"/"+tc.scope, func(t *testing.T) {
			f := &fakeDoer{
				do: func(*catalog.Request) (*Response, error) {
					return jsonResponse(`{"id":"dep_1","status":"queued","url":"https://docs.example"}`), nil
				},
				stream: func(_ context.Context, r *catalog.Request) (EventReader, error) {
					if r.Path != "/orgs/org_1/deployments/dep_1/stream" {
						t.Error(r.URL())
					}
					return nil, &APIError{Status: 403, ContentType: "application/json", Body: []byte(`{"error":{"code":"forbidden","message":"missing scope","required_scope":"` + tc.scope + `"}}`)}
				},
			}
			// The stdio server discovers the token's grants only from the panel.
			cs := connect(t, Options{Doer: f, Surface: SurfaceLocal})
			res, text := callTool(t, cs, toolPublishStatic, map[string]any{
				"org": "org_1", "service": "svc_1", "mode": tc.mode,
				tc.key: []map[string]string{{"path": "index.html", "content": secret}},
			})
			if len(f.requests()) != 2 || strings.Contains(text, secret) {
				t.Fatalf("unexpected publish or follow: %v %s", f.requests(), text)
			}
			if tc.scope != "logs:read" {
				if !res.IsError || !strings.Contains(text, tc.scope) {
					t.Fatalf("unrelated denial was hidden: %s", text)
				}
				return
			}
			var out staticResult
			if res.IsError || json.Unmarshal([]byte(text), &out) != nil || out.URL != "https://docs.example" || out.Deployment != "dep_1" || out.Status != "queued" || !strings.Contains(out.Note, "logs:read") {
				t.Fatalf("lost accepted deployment: %s", text)
			}
		})
	}
}

func TestStaticToolReadBinary(t *testing.T) {
	f := &fakeDoer{do: func(r *catalog.Request) (*Response, error) {
		if r.URL() != "/orgs/org_1/deployments/dep_1/static-files/images/cover%201.png" {
			t.Error(r.URL())
		}
		return &Response{Status: 200, Body: []byte{0, 1, 255}, ContentType: "application/octet-stream"}, nil
	}}
	cs := connect(t, Options{Doer: f, Surface: SurfaceRemote})
	res, text := callTool(t, cs, toolRead, map[string]any{"command": "static file-read", "args": map[string]any{"org": "org_1", "deployment": "dep_1", "path": "images/cover 1.png"}})
	if res.IsError || !strings.Contains(text, `"encoding":"base64"`) || !strings.Contains(text, `"content":"AAH/"`) {
		t.Fatal(text)
	}
}

func TestPublishStaticEvumiAndReadStats(t *testing.T) {
	for _, surface := range []string{SurfaceLocal, SurfaceRemote} {
		t.Run(surface, func(t *testing.T) {
			optIn := surface == SurfaceRemote
			f := &fakeDoer{do: func(r *catalog.Request) (*Response, error) {
				switch r.Method + " " + r.URL() {
				case "POST /orgs/org_1/projects/prj_1/services":
					var in struct {
						Static map[string]any `json:"static"`
					}
					if json.Unmarshal(r.Body, &in) != nil || in.Static["auto_evumi"] != optIn {
						t.Errorf("missing explicit Evumi setting on create: %v", in)
					}
					expiry, _ := in.Static["expires_at"].(string)
					at, err := time.Parse(time.RFC3339, expiry)
					if ttl := time.Until(at); err != nil || ttl > 24*time.Hour || ttl < 24*time.Hour-time.Minute {
						t.Errorf("expected short-lived site at creation: %q", expiry)
					}
					return jsonResponse(`{"id":"svc_new"}`), nil
				case "POST /orgs/org_1/services/svc_new/static-files":
					if strings.Contains(string(r.Body), "auto_evumi") || !strings.Contains(string(r.Body), `"ttl_seconds":86400`) {
						t.Error("upload must send TTL without repeating the Evumi setting")
					}
					return jsonResponse(`{"id":"dep_1","url":"https://example.test","status":"live"}`), nil
				case "GET /orgs/org_1/services/svc_new/edge-traffic?range=7d":
					return jsonResponse(`{"summary":{"pages":123,"visitors":45},"top_pages":[{"key":"` + secret + `"}]}`), nil
				case "GET /orgs/org_1/artifacts?project_id=prj_1&range=7d":
					return jsonResponse(`{"items":[{"id":"svc_new"}]}`), nil
				default:
					t.Error(r.Method, r.URL())
					return jsonResponse(`{}`), nil
				}
			}}
			client := connect(t, Options{Doer: f, Surface: surface, GrantedScopes: []string{"services:write", "deploy"}})
			res, text := callTool(t, client, toolPublishStatic, map[string]any{
				"org": "org_1", "project": "prj_1", "name": "Docs", "auto_evumi": optIn, "ttl_seconds": 86400,
				"files": []map[string]string{{"path": "index.html", "content": secret}},
			})
			var site staticResult
			if res.IsError || json.Unmarshal([]byte(text), &site) != nil || site.Service != "svc_new" {
				t.Fatal(text)
			}
			reader := connect(t, Options{Doer: f, Surface: surface, ReadOnly: true, GrantedScopes: []string{"services:read"}})
			res, text = callTool(t, reader, toolRead, map[string]any{"command": "static stats", "args": map[string]any{"org": "org_1", "service": site.Service}})
			if res.IsError || !strings.Contains(text, `"visitors":45`) || strings.Contains(text, secret) || strings.Contains(text, "top_pages") {
				t.Fatalf("traffic summary: %s", text)
			}
			res, text = callTool(t, reader, toolRead, map[string]any{"command": "static list", "args": map[string]any{"org": "org_1", "project": "prj_1"}})
			if res.IsError || !strings.Contains(text, site.Service) || len(f.requests()) != 4 {
				t.Fatalf("artifact list: %s %v", text, f.requests())
			}
		})
	}
}

func TestStaticStatsPreservesRawEdgeTraffic(t *testing.T) {
	const path = "/orgs/org_1/services/svc_1/edge-traffic?environment=env_1&range=24h"
	const report = `{"range":"24h","summary":{"requests":12},"series":[{"requests":5}],"top_pages":[{"key":"/docs"}]}`
	for _, surface := range []string{SurfaceLocal, SurfaceRemote} {
		t.Run(surface, func(t *testing.T) {
			f := &fakeDoer{do: func(r *catalog.Request) (*Response, error) {
				if r.Method != "GET" || r.URL() != path {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL())
				}
				return jsonResponse(report), nil
			}}
			cs := connect(t, Options{Doer: f, Surface: surface, ReadOnly: true, GrantedScopes: []string{"services:read"}})
			for _, tc := range []struct {
				input map[string]any
				want  string
			}{
				{map[string]any{"command": "static stats", "args": map[string]string{"org": "org_1", "service": "svc_1", "env": "env_1", "range": "24h"}}, `{"requests":12}`},
				{map[string]any{"path": path}, report},
				{map[string]any{"path": "/api/v1" + path, "truncate": false}, report},
			} {
				res, text := callTool(t, cs, toolRead, tc.input)
				var got struct{ Data json.RawMessage }
				if res.IsError || json.Unmarshal([]byte(text), &got) != nil {
					t.Fatalf("read %v: %s", tc.input, text)
				}
				var data, want any
				if json.Unmarshal(got.Data, &data) != nil || json.Unmarshal([]byte(tc.want), &want) != nil || !reflect.DeepEqual(data, want) {
					t.Errorf("read %v: got %s, want %s", tc.input, got.Data, tc.want)
				}
			}
		})
	}
}

func TestArtifactPatchFlow(t *testing.T) {
	for _, surface := range []string{SurfaceLocal, SurfaceRemote} {
		t.Run(surface, func(t *testing.T) {
			f := &fakeDoer{
				do: func(req *catalog.Request) (*Response, error) {
					if req.Method != "PATCH" || req.Path != "/orgs/org_1/services/svc_1/static-files" || len(req.Body) > 1024 {
						t.Errorf("unexpected request %s %s (%d bytes)", req.Method, req.Path, len(req.Body))
					}
					var body map[string]any
					if json.Unmarshal(req.Body, &body) != nil || body["base_deployment_id"] != "dep_1" || body["files"] != nil || body["source"] != "mcp" || body["upsert"] == nil || body["delete"] == nil || !strings.Contains(string(req.Body), secret) || body["artifact_kind"] != "doc" || body["title"] != "Report" || body["description"] != "" || body["tags"] == nil {
						t.Error("malformed incremental patch")
					}
					if body["auto_evumi"] != false {
						t.Error("patch lost explicit Evumi opt-out")
					}
					return jsonResponse(`{"id":"dep_2","status":"queued","static_file_count":45,"url":"https://example.test"}`), nil
				},
				stream: func(ctx context.Context, req *catalog.Request) (EventReader, error) {
					if req.Path != "/orgs/org_1/deployments/dep_2/stream" {
						t.Error(req.URL())
					}
					return &events{ctx: ctx, list: [][2]string{{"build_log", `{"chunk":"==> Patch\\n==> Staging\\n==> Switching\\n==> Live\\n"}`}, {"status", `{"status":"live"}`}}}, nil
				},
			}
			client := connect(t, Options{Doer: f, Surface: surface, GrantedScopes: []string{"deploy", "services:write", "logs:read"}})
			args := map[string]any{
				"mode": "patch", "org": "org_1", "service": "svc_1", "base_deployment_id": "dep_1",
				"upsert": []map[string]string{{"path": "report.md", "content": secret}}, "delete": []string{"old.md"},
				"artifact_kind": "doc", "title": "Report", "description": "", "tags": []string{"finance"}, "auto_evumi": false,
			}
			res, text := callTool(t, client, toolPublishStatic, args)
			if res.IsError || !strings.Contains(text, "https://example.test") || !strings.Contains(text, "==> Patch") || !strings.Contains(text, `"status":"live"`) || strings.Contains(text, secret) {
				t.Fatalf("patch response %s", text)
			}
			prompt, err := client.GetPrompt(t.Context(), &mcp.GetPromptParams{Name: "remix-artifact", Arguments: map[string]string{"org": "org_1", "service": "svc_1", "name": "Copy"}})
			if err != nil {
				t.Fatal(err)
			}
			message := prompt.Messages[0].Content.(*mcp.TextContent).Text
			for _, term := range []string{"static fork", "static files", "static diff", "svc_1", "berth_publish_static", "patch", "base_deployment_id", "URL"} {
				if !strings.Contains(message, term) {
					t.Errorf("missing %s in %s", term, message)
				}
			}
		})
	}
}

func TestArtifactPatchSafety(t *testing.T) {
	f := &fakeDoer{do: func(req *catalog.Request) (*Response, error) {
		if req.Method != "PATCH" || strings.Contains(string(req.Body), "base_deployment_id") || !strings.Contains(string(req.Body), `"source":"mcp"`) {
			t.Error("patch must guard the live snapshot at start and use the MCP channel")
		}
		return jsonResponse(`{"id":"dep_2","status":"live","unchanged":true,"url":"https://example.test"}`), nil
	}}
	cs := connect(t, Options{Doer: f, Surface: SurfaceRemote, GrantedScopes: []string{"deploy"}})
	files := []map[string]string{{"path": "README.md", "content": secret}}
	for _, invalid := range []map[string]any{
		{"mode": "overwrite", "files": files}, {"mode": "replace", "upsert": files}, {"mode": "patch", "files": files, "upsert": files},
		{"mode": "patch", "dir": ".", "delete": []string{"x"}}, {"mode": "patch", "upsert": files, "delete": []string{"README.md"}},
		{"mode": "patch", "upsert": files, "service": "", "project": "prj_1", "name": "new"}, {"mode": "patch", "delete": []string{"../x"}},
		{"mode": "patch", "delete": []string{".berth/site.json"}}, {"mode": "patch", "delete": []string{}},
		{"mode": "patch", "upsert": files, "title": strings.Repeat("a", 121)}, {"mode": "patch", "upsert": files, "artifact_kind": "unknown"},
		{"mode": "patch", "upsert": []map[string]string{{"path": "x", "content": strings.Repeat("a", 1<<20)}}},
	} {
		invalid["org"] = "org_1"
		if _, ok := invalid["service"]; !ok {
			invalid["service"] = "svc_1"
		}
		res, text := callTool(t, cs, toolPublishStatic, invalid)
		if !res.IsError || strings.Contains(text, secret) {
			t.Errorf("accepted or echoed invalid request: %s", text)
		}
	}
	for key, value := range map[string]any{"artifact_kind": "", "title": "", "description": "", "tags": []string{}} {
		res, text := callTool(t, cs, toolPublishStatic, map[string]any{"mode": "patch", "org": "org_1", "service": "svc_1", "upsert": files, key: value})
		if !res.IsError || !strings.Contains(text, "services:write") || strings.Contains(text, secret) {
			t.Errorf("metadata %s: %s", key, text)
		}
	}
	for _, data := range []map[string]any{
		{"command": "static patch", "args": map[string]any{"org": "org_1", "service": "svc_1", "upsert": files, "tags": []string{}}},
		{"method": "PATCH", "path": "/orgs/org_1/services/svc_1/static-files", "body": map[string]any{"upsert": files, "title": ""}},
	} {
		res, text := callTool(t, cs, toolWrite, data)
		if !res.IsError || !strings.Contains(text, "services:write") {
			t.Error(text)
		}
	}
	if len(f.requests()) != 0 {
		t.Fatal("dispatched before validation", f.requests())
	}
	res, text := callTool(t, cs, toolPublishStatic, map[string]any{"mode": "patch", "org": "org_1", "service": "svc_1", "delete": []string{"a"}})
	if res.IsError || !strings.Contains(text, `"unchanged":true`) {
		t.Error(text)
	}
	res, text = callTool(t, cs, toolWrite, map[string]any{"command": "static patch", "args": map[string]any{"org": "org_1", "service": "svc_1", "upsert": files, "delete": []string{"a,b.txt", "old.txt"}, "source": "web"}})
	if res.IsError || strings.Contains(text, secret) || !strings.Contains(text, "--upsert <omitted>") || strings.Count(text, "--delete ") != 2 {
		t.Error(text)
	}
}

func TestArtifactAdditionalScopes(t *testing.T) {
	fork := map[string]any{"command": "static fork", "args": map[string]any{"org": "org_1", "service": "svc_a", "name": "copy"}}
	create := map[string]any{"command": "sandbox publish-static", "args": map[string]any{"org": "org_1", "sandbox": "sbx_a", "path": "dist", "name": "copy", "project-id": "prj_1"}}
	update := map[string]any{"method": "POST", "path": "/orgs/org_1/sandboxes/sbx_a/publish-static", "body": map[string]any{"path": "dist", "service_id": "svc_1"}}
	disableAnalytics := map[string]any{"command": "sandbox publish-static", "args": map[string]any{"org": "org_1", "sandbox": "sbx_a", "path": "dist", "service-id": "svc_1", "auto-evumi": false}}
	for _, tc := range []struct {
		args    map[string]any
		scopes  []string
		missing string
	}{
		{fork, []string{"deploy"}, "services:write"},
		{fork, []string{"services:write"}, "deploy"},
		{fork, []string{"services:write", "deploy"}, ""},
		{create, []string{"sandboxes:write", "deploy"}, "services:write"},
		{create, []string{"sandboxes:write", "deploy", "services:write"}, ""},
		{update, []string{"sandboxes:write"}, "deploy"},
		{update, []string{"deploy"}, "sandboxes:write"},
		{update, []string{"sandboxes:write", "deploy"}, ""},
		{disableAnalytics, []string{"sandboxes:write", "deploy"}, "services:write"},
		{disableAnalytics, []string{"sandboxes:write", "deploy", "services:write"}, ""},
	} {
		f := &fakeDoer{}
		cs := connect(t, Options{Doer: f, Surface: SurfaceRemote, HighRisk: true, GrantedScopes: tc.scopes})
		res, text := callTool(t, cs, toolWrite, tc.args)
		if tc.missing == "" {
			if res.IsError || len(f.requests()) != 1 {
				t.Error(tc, text)
			}
		} else if !res.IsError || !strings.Contains(text, tc.missing) || len(f.requests()) > 0 {
			t.Error(tc, text)
		}
	}
}

func TestProjectSandboxPublishRequiresHighRisk(t *testing.T) {
	for _, surface := range []string{SurfaceRemote, SurfaceLocal} {
		f := &fakeDoer{}
		client := connect(t, Options{Doer: f, Surface: surface})
		args := map[string]any{
			"method": "POST", "path": "/orgs/org_1/projects/prj_1/sandboxes/sbx_1/publish-static",
			"body": map[string]any{"path": "dist", "service_id": "svc_a"},
		}
		if res, text := callTool(t, client, toolWrite, args); !res.IsError || !strings.Contains(text, "high risk") || len(f.requests()) > 0 {
			t.Errorf("%s project route escaped high-risk gate: %s", surface, text)
		}
	}
}
