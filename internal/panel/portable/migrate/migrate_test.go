package migrate

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestConvertCoolify(t *testing.T) {
	raw := []byte(`{
		"name": "My Coolify App",
		"git_repository": "https://github.com/acme/web.git",
		"git_branch": "main",
		"build_pack": "dockerfile",
		"dockerfile_location": "/Dockerfile.prod",
		"ports_exposes": "3000",
		"fqdn": "https://app.example.com,https://www.example.com",
		"limits_cpus": "1.5",
		"limits_memory": "1G",
		"health_check_enabled": true,
		"health_check_path": "/healthz",
		"persistent_storages": [
			{"name": "uploads", "mount_path": "/app/uploads"},
			{"name": "bad", "host_path": "/var/run/docker.sock", "mount_path": "/var/run/docker.sock"}
		],
		"environment_variables": [
			{"key": "DATABASE_URL", "value": "postgres://secret:pass@db/app", "is_build_time": false},
			{"key": "NEXT_PUBLIC_API", "value": "https://api.example.com", "is_build_time": true},
			{"key": "BERTH_ENV", "value": "hack"}
		]
	}`)
	res, err := Convert(raw, Options{Format: FormatAuto})
	if err != nil {
		t.Fatalf("Convert coolify: %v", err)
	}
	if res.Format != FormatCoolify {
		t.Fatalf("detected format = %q, want coolify", res.Format)
	}
	p := res.Document.Projects[0]
	if len(p.Services) != 1 {
		t.Fatalf("services = %d", len(p.Services))
	}
	s := p.Services[0]
	if s.Source.Type != core.SourceGit || s.Source.DockerfilePath != "Dockerfile.prod" || s.Port != 3000 {
		t.Fatalf("unexpected service: %+v", s)
	}
	if s.Resources.CPUMilli != 1500 || s.Resources.MemoryMB != 1024 || s.Health.Path != "/healthz" {
		t.Fatalf("unexpected limits/health: %+v %+v", s.Resources, s.Health)
	}
	if len(s.Volumes) != 1 || s.Volumes[0].Name != "uploads" {
		t.Fatalf("expected 1 safe volume, got %+v", s.Volumes)
	}
	env := p.Environments[0]
	if len(env.Domains) != 2 || env.Domains[0].Hostname != "app.example.com" {
		t.Fatalf("unexpected domains: %+v", env.Domains)
	}
	if len(env.Variables) != 2 {
		t.Fatalf("expected 2 valid vars (BERTH_ENV skipped), got %+v", env.Variables)
	}
	for _, v := range env.Variables {
		if v.Value != nil {
			t.Fatalf("plaintext secret leaked in variable %s", v.Key)
		}
	}
	for _, w := range res.Warnings {
		if strings.Contains(w.Message, "secret:pass") {
			t.Fatalf("secret value leaked in warning: %s", w.Message)
		}
	}
}

func TestConvertDokploy(t *testing.T) {
	raw := []byte(`{
		"name": "Billing Stack",
		"applications": [
			{
				"name": "API Server",
				"appName": "billing-api",
				"sourceType": "docker",
				"dockerImage": "ghcr.io/acme/billing:v2",
				"replicas": 2,
				"cpuLimit": "2",
				"memoryLimit": "512M",
				"env": "STRIPE_KEY=sk_live_secret\nPORT=8080\n",
				"domains": [{"host": "billing.example.com", "port": 8080}],
				"mounts": [
					{"type": "volume", "volumeName": "cache", "mountPath": "/cache"},
					{"type": "bind", "hostPath": "/etc/passwd", "mountPath": "/mnt/passwd"}
				]
			}
		],
		"postgres": [{"name": "pg-main"}]
	}`)
	res, err := Convert(raw, Options{Format: FormatAuto})
	if err != nil {
		t.Fatalf("Convert dokploy: %v", err)
	}
	if res.Format != FormatDokploy {
		t.Fatalf("format = %q, want dokploy", res.Format)
	}
	s := res.Document.Projects[0].Services[0]
	if s.Source.Type != core.SourceImage || s.Source.Image != "ghcr.io/acme/billing:v2" || s.Replicas != 1 || s.Port != 8080 {
		t.Fatalf("unexpected service (replicas must clamp to 1 when volumes are present): %+v", s)
	}
	if len(s.Volumes) != 1 || s.Volumes[0].Name != "cache" {
		t.Fatalf("bind mount must be dropped: %+v", s.Volumes)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w.Message, "sk_live_secret") {
			t.Fatalf("secret leaked in warning: %s", w.Message)
		}
	}
}

