package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

const svc = org + "/services/svc_1"

var serviceCases = []specCase{
	{spec: "static list", args: []string{"static", "list", "--org", "org_1"}, method: "GET", uri: org + "/artifacts?range=7d"},
	{spec: "static list", args: []string{"static", "list", "--org", "org_1", "--project", "prj_1", "--range", "30d"}, method: "GET", uri: org + "/artifacts?project_id=prj_1&range=30d"},
	{spec: "static stats", args: []string{"static", "stats", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/edge-traffic?range=7d"},
	{spec: "static stats", args: []string{"static", "stats", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--range", "24h", "--table"}, method: "GET", uri: svc + "/edge-traffic?environment=env_1&range=24h"},
	{spec: "service create", args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--name", "docs", "--kind", "static", "--auto-evumi"}, method: "POST", uri: org + "/projects/prj_1/services", body: `{"name":"docs","kind":"static","source":{"type":"static"},"public":true,"port":0,"static":{"auto_evumi":true}}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--auto-evumi=false"}, method: "PATCH", uri: svc, body: `{"static":{"auto_evumi":false}}`},
	{spec: "static patch", args: []string{"static", "patch", "--org", "org_1", "--service", "svc_1", "--delete", "old.md", "--auto-evumi=false"}, method: "PATCH", uri: svc + "/static-files", body: `{"source":"cli","delete":["old.md"],"auto_evumi":false}`},
	{spec: "service create", args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--kind", "static", "--name", "reports", "--static-artifact-kind", "data", "--static-title", "Metrics", "--static-description", "Recent scores", "--static-tags", "team, ops", "--static-state-enabled"}, method: "POST", uri: org + "/projects/prj_1/services", body: `{"name":"reports","kind":"static","source":{"type":"static"},"public":true,"port":0,"static":{"artifact_kind":"data","title":"Metrics","description":"Recent scores","tags":["team","ops"],"state_enabled":true}}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--static-title=", "--static-description=", "--static-tags=", "--static-state-enabled=false", "--static-state-public-write=false", "--static-proxy-routes", `[{"prefix":"/api/","service_id":"svc_2"}]`}, method: "PATCH", uri: svc, body: `{"static":{"title":"","description":"","tags":[],"state_enabled":false,"state_public_write":false,"proxy_routes":[{"prefix":"/api/","service_id":"svc_2"}]}}`},
	{spec: "static patch", args: []string{"static", "patch", "--org", "org_1", "--service", "svc_1", "--file", "docs/index.md=@FILE@", "--delete", "old.md", "--delete", "assets/b,c.txt", "--env", "env_1", "-m", "Docs", "--base-deployment-id", "dep_1"}, file: "Hi", method: "PATCH", uri: svc + "/static-files", body: `{"environment_id":"env_1","message":"Docs","source":"cli","base_deployment_id":"dep_1","upsert":[{"path":"docs/index.md","content":"Hi"}],"delete":["old.md","assets/b,c.txt"]}`},
	{spec: "static diff", args: []string{"static", "diff", "--org", "org_1", "--service", "svc_1", "--from", "dep_1", "--to", "dep_2"}, method: "GET", uri: svc + "/static-diff?from=dep_1&to=dep_2"},
	{spec: "static fork", args: []string{"static", "fork", "--org", "org_1", "--service", "svc_1", "--project", "prj_1", "--deployment", "dep_1", "--name", "Design draft", "--env", "env_1"}, method: "POST", uri: svc + "/static-fork", body: `{"project_id":"prj_1","deployment_id":"dep_1","name":"Design draft","environment_id":"env_1"}`},
	{spec: "static fork", args: []string{"static", "fork", "--org", "org_1", "--service", "svc_1", "--name", "Draft", "--ttl-seconds", "3600", "--auto-evumi=false"}, method: "POST", uri: svc + "/static-fork", body: `{"name":"Draft","ttl_seconds":3600,"auto_evumi":false}`},
	{args: []string{"static", "diff", "--org", "org_1", "--service", "svc_1", "--to", "dep_2"}, errContains: "--from"},

	{spec: "service create", args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--kind", "static", "--name", "site", "--static-auto-viewer", "--static-clean-urls=false"}, method: "POST", uri: org + "/projects/prj_1/services", body: `{"name":"site","kind":"static","source":{"type":"static"},"public":true,"port":0,"static":{"auto_viewer":true,"clean_urls":false}}`},
	{spec: "service create", args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--kind", "static", "--name", "docs", "--repo-url", "https://github.com/x/docs", "--static-build-command", `["npm","run","build"]`, "--static-output-dir", "dist"}, method: "POST", uri: org + "/projects/prj_1/services", body: `{"name":"docs","kind":"static","source":{"type":"git","repo_url":"https://github.com/x/docs"},"public":true,"port":0,"static":{"build_command":["npm","run","build"],"output_dir":"dist"}}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--static-spa=false", "--static-directory-listing", "--static-not-found", "/404.html", "--static-ttl", "0", "--static-storage-bucket", "site", "--static-storage-backend", "internal_s3"}, method: "PATCH", uri: svc, body: `{"static":{"spa_fallback":false,"directory_listing":true,"not_found_page":"/404.html","storage_backend":"internal_s3","storage_bucket":"site","expires_at":null}}`},
	{spec: "static publish-files", args: []string{"static", "publish-files", "--org", "org_1", "--service", "svc_1", "--data-file", "@FILE@", "--ttl-seconds", "3600", "--base-deployment-id", "dep_1"}, file: `{"files":[{"path":"index.html","content":"Hello"}]}`, method: "POST", uri: svc + "/static-files", body: `{"files":[{"path":"index.html","content":"Hello"}],"source":"cli","ttl_seconds":3600,"base_deployment_id":"dep_1"}`},
	{spec: "static files", args: []string{"static", "files", "--org", "org_1", "--deployment", "dep_1"}, method: "GET", uri: org + "/deployments/dep_1/static-files"},
	{spec: "static file-read", args: []string{"static", "file-read", "--org", "org_1", "--deployment", "dep_1", "--path", "assets/t #1%.js"}, method: "GET", uri: org + "/deployments/dep_1/static-files/assets/t%20%231%25.js"},
	{args: []string{"static", "file-read", "--org", "org_1", "--deployment", "dep_1", "--path", "assets/../private"}, errContains: "relative file path"},

	{spec: "service list", args: []string{"service", "list", "--org", "org_1", "--project", "prj_1"}, method: "GET", uri: org + "/projects/prj_1/services"},
	{spec: "service get", args: []string{"service", "get", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc},
	{spec: "service create", args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--name", "web", "--image", "nginx:1.27", "--port", "80", "--public"}, method: "POST", uri: org + "/projects/prj_1/services", body: `{"name":"web","source":{"type":"image","image":"nginx:1.27"},"port":80,"public":true}`},
	{spec: "service create", args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--name", "edge", "--image", "nginx:1.27", "--regions", "hk,us-west", "--production-deploy", "manual", "--instance-addressing"}, method: "POST", uri: org + "/projects/prj_1/services", body: `{"name":"edge","source":{"type":"image","image":"nginx:1.27"},"deployment_regions":["hk","us-west"],"production_deploy":"manual","instance_addressing":true}`},
	{spec: "service create", args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--name", "pg", "--database-kind", "postgres", "--database-pool-mode", "session", "--volume-size-gb", "20"}, method: "POST", uri: org + "/projects/prj_1/services", body: `{"name":"pg","source":{"type":"database","database_kind":"postgres","database_pool_mode":"session"},"volume_size_gb":20}`},
	{spec: "service create", args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--name", "api", "--repo-url", "https://github.com/x/y", "--branch", "main", "--health-path", "/healthz", "--command", "node,server.js", "--cpu", "500", "--memory", "256"}, method: "POST", uri: org + "/projects/prj_1/services",
		body: `{"name":"api","source":{"type":"git","repo_url":"https://github.com/x/y","branch":"main"},"health":{"path":"/healthz"},"command":["node","server.js"],"resources":{"cpu_milli":500,"memory_mb":256}}`},
	{spec: "service create", args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--data-file", "@FILE@"}, file: `{"name":"db","source":{"type":"database","database_kind":"postgres"},"link_to":["svc_1"]}`, method: "POST", uri: org + "/projects/prj_1/services", body: `{"name":"db","source":{"type":"database","database_kind":"postgres"},"link_to":["svc_1"]}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--health-path", "", "--strategy", "canary", "--image", "nginx:1.28"}, method: "PATCH", uri: svc, body: `{"health":{"path":""},"strategy":"canary","source":{"type":"image","image":"nginx:1.28"}}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--command", ""}, method: "PATCH", uri: svc, body: `{"command":[]}`},
	{spec: "service create", args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--name", "consumer", "--image", "ghcr.io/x/consumer:1", "--kind", "background", "--health-command", `["/app/check","--queue","jobs,retries"," padded "]`}, method: "POST", uri: org + "/projects/prj_1/services",
		body: `{"name":"consumer","source":{"type":"image","image":"ghcr.io/x/consumer:1"},"kind":"background","health":{"command":["/app/check","--queue","jobs,retries"," padded "]}}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--kind", "grpc", "--port", "50051", "--health-grpc-service", "shop.v1.Cart"}, method: "PATCH", uri: svc,
		body: `{"kind":"grpc","port":50051,"health":{"grpc_service":"shop.v1.Cart"}}`},
	{spec: "service create", args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--name", "db", "--database-kind", "postgres", "--database-version", "16", "--link-to", "svc_1,svc_2", "--backup-hour", "4", "--per-environment-previews"}, method: "POST", uri: org + "/projects/prj_1/services",
		body: `{"name":"db","source":{"type":"database","database_kind":"postgres","database_version":"16"},"link_to":["svc_1","svc_2"],"backup_hour":4,"per_environment_previews":true}`},
	{spec: "service create", args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--name", "files", "--image", "ghcr.io/x/y:1", "--registry-credential", "cred_1", "--volume", "data:/data,cache:/var/cache", "--stateful", "--strategy", "recreate"}, method: "POST", uri: org + "/projects/prj_1/services",
		body: `{"name":"files","source":{"type":"image","image":"ghcr.io/x/y:1","registry_credential_id":"cred_1"},"volumes":[{"name":"data","mount_path":"/data"},{"name":"cache","mount_path":"/var/cache"}],"stateful":true,"strategy":"recreate"}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--strategy", "canary", "--canary-percent", "10", "--cpu-request", "250", "--memory-request", "256", "--memory-priority", "high", "--health-interval", "5", "--health-timeout", "3", "--health-threshold", "2", "--start-timeout", "300", "--volume-overlap"}, method: "PATCH", uri: svc,
		body: `{"strategy":"canary","canary_percent":10,"resources":{"cpu_request_milli":250,"memory_request_mb":256,"memory_priority":"high"},"health":{"interval_seconds":5,"timeout_seconds":3,"healthy_threshold":2,"start_timeout_seconds":300},"volume_overlap":true}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--duckdb-mount", "/data/duck", "--duckdb-r2-bucket", "b", "--duckdb-r2-endpoint", "acct.r2.cloudflarestorage.com", "--duckdb-r2-prefix", "analytics"}, method: "PATCH", uri: svc,
		body: `{"duckdb":{"mount_path":"/data/duck","storage":"r2","r2":{"bucket":"b","endpoint":"acct.r2.cloudflarestorage.com","prefix":"analytics"}}}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--duckdb-storage", "local"}, method: "PATCH", uri: svc, body: `{"duckdb":{"storage":"local"}}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--no-duckdb"}, method: "PATCH", uri: svc, body: `{"duckdb":null}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--volume", ""}, method: "PATCH", uri: svc, body: `{"volumes":[]}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--data-file", "@FILE@", "--duckdb-r2-region", "auto"}, file: `{"duckdb":{"mount_path":"/d","storage":"r2","r2":{"bucket":"b","endpoint":"e","prefix":"p"}}}`, method: "PATCH", uri: svc,
		body: `{"duckdb":{"mount_path":"/d","storage":"r2","r2":{"region":"auto"}}}`},
	{spec: "service scale", args: []string{"service", "scale", "--org", "org_1", "--service", "svc_1", "--replicas", "3", "--memory", "1024"}, method: "PATCH", uri: svc, body: `{"replicas":3,"resources":{"memory_mb":1024}}`},
	{spec: "service scale-now", args: []string{"service", "scale-now", "--org", "org_1", "--service", "svc_1", "--replicas", "4"}, method: "POST", uri: svc + "/scale", body: `{"replicas":4}`},
	{spec: "service scale-now", args: []string{"service", "scale-now", "--org", "org_1", "--service", "svc_1", "--replicas", "2", "--env", "env_1"}, method: "POST", uri: svc + "/scale", body: `{"replicas":2,"environment_id":"env_1"}`},
	{spec: "service scale-events", args: []string{"service", "scale-events", "--org", "org_1", "--service", "svc_1", "--limit", "20"}, method: "GET", uri: svc + "/scale-events?limit=20"},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--autoscale", `{"min":2,"max":6,"cpu_percent":70}`}, method: "PATCH", uri: svc, body: `{"autoscale":{"min":2,"max":6,"cpu_percent":70}}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--autoscale", "null"}, method: "PATCH", uri: svc, body: `{"autoscale":null}`},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--otel-mode", "on", "--otel-service-name", "checkout-api", "--otel-protocol", "grpc", "--otel-sampler-ratio", "0.5", "--otel-slow-ms", "400", "--otel-store-normal-ratio", "0.1", "--otel-signals", "traces,metrics", "--otel-include-previews", "--otel-edge-tracing"}, method: "PATCH", uri: svc,
		body: `{"otel":{"mode":"on","service_name":"checkout-api","protocol":"grpc","traces_sampler_ratio":0.5,"slow_threshold_ms":400,"store_normal_ratio":0.1,"signals":["traces","metrics"],"include_previews":true,"edge_tracing":true}}`},
	{spec: "service pause", args: []string{"service", "pause", "--org", "org_1", "--service", "svc_1"}, method: "POST", uri: svc + "/pause"},
	{spec: "service resume", args: []string{"service", "resume", "--org", "org_1", "--service", "svc_1"}, method: "POST", uri: svc + "/resume"},
	{spec: "service sleep", args: []string{"service", "sleep", "--org", "org_1", "--service", "svc_1"}, method: "POST", uri: svc + "/sleep"},
	{spec: "service wake", args: []string{"service", "wake", "--org", "org_1", "--service", "svc_1"}, method: "POST", uri: svc + "/wake"},
	{spec: "service update", args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--scale-to-zero-enabled", "--scale-to-zero-idle-minutes", "10", "--scale-to-zero-wake-timeout", "45"}, method: "PATCH", uri: svc, body: `{"scale_to_zero":{"enabled":true,"idle_minutes":10,"wake_timeout_seconds":45}}`},
	{spec: "service delete", args: []string{"service", "delete", "--org", "org_1", "--service", "svc_1"}, method: "DELETE", uri: svc},
	{spec: "service delete", args: []string{"service", "delete", "--org", "org_1", "--service", "svc_1", "--confirm", "api"}, method: "DELETE", uri: svc + "?confirm=api"},
	{spec: "service check", args: []string{"service", "check", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/check"},
	{spec: "service production", args: []string{"service", "production", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/production"},
	{spec: "service instances", args: []string{"service", "instances", "--org", "org_1", "--service", "svc_1", "--env", "env_1"}, method: "GET", uri: svc + "/instances?environment=env_1"},
	{spec: "service diagnostics", args: []string{"service", "diagnostics", "--org", "org_1", "--instance", "ins_1"}, method: "GET", uri: "/api/v1/orgs/org_1/instances/ins_1/diagnostics"},
	{spec: "service metrics", args: []string{"service", "metrics", "--org", "org_1", "--service", "svc_1", "--since", "2026-01-01T00:00:00Z"}, method: "GET", uri: svc + "/metrics?since=2026-01-01T00%3A00%3A00Z"},
	{spec: "service build-integration", args: []string{"service", "build-integration", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/build/integration"},
	{spec: "service build-workflow", args: []string{"service", "build-workflow", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/build/workflow"},
	{spec: "service links", args: []string{"service", "links", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/links"},
	{spec: "service link", args: []string{"service", "link", "--org", "org_1", "--service", "svc_1", "--to", "svc_2"}, method: "POST", uri: svc + "/links", body: `{"service_id":"svc_2"}`},
	{spec: "service unlink", args: []string{"service", "unlink", "--org", "org_1", "--service", "svc_1", "--target", "svc_2"}, method: "DELETE", uri: svc + "/links/svc_2"},
	{spec: "service backups", args: []string{"service", "backups", "--org", "org_1", "--service", "svc_1", "--limit", "5"}, method: "GET", uri: svc + "/backups?limit=5"},
	{spec: "service backup", args: []string{"service", "backup", "--org", "org_1", "--service", "svc_1"}, method: "POST", uri: svc + "/backups", body: `{}`},
	{spec: "service backup", args: []string{"service", "backup", "--org", "org_1", "--service", "svc_1", "--env", "env_1"}, method: "POST", uri: svc + "/backups", body: `{"environment_id":"env_1"}`},
	{spec: "service backup-schedule", args: []string{"service", "backup-schedule", "--org", "org_1", "--service", "svc_1", "--hour", "-1"}, method: "PUT", uri: svc + "/backup-schedule", body: `{"hour":-1}`},
	{spec: "service backup-schedule", args: []string{"service", "backup-schedule", "--org", "org_1", "--service", "svc_1", "--frequency", "weekly", "--weekdays", "mon,5", "--hour", "2", "--minute", "30", "--timezone", "Europe/Berlin", "--keep-for", "12", "--keep-unit", "months"},
		method: "PUT", uri: svc + "/backup-schedule", body: `{"frequency":"weekly","hour":2,"minute":30,"retention":{"keep_for":12,"unit":"months"},"timezone":"Europe/Berlin","weekdays":[1,5]}`},
	{spec: "service backup-schedule", args: []string{"service", "backup-schedule", "--org", "org_1", "--service", "svc_1", "--frequency", "monthly", "--month-day", "-1", "--hour", "23", "--keep-for", "3", "--enabled=false"},
		method: "PUT", uri: svc + "/backup-schedule", body: `{"enabled":false,"frequency":"monthly","hour":23,"month_day":-1,"retention":{"keep_for":3,"unit":"days"}}`},
	{spec: "service preview-database", args: []string{"service", "preview-database", "--org", "org_1", "--service", "svc_1", "--mode", "shared"}, method: "PUT", uri: svc + "/preview-database", body: `{"mode":"shared"}`},
	{spec: "service deploy-hooks", args: []string{"service", "deploy-hooks", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/deploy-hooks"},
	{spec: "service deploy-hook-create", args: []string{"service", "deploy-hook-create", "--org", "org_1", "--service", "svc_1", "--name", "ci-prod", "--mode", "rebuild", "--allow-ref-override"}, method: "POST", uri: svc + "/deploy-hooks", body: `{"name":"ci-prod","mode":"rebuild","allow_ref_override":true}`},
	{spec: "service deploy-hook-delete", args: []string{"service", "deploy-hook-delete", "--org", "org_1", "--service", "svc_1", "--hook", "dhk_1"}, method: "DELETE", uri: svc + "/deploy-hooks/dhk_1"},
	{spec: "service deploy-trusts", args: []string{"service", "deploy-trusts", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/deploy-trusts"},
	{spec: "service deploy-trust-create", args: []string{"service", "deploy-trust-create", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--repository-id", "42", "--repository", "acme/web", "--ref", "refs/heads/main"}, method: "POST", uri: svc + "/deploy-trusts", body: `{"environment_id":"env_1","repository_id":"42","repository":"acme/web","ref":"refs/heads/main"}`},
	{spec: "service deploy-trust-delete", args: []string{"service", "deploy-trust-delete", "--org", "org_1", "--service", "svc_1", "--trust", "dtr_1"}, method: "DELETE", uri: svc + "/deploy-trusts/dtr_1"},

	{spec: "deployment create", args: []string{"deployment", "create", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--ref", "abcdef0"}, method: "POST", uri: svc + "/deployments", body: `{"environment_id":"env_1","mode":"rebuild","ref":"abcdef0"}`},
	{spec: "deployment create", args: []string{"deploy", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--image", "ghcr.io/a/b@sha256:" + strings.Repeat("a", 64), "--ref", "abcdef0"}, method: "POST", uri: svc + "/deployments", body: `{"environment_id":"env_1","mode":"image","image":"ghcr.io/a/b@sha256:` + strings.Repeat("a", 64) + `","ref":"abcdef0"}`},
	{args: []string{"deploy", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--image", ""}, errContains: "--image"},
	{args: []string{"deploy", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--image", "ghcr.io/a/b:latest"}, errContains: "sha256"},
	{args: []string{"deploy", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--mode", "image"}, errContains: "--image"},
	{spec: "deployment create", args: []string{"deploy", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--mode", "redeploy"}, method: "POST", uri: svc + "/deployments", body: `{"environment_id":"env_1","mode":"redeploy","ref":""}`},
	{spec: "deployment list", args: []string{"deployment", "list", "--org", "org_1", "--service", "svc_1", "--status", "live,failed", "--limit", "5"}, method: "GET", uri: svc + "/deployments?limit=5&status=live%2Cfailed"},
	{spec: "deployment get", args: []string{"deployment", "get", "--org", "org_1", "--deployment", "dep_1"}, method: "GET", uri: org + "/deployments/dep_1"},
	{spec: "deployment rollback", args: []string{"deployment", "rollback", "--org", "org_1", "--deployment", "dep_1"}, method: "POST", uri: org + "/deployments/dep_1/rollback"},
	{spec: "deployment create", args: []string{"deploy", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--override-reason", "hotfix during freeze"}, method: "POST", uri: svc + "/deployments", body: `{"environment_id":"env_1","mode":"rebuild","ref":"","override_reason":"hotfix during freeze"}`},
	{spec: "deployment rollback", args: []string{"deployment", "rollback", "--org", "org_1", "--deployment", "dep_1", "--override-reason", "bad release"}, method: "POST", uri: org + "/deployments/dep_1/rollback", body: `{"override_reason":"bad release"}`},
	{spec: "deployment approvals", args: []string{"deployment", "approvals", "--org", "org_1", "--deployment", "dep_1"}, method: "GET", uri: org + "/deployments/dep_1/approvals"},
	{spec: "deployment approve", args: []string{"deployment", "approve", "--org", "org_1", "--deployment", "dep_1"}, method: "POST", uri: org + "/deployments/dep_1/approve", body: `{}`},
	{spec: "deployment reject", args: []string{"deployment", "reject", "--org", "org_1", "--deployment", "dep_1", "--comment", "wrong branch"}, method: "POST", uri: org + "/deployments/dep_1/reject", body: `{"comment":"wrong branch"}`},
	{spec: "deployment cancel", args: []string{"deployment", "cancel", "--org", "org_1", "--deployment", "dep_1"}, method: "POST", uri: org + "/deployments/dep_1/cancel"},
	{spec: "deployment log", args: []string{"deployment", "log", "--org", "org_1", "--deployment", "dep_1"}, method: "GET", uri: org + "/deployments/dep_1/build-log"},
	{spec: "deployment watch", args: []string{"deployment", "watch", "--org", "org_1", "--deployment", "dep_1"}, method: "GET", uri: org + "/deployments/dep_1/stream"},

	{spec: "logs", args: []string{"logs", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--instance", "ins_1", "--since", "2026-01-01T00:00:00Z"}, method: "GET", uri: svc + "/logs?environment=env_1&follow=0&instance=ins_1&since=2026-01-01T00%3A00%3A00Z"},
	{spec: "logs", args: []string{"logs", "--org", "org_1", "--service", "svc_1", "--follow"}, method: "GET", uri: svc + "/logs"},

	{spec: "domain list", args: []string{"domain", "list", "--org", "org_1", "--service", "svc_1", "--env", "env_1"}, method: "GET", uri: svc + "/domains?environment=env_1"},
	{spec: "domain add", args: []string{"domain", "add", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--hostname", "app.example.com"}, method: "POST", uri: svc + "/domains", body: `{"environment_id":"env_1","hostname":"app.example.com"}`},
	{spec: "domain remove", args: []string{"domain", "remove", "--org", "org_1", "--domain", "dom_1"}, method: "DELETE", uri: org + "/domains/dom_1"},
	{spec: "domain dns-check", args: []string{"domain", "dns-check", "--org", "org_1", "--service", "svc_1", "--domain", "dom_1"}, method: "POST", uri: svc + "/domains/dom_1/dns-check"},
	{spec: "domain dns-auto", args: []string{"domain", "dns-auto", "--org", "org_1", "--service", "svc_1", "--domain", "dom_1", "--enabled"}, method: "POST", uri: svc + "/domains/dom_1/dns-auto", body: `{"enabled":true}`},
	{spec: "domain dns-auto", args: []string{"domain", "dns-auto", "--org", "org_1", "--service", "svc_1", "--domain", "dom_1", "--enabled=false"}, method: "POST", uri: svc + "/domains/dom_1/dns-auto", body: `{"enabled":false}`},
	{spec: "domain dns-targets", args: []string{"domain", "dns-targets", "--org", "org_1", "--service", "svc_1", "--env", "env_1"}, method: "GET", uri: svc + "/domain-dns-targets?environment=env_1"},
	{spec: "service log-search", args: []string{"service", "log-search", "--org", "org_1", "--service", "svc_1", "--query", "panic: x", "--stream", "stderr", "--limit", "50"}, method: "GET", uri: svc + "/logs/search?limit=50&q=panic%3A+x&stream=stderr"},
	{spec: "service log-context", args: []string{"service", "log-context", "--org", "org_1", "--service", "svc_1", "--line", "lin_1", "--before", "5"}, method: "GET", uri: svc + "/logs/context?before=5&id=lin_1"},
	{spec: "service log-retention", args: []string{"service", "log-retention", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/logs/retention"},
	{spec: "service http-metrics", args: []string{"service", "http-metrics", "--org", "org_1", "--service", "svc_1", "--env", "env_1"}, method: "GET", uri: svc + "/http-metrics?environment=env_1"},

	// validation
	{args: []string{"service", "scale", "--org", "org_1", "--service", "svc_1"}, errContains: "one of --replicas"},
	{args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--name", "x", "--image", "a", "--repo-url", "b"}, errContains: "exclusive"},
	{args: []string{"service", "create", "--org", "org_1", "--project", "prj_1", "--name", "x", "--image", "a", "--database-kind", "postgres"}, errContains: "exclusive"},
	{args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--volume", "data"}, errContains: "name:/mount/path"},
	{args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--volume", "data:relative"}, errContains: "name:/mount/path"},
	{args: []string{"service", "update", "--org", "org_1", "--service", "svc_1", "--no-duckdb", "--duckdb-storage", "local"}, errContains: "cannot be combined"},
	{args: []string{"service", "create", "--org", "org_1", "--project", "prj_1"}, errContains: "--name is required"},
	{args: []string{"service", "backup-schedule", "--org", "org_1", "--service", "svc_1"}, errContains: "--hour or --frequency is required"},
	{args: []string{"service", "backup-schedule", "--org", "org_1", "--service", "svc_1", "--hour", "4", "--timezone", "UTC"}, errContains: "--timezone needs --frequency"},
	{args: []string{"service", "backup-schedule", "--org", "org_1", "--service", "svc_1", "--frequency", "weekly", "--weekdays", "funday"}, errContains: "--weekdays"},
	{args: []string{"deploy", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--mode", "redeploy", "--ref", "abcdef0"}, errContains: "--ref cannot be used"},
	{args: []string{"deploy", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--mode", "nope"}, errContains: "--mode must be"},
	{args: []string{"deploy", "--org", "org_1", "--service", "svc_1"}, errContains: "--env is required"},
	{args: []string{"domain", "add", "--org", "org_1", "--service", "svc_1", "--env", "env_1"}, errContains: "--hostname is required"},
	{spec: "service backup-schedule-preview", args: []string{"service", "backup-schedule-preview", "--org", "org_1", "--frequency", "weekly", "--weekdays", "mon,fri", "--hour", "2", "--minute", "30", "--keep-for", "4"}, method: "POST", uri: org + "/backup-schedule/preview", body: `{"frequency":"weekly","weekdays":[1,5],"hour":2,"minute":30,"retention":{"keep_for":4,"unit":"days"}}`},
	{spec: "service backup-settings", args: []string{"service", "backup-settings", "--org", "org_1", "--service", "svc_1", "--env", "env_1"}, method: "GET", uri: svc + "/backup-settings?environment=env_1"},
	{spec: "service backup-settings-set", args: []string{"service", "backup-settings-set", "--org", "org_1", "--service", "svc_1", "--consistency-mode", "quiesce", "--exclude-globs", "cache/**,*.tmp"}, method: "PUT", uri: svc + "/backup-settings", body: `{"consistency_mode":"quiesce","exclude_globs":["cache/**","*.tmp"]}`},
	{spec: "service backup-restore", args: []string{"service", "backup-restore", "--org", "org_1", "--service", "svc_1", "--backup", "bak_1", "--name", "pg-restored"}, method: "POST", uri: svc + "/backups/bak_1/restore", body: `{"name":"pg-restored"}`},
	{spec: "service backup-restores", args: []string{"service", "backup-restores", "--org", "org_1", "--service", "svc_1", "--backup", "bak_1", "--limit", "20"}, method: "GET", uri: svc + "/backups/bak_1/restores?limit=20"},
	{spec: "service backup-restore-get", args: []string{"service", "backup-restore-get", "--org", "org_1", "--service", "svc_1", "--backup", "bak_1", "--restore", "rst_1"}, method: "GET", uri: svc + "/backups/bak_1/restores/rst_1"},
	{spec: "service backup-download", args: []string{"service", "backup-download", "--org", "org_1", "--service", "svc_1", "--backup", "bak_1", "--format", "decrypted"}, method: "POST", uri: svc + "/backups/bak_1/download", body: `{"format":"decrypted"}`},
	{spec: "service placement", args: []string{"service", "placement", "--org", "org_1", "--service", "svc_1", "--env", "env_1"}, method: "GET", uri: svc + "/placement?environment=env_1"},
	{spec: "service placement-check", args: []string{"service", "placement-check", "--org", "org_1", "--service", "svc_1", "--regions", "hk, us-west"}, method: "POST", uri: svc + "/placement/check", body: `{"deployment_regions":["hk","us-west"]}`},
	{spec: "service placement-check", args: []string{"service", "placement-check", "--org", "org_1", "--service", "svc_1", "--regions", "", "--env", "env_1"}, method: "POST", uri: svc + "/placement/check", body: `{"deployment_regions":[],"environment_id":"env_1"}`},
	{spec: "service node-migrations", args: []string{"service", "node-migrations", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/node-migrations"},
	{spec: "service node-migrate", args: []string{"service", "node-migrate", "--org", "org_1", "--service", "svc_1", "--to", "node_2", "--confirm", "api"}, method: "POST", uri: svc + "/node-migrations", body: `{"node_id":"node_2","confirm":"api"}`},
	{spec: "service migrate-backend", args: []string{"service", "migrate-backend", "--org", "org_1", "--service", "svc_1", "--env", "env_1", "--confirm"}, method: "POST", uri: svc + "/migrate-backend", body: `{"environment_id":"env_1","confirm":true}`},
	{spec: "service storage", args: []string{"service", "storage", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/storage"},
	{spec: "service storage-set", args: []string{"service", "storage-set", "--org", "org_1", "--service", "svc_1", "--size-gb", "20", "--env", "env_1"}, method: "PUT", uri: svc + "/storage?environment=env_1", body: `{"size_gb":20}`},
	{spec: "service org-share", args: []string{"service", "org-share", "--org", "org_1", "--service", "svc_1", "--shared"}, method: "PUT", uri: svc + "/org-share", body: `{"shared":true}`},
	{spec: "service org-share", args: []string{"service", "org-share", "--org", "org_1", "--service", "svc_1", "--shared=false"}, method: "PUT", uri: svc + "/org-share", body: `{"shared":false}`},
	{spec: "service cache", args: []string{"service", "cache", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/cache"},
	{spec: "service cache-set", args: []string{"service", "cache-set", "--org", "org_1", "--service", "svc_1", "--off"}, method: "PUT", uri: svc + "/cache", body: `{"off":true}`},
	{spec: "service cache-purge", args: []string{"service", "cache-purge", "--org", "org_1", "--service", "svc_1"}, method: "POST", uri: svc + "/cache/purge"},
	{spec: "service cache-purge", args: []string{"service", "cache-purge", "--org", "org_1", "--service", "svc_1", "--prefix", "/assets/"}, method: "POST", uri: svc + "/cache/purge", body: `{"prefix":"/assets/"}`},
	{spec: "service public-ports", args: []string{"service", "public-ports", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/public-ports"},
	{spec: "service public-ports-set", args: []string{"service", "public-ports-set", "--org", "org_1", "--service", "svc_1", "--ports", `[{"container_port":25565,"protocol":"tcp","mode":"forwarded"}]`}, method: "PUT", uri: svc + "/public-ports", body: `{"ports":[{"container_port":25565,"protocol":"tcp","mode":"forwarded"}]}`},
	{spec: "service geo", args: []string{"service", "geo", "--org", "org_1", "--service", "svc_1"}, method: "GET", uri: svc + "/geo"},
	{spec: "service geo-set", args: []string{"service", "geo-set", "--org", "org_1", "--service", "svc_1", "--production"}, method: "PUT", uri: svc + "/geo", body: `{"production":true,"previews":false}`},
	{args: []string{"service", "backup-schedule-preview", "--org", "org_1", "--frequency", "daily", "--hour", "-1"}, errContains: "--hour must be 0-23"},
	{args: []string{"service", "backup-schedule-preview", "--org", "org_1", "--frequency", "daily", "--hour", "24"}, errContains: "--hour must be 0-23"},
	{args: []string{"service", "backup-schedule-preview", "--org", "org_1", "--minute", "5"}, errContains: "--frequency is required"},
	{args: []string{"service", "placement-check", "--org", "org_1", "--service", "svc_1"}, errContains: "--regions is required"},
	{args: []string{"domain", "dns-auto", "--org", "org_1", "--service", "svc_1", "--domain", "dom_1"}, errContains: "--enabled or --enabled=false is required"},
	{args: []string{"service", "node-migrate", "--org", "org_1", "--service", "svc_1", "--to", "node_2"}, errContains: "--confirm is required"},
	{args: []string{"service", "org-share", "--org", "org_1", "--service", "svc_1"}, errContains: "--shared"},
	{args: []string{"service", "cache-set", "--org", "org_1", "--service", "svc_1"}, errContains: "--off"},
	{args: []string{"service", "geo-set", "--org", "org_1", "--service", "svc_1"}, errContains: "--production or --previews"},
}

// A follow whose connection breaks is resumed from the last line shown: the next request
// carries since= and no tail, a line the node resends for that second is shown once, a stream
// the server ends cleanly is over, and --no-reconnect stops at the first break.
func TestLogsReconnect(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV"} {
		t.Setenv(k, "")
	}
	line := func(at, text string) string {
		return fmt.Sprintf("event: log\ndata: {\"instance_id\":\"ins_1\",\"at\":%q,\"stderr\":false,\"line\":%q}\n\n", at, text)
	}
	var mu sync.Mutex
	var uris []string
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uris = append(uris, r.URL.RequestURI())
		n := len(uris)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		switch n {
		case 1:
			io.WriteString(w, line("2026-01-02T03:04:05.5Z", "one"))
			io.WriteString(w, line("2026-01-02T03:04:06.2Z", "two"))
			f.Flush()
			// Abort the connection mid-stream: the client sees a broken body, not a clean end.
			panic(http.ErrAbortHandler)
		case 2:
			// The node resends the rest of the cursor's second, then new lines, then ends.
			io.WriteString(w, line("2026-01-02T03:04:06.2Z", "two"))
			io.WriteString(w, line("2026-01-02T03:04:06.9Z", "two-and-a-half"))
			io.WriteString(w, line("2026-01-02T03:04:07Z", "three"))
			f.Flush()
			panic(http.ErrAbortHandler)
		default:
			io.WriteString(w, "event: status\ndata: {\"status\":\"done\"}\n\n")
			f.Flush()
		}
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	old := streamRetryMin
	streamRetryMin = 5 * time.Millisecond
	defer func() { streamRetryMin = old }()
	var out, errOut bytes.Buffer
	err := Run(context.Background(), []string{"logs", "--org", "org_1", "--service", "svc_1", "--follow", "--plain", "--tail", "50", "--panel", server.URL, "--config-dir", s.dir}, &out, &errOut, "test")
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	mu.Lock()
	seen := append([]string(nil), uris...)
	mu.Unlock()
	if len(seen) != 3 {
		t.Fatalf("connections %v", seen)
	}
	if seen[0] != "/api/v1/orgs/org_1/services/svc_1/logs?tail=50" {
		t.Fatalf("first %s", seen[0])
	}
	if !strings.Contains(seen[1], "since=2026-01-02T03%3A04%3A06.2Z") || strings.Contains(seen[1], "tail=") {
		t.Fatalf("second %s", seen[1])
	}
	if !strings.Contains(seen[2], "since=2026-01-02T03%3A04%3A07Z") {
		t.Fatalf("third %s", seen[2])
	}
	want := "2026-01-02T03:04:05Z ins_1  one\n2026-01-02T03:04:06Z ins_1  two\n2026-01-02T03:04:06Z ins_1  two-and-a-half\n2026-01-02T03:04:07Z ins_1  three\n==> done\n"
	if out.String() != want {
		t.Fatalf("output %q", out.String())
	}
	if strings.Count(errOut.String(), "reconnecting") < 2 {
		t.Fatalf("stderr %q", errOut.String())
	}

	// --no-reconnect stops at the first drop.
	mu.Lock()
	uris = nil
	mu.Unlock()
	out.Reset()
	err = Run(context.Background(), []string{"logs", "--org", "org_1", "--service", "svc_1", "--follow", "--plain", "--no-reconnect", "--panel", server.URL, "--config-dir", s.dir}, &out, io.Discard, "test")
	if err == nil || !strings.Contains(err.Error(), "stream interrupted") {
		t.Fatalf("no-reconnect err = %v", err)
	}
	mu.Lock()
	n := len(uris)
	mu.Unlock()
	if n != 1 {
		t.Fatalf("no-reconnect connections %d", n)
	}
}