func TestConvertCapRoverVariants(t *testing.T) {
	// 1. captain-definition
	capDef := []byte(`{"schemaVersion": 2, "imageName": "nginx:1.27-alpine"}`)
	res1, err := Convert(capDef, Options{Format: FormatAuto, ProjectName: "Static Edge"})
	if err != nil || res1.Format != FormatCapRover || res1.Document.Projects[0].Services[0].Source.Image != "nginx:1.27-alpine" {
		t.Fatalf("captain-definition failed: %+v err=%v", res1, err)
	}

	// 2. CapRover app config backup
	capApp := []byte(`{
		"appName": "worker-jobs",
		"instanceCount": 3,
		"containerHttpPort": 4000,
		"notExposeAsWebApp": true,
		"envVars": [{"key": "QUEUE_SECRET", "value": "topsecret"}]
	}`)
	res2, err := Convert(capApp, Options{Format: FormatAuto})
	if err != nil || res2.Format != FormatCapRover {
		t.Fatalf("caprover app failed: %+v err=%v", res2, err)
	}
	s2 := res2.Document.Projects[0].Services[0]
	if s2.Kind != core.ServiceBackground || s2.Public || s2.Replicas != 3 {
		t.Fatalf("unexpected worker service: %+v", s2)
	}

	// 3. One-Click App v4
	oneClick := []byte(`
captainVersion: 4
services:
  $$cap_appname:
    image: ghost:5-alpine
    ports:
      - "2368:2368"
caproverOneClickApp:
  displayName: Ghost Blog
  variables:
    - id: $$cap_ghost_version
`)
	res3, err := Convert(oneClick, Options{Format: FormatAuto})
	if err != nil || res3.Format != FormatCapRover || res3.Document.Projects[0].Slug != "ghost-blog" {
		t.Fatalf("caprover one-click failed: %+v err=%v", res3, err)
	}
}

func TestConvertVercel(t *testing.T) {
	raw := []byte(`{
		"name": "marketing-site",
		"framework": "nextjs",
		"buildCommand": "pnpm build",
		"crons": [{"path": "/api/cron", "schedule": "0 * * * *"}],
		"redirects": [{"source": "/old", "destination": "/new", "permanent": true}],
		"env": {"RESEND_API_KEY": "re_secret"}
	}`)
	res, err := Convert(raw, Options{Format: FormatAuto})
	if err != nil || res.Format != FormatVercel {
		t.Fatalf("Convert vercel: %+v err=%v", res, err)
	}
	if res.Document.Projects[0].Slug != "marketing-site" || len(res.Document.Projects[0].Environments[0].Variables) != 1 {
		t.Fatalf("unexpected vercel doc: %+v", res.Document.Projects[0])
	}
}

func TestConvertCompose(t *testing.T) {
	raw := []byte(`
name: analytics-stack
services:
  web:
    image: ghcr.io/acme/web:latest
    ports:
      - "8080:3000"
    command: "node server.js --port 3000"
    privileged: true
    volumes:
      - webdata:/app/data
      - ./local:/mnt/bad
      - /var/run/docker.sock:/var/run/docker.sock
    labels:
      - "traefik.http.routers.web.rule=Host(` + "`" + `analytics.example.com` + "`" + `)"
    environment:
      - API_SECRET=dontleak
      - NODE_ENV=production
    deploy:
      replicas: 2
      resources:
        limits:
          cpus: "1.0"
          memory: 512M
`)
	res, err := Convert(raw, Options{Format: FormatAuto})
	if err != nil || res.Format != FormatCompose {
		t.Fatalf("Convert compose: %+v err=%v", res, err)
	}
	p := res.Document.Projects[0]
	s := p.Services[0]
	if s.Port != 3000 || s.Replicas != 1 || len(s.Command) != 4 || len(s.Volumes) != 1 || s.Volumes[0].Name != "webdata" {
		t.Fatalf("unexpected compose service (replicas must clamp to 1 when volumes are present): %+v", s)
	}
	if len(p.Environments[0].Domains) != 1 || p.Environments[0].Domains[0].Hostname != "analytics.example.com" {
		t.Fatalf("expected extracted traefik domain, got %+v", p.Environments[0].Domains)
	}
}

func TestConvertRailwayRenderFlyHerokuAndSmartDB(t *testing.T) {
	// 1. Railway JSON with sleepApplication -> ScaleToZero enabled.
	railway := []byte(`{
		"build": {"builder": "DOCKERFILE", "dockerfilePath": "Dockerfile.prod"},
		"deploy": {"startCommand": "node server.js", "healthcheckPath": "/healthz", "numReplicas": 2, "sleepApplication": true}
	}`)
	res, err := Convert(railway, Options{Format: FormatAuto, ProjectName: "Shop API"})
	if err != nil || res.Format != FormatRailway {
		t.Fatalf("railway convert: %+v err=%v", res, err)
	}
	rs := res.Document.Projects[0].Services[0]
	if rs.ScaleToZero == nil || !rs.ScaleToZero.Enabled || rs.Health.Path != "/healthz" || rs.Replicas != 2 {
		t.Fatalf("unexpected railway service: %+v", rs)
	}

	// 2. Render YAML with web + worker + managed database recommendation.
	render := []byte(`
services:
  - type: web
    name: web-api
    repo: https://github.com/acme/web
    branch: main
    healthCheckPath: /ready
    envVars:
      - key: DATABASE_URL
        value: postgres://secret
  - type: worker
    name: mail-worker
    repo: https://github.com/acme/web
    startCommand: node worker.js
databases:
  - name: main-pg
`)
	res, err = Convert(render, Options{Format: FormatAuto})
	if err != nil || res.Format != FormatRender {
		t.Fatalf("render convert: %+v err=%v", res, err)
	}
	if len(res.Document.Projects[0].Services) != 2 {
		t.Fatalf("expected 2 render services, got %d", len(res.Document.Projects[0].Services))
	}
	hasPGWarn := false
	for _, w := range res.Warnings {
		if strings.Contains(w.Message, "Managed PostgreSQL") {
			hasPGWarn = true
		}
		if strings.Contains(w.Message, "postgres://secret") {
			t.Fatalf("secret leaked in warning: %s", w.Message)
		}
	}
	if !hasPGWarn {
		t.Fatalf("expected managed postgres warning, got %+v", res.Warnings)
	}

	// 3. Fly.io fly.toml (TOML parsing + auto_stop_machines -> ScaleToZero).
	fly := []byte(`
app = "edge-demo"
primary_region = "nrt"

[build]
  image = "ghcr.io/acme/demo:1.2"

[http_service]
  internal_port = 8080
  auto_stop_machines = "stop"
  min_machines_running = 0

[env]
  API_TOKEN = "supersecret"
`)
	res, err = Convert(fly, Options{Format: FormatAuto})
	if err != nil || res.Format != FormatFly {
		t.Fatalf("fly convert: %+v err=%v", res, err)
	}
	fs := res.Document.Projects[0].Services[0]
	if fs.Port != 8080 || fs.Source.Image != "ghcr.io/acme/demo:1.2" || fs.ScaleToZero == nil || !fs.ScaleToZero.Enabled {
		t.Fatalf("unexpected fly service: %+v", fs)
	}
	for _, v := range res.Document.Projects[0].Environments[0].Variables {
		if v.Value != nil {
			t.Fatalf("fly env value must be nil")
		}
	}

	// 4. Heroku app.json + Procfile.
	heroku := []byte(`{
		"name": "billing",
		"repository": "https://github.com/acme/billing",
		"addons": ["heroku-postgresql:essential-0", "heroku-redis:mini"],
		"env": {"STRIPE_KEY": {"value": "sk_live_secret"}}
	}`)
	res, err = Convert(heroku, Options{Format: FormatAuto})
	if err != nil || res.Format != FormatHeroku {
		t.Fatalf("heroku app.json convert: %+v err=%v", res, err)
	}
	procfile := []byte("web: bundle exec puma -p 3000\nworker: bundle exec sidekiq\n")
	resP, err := Convert(procfile, Options{Format: FormatAuto, ProjectName: "Rails App"})
	if err != nil || resP.Format != FormatHeroku || len(resP.Document.Projects[0].Services) != 2 {
		t.Fatalf("heroku procfile convert: %+v err=%v", resP, err)
	}

	// 5. Smart Database Detection on Docker Compose.
	composeDB := []byte(`
services:
  api:
    image: nginx:alpine
    ports: ["8080:80"]
  db:
    image: postgres:16-alpine
  cache:
    image: valkey/valkey:8
`)
	resDB, err := Convert(composeDB, Options{Format: FormatAuto})
	if err != nil {
		t.Fatalf("compose db convert: %v", err)
	}
	foundPG, foundRedis := false, false
	for _, w := range resDB.Warnings {
		if strings.Contains(w.Message, "Managed PostgreSQL") {
			foundPG = true
		}
		if strings.Contains(w.Message, "Managed Redis") {
			foundRedis = true
		}
	}
	if !foundPG || !foundRedis {
		t.Fatalf("expected smart DB warnings for postgres + valkey, got %+v", resDB.Warnings)
	}
}

func TestConvertSecurityAndNormalizationRegressions(t *testing.T) {
	// 1. Fly.toml array-of-tables ([[mounts]], [[services]]) + int64 normalization.
	fly := []byte(`
app = "fly-mounts"
[build]
  image = "ghcr.io/acme/app:v1"
[[services]]
  internal_port = 3000
  min_machines_running = 2
[[mounts]]
  source = "appdata"
  destination = "/var/lib/app"
`)
	res, err := Convert(fly, Options{Format: FormatAuto})
	if err != nil || res.Format != FormatFly {
		t.Fatalf("fly [[services]]/[[mounts]] convert: %+v err=%v", res, err)
	}
	fs := res.Document.Projects[0].Services[0]
	if fs.Port != 3000 || len(fs.Volumes) != 1 || fs.Volumes[0].Name != "appdata" || fs.Replicas != 1 || fs.ScaleToZero != nil {
		t.Fatalf("unexpected fly mount service: %+v", fs)
	}

	// 2. Multiline .env PEM secret must NOT leak into skipped-key warnings.
	dokployPEM := []byte(`{
		"name": "Cert App",
		"applications": [{
			"name": "cert-svc",
			"appName": "cert-svc",
			"sourceType": "docker",
			"dockerImage": "nginx:alpine",
			"env": "PRIVATE_KEY=\"-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSj\n-----END PRIVATE KEY-----\"\nINVALID KEY WITH SECRET_VALUE_12345=1\n"
		}]
	}`)
	resPEM, err := Convert(dokployPEM, Options{Format: FormatDokploy})
	if err != nil {
		t.Fatalf("dokploy multiline env: %v", err)
	}
	for _, w := range resPEM.Warnings {
		if strings.Contains(w.Message, "MIIEvQIBADAN") || strings.Contains(w.Message, "SECRET_VALUE_12345") {
			t.Fatalf("warning leaked sensitive env content: %s", w.Message)
		}
	}

	// 3. Coolify host_path must be checked before name; Compose long-syntax type: bind dropped.
	coolifyHost := []byte(`{
		"name": "HostBind",
		"build_pack": "dockerimage",
		"image": "nginx:alpine",
		"persistent_storages": [
			{"name": "innocent-name", "host_path": "/etc", "mount_path": "/mnt/etc"}
		]
	}`)
	resCH, err := Convert(coolifyHost, Options{Format: FormatCoolify})
	if err != nil {
		t.Fatalf("coolify host_path: %v", err)
	}
	if len(resCH.Document.Projects[0].Services[0].Volumes) != 0 {
		t.Fatalf("coolify host_path bind mount must be dropped, got %+v", resCH.Document.Projects[0].Services[0].Volumes)
	}

	composeBind := []byte(`
services:
  app:
    image: nginx:alpine
    ports: ["80:80"]
    volumes:
      - type: bind
        source: named-looking-bind
        target: /data
`)
	resCB, err := Convert(composeBind, Options{Format: "docker-compose"})
	if err != nil || resCB.Format != FormatCompose {
		t.Fatalf("docker-compose alias failed: %+v err=%v", resCB, err)
	}
	if len(resCB.Document.Projects[0].Services[0].Volumes) != 0 {
		t.Fatalf("compose type:bind must be dropped, got %+v", resCB.Document.Projects[0].Services[0].Volumes)
	}

	// 4. YAML alias bomb rejected.
	yamlBomb := []byte("a: &a [1, 2]\nb: *a\nservices:\n  web:\n    image: nginx\n")
	if _, err := Convert(yamlBomb, Options{Format: FormatCompose}); err == nil {
		t.Fatalf("expected YAML alias bomb to be rejected")
	}
}
