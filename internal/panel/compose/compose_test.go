package compose

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func parse(t *testing.T, doc string, opt Options) *Plan {
	t.Helper()
	p, err := Parse(context.Background(), []byte(doc), opt)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return p
}

func find(p *Plan, name string) *Planned {
	for _, s := range p.Services {
		if s.ComposeName == name {
			return s
		}
	}
	return nil
}

func hasWarning(p *Plan, service, key string) bool {
	for _, w := range p.Warnings {
		if w.Service == service && w.Key == key {
			return true
		}
	}
	return false
}

func TestParseFullApp(t *testing.T) {
	doc := `
name: shop
services:
  web:
    image: ghcr.io/acme/web:1.4.2
    ports: ["8080:3000", "9229"]
    environment:
      DATABASE_URL: postgres://u:p@db:5432/app
      EMPTY:
      lower_case: x
      "bad-key": y
    command: npm run start -- --port 3000
    entrypoint: ["/bin/tini", "--"]
    healthcheck:
      test: ["CMD-SHELL", "curl -fsS http://localhost:3000/api/health?full=1 || exit 1"]
      interval: 5s
      timeout: 3s
      start_period: 90s
    depends_on:
      db:
        condition: service_healthy
    deploy:
      replicas: 3
      resources:
        limits: {cpus: "0.5", memory: 256M}
  db:
    image: postgres:17.11-alpine
    environment: [POSTGRES_PASSWORD=s3cret]
    volumes: [pgdata:/var/lib/postgresql/data]
    healthcheck:
      test: ["CMD", "pg_isready"]
    deploy: {replicas: 2}
volumes:
  pgdata: {}
`
	p := parse(t, doc, Options{})
	if len(p.Services) != 2 || p.Services[0].ComposeName != "db" || p.Services[1].ComposeName != "web" {
		t.Fatalf("order = %+v", p.Services)
	}
	web := find(p, "web").Service
	if web.Source.Type != core.SourceImage || web.Source.Image != "ghcr.io/acme/web:1.4.2" || web.Port != 3000 || !web.Public {
		t.Errorf("web source/port: %+v", web)
	}
	if web.Replicas != 3 || web.Resources.CPUMilli != 500 || web.Resources.MemoryMB != 256 || web.Stateful {
		t.Errorf("web resources: %+v", web)
	}
	if got := strings.Join(web.Command, "|"); got != "npm|run|start|--|--port|3000" {
		t.Errorf("command = %q", got)
	}
	if web.Health.Path != "/api/health?full=1" || web.Health.IntervalSeconds != 5 || web.Health.TimeoutSeconds != 3 || web.Health.StartTimeoutSecs != 150 {
		t.Errorf("health = %+v", web.Health)
	}
	wv := find(p, "web")
	if strings.Join(wv.Variables, ",") != "DATABASE_URL,lower_case" || wv.Values()["DATABASE_URL"] != "postgres://u:p@db:5432/app" {
		t.Errorf("web vars = %v", wv.Variables)
	}
	db := find(p, "db").Service
	if !db.Stateful || db.Strategy != core.StrategyRecreate || db.Replicas != 1 || len(db.Volumes) != 1 ||
		db.Volumes[0] != (core.Volume{Name: "pgdata", MountPath: "/var/lib/postgresql/data"}) || db.Port != 0 || db.Public {
		t.Errorf("db = %+v", db)
	}
	if db.Health.Path != "" {
		t.Error("pg_isready must become TCP")
	}
	for _, w := range [][2]string{{"web", "ports"}, {"web", "environment"}, {"web", "entrypoint"}, {"web", "depends_on"},
		{"db", "healthcheck"}, {"db", "deploy.replicas"}} {
		if !hasWarning(p, w[0], w[1]) {
			t.Errorf("missing warning %v; got %+v", w, p.Warnings)
		}
	}
	// Warnings never contain variable values.
	for _, w := range p.Warnings {
		if strings.Contains(w.Message, "s3cret") || strings.Contains(w.Message, "postgres://") {
			t.Errorf("warning leaks a value: %+v", w)
		}
	}
}

func TestParseUnsupportedKeysWarn(t *testing.T) {
	doc := `
services:
  app:
    image: nginx:1.27
    privileged: true
    cap_add: [NET_ADMIN]
    devices: ["/dev/fuse:/dev/fuse"]
    network_mode: host
    pid: host
    ipc: host
    extra_hosts: ["a:1.2.3.4"]
    secrets: [tok]
    configs: [cfg]
    restart: always
    user: "0"
    sysctls: {net.core.somaxconn: 1024}
    deploy:
      placement: {constraints: [node.role==manager]}
    x-custom: ok
secrets:
  tok: {file: /etc/shadow}
configs:
  cfg: {file: /etc/passwd}
networks:
  front: {}
x-anchors: {}
`
	p := parse(t, doc, Options{})
	for _, k := range []string{"privileged", "cap_add", "devices", "network_mode", "pid", "ipc", "extra_hosts", "secrets",
		"configs", "restart", "user", "sysctls", "deploy.placement"} {
		if !hasWarning(p, "app", k) {
			t.Errorf("no warning for %s: %+v", k, p.Warnings)
		}
	}
	for _, k := range []string{"secrets", "configs", "networks"} {
		if !hasWarning(p, "", k) {
			t.Errorf("no top-level warning for %s", k)
		}
	}
	if hasWarning(p, "app", "x-custom") || hasWarning(p, "", "x-anchors") {
		t.Error("extension keys must not warn")
	}
}

func TestParseRejects(t *testing.T) {
	cases := []struct {
		name, doc, want string
		opt             Options
	}{
		{"build without repo", "services:\n  api:\n    build: .\n", "give repo_url", Options{}},
		{"bind mount", "services:\n  api:\n    image: a:1\n    volumes: ['./data:/data']\n", "bind mount", Options{}},
		{"absolute host path", "services:\n  api:\n    image: a:1\n    volumes: ['/var/run/docker.sock:/var/run/docker.sock']\n", "bind mount", Options{}},
		{"no image", "services:\n  api:\n    command: [x]\n", "neither an image nor a build", Options{}},
		{"cycle", "services:\n  a:\n    image: a:1\n    depends_on: [b]\n  b:\n    image: b:1\n    depends_on: [a]\n", "cycle", Options{}},
		{"remote build context", "services:\n  api:\n    build: https://github.com/x/y.git\n", "remote URL", Options{RepoURL: "https://github.com/acme/app"}},
		{"slug clash", "services:\n  my_app:\n    image: a:1\n  my-app:\n    image: b:1\n", "same service name", Options{}},
		{"not yaml", "services: [", "not valid", Options{}},
		{"empty", "{}", "empty", Options{}},
		{"unknown key", "services:\n  a:\n    image: a:1\n    frobnicate: 1\n", "frobnicate", Options{}},
		{"bad volume name", "services:\n  api:\n    image: a:1\n    volumes: ['Bad Name!:/data']\n", "", Options{}},
		{"inline dockerfile", "services:\n  api:\n    build:\n      context: .\n      dockerfile_inline: FROM scratch\n", "dockerfile_inline", Options{RepoURL: "https://github.com/acme/app"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse(context.Background(), []byte(c.doc), c.opt)
			var ce *Error
			if !errors.As(err, &ce) || !errors.Is(err, core.ErrInvalid) {
				t.Fatalf("want *Error, got %v", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q does not mention %q", err, c.want)
			}
		})
	}
}

func TestParseBuildWithRepo(t *testing.T) {
	doc := `
services:
  api:
    build:
      context: ./services/api
      dockerfile: Dockerfile.prod
      args: {NODE_ENV: production}
    expose: ["4000"]
`
	p := parse(t, doc, Options{RepoURL: "https://github.com/acme/app", Branch: "main"})
	s := find(p, "api").Service
	if s.Source.Type != core.SourceGit || s.Source.RepoURL != "https://github.com/acme/app" || s.Source.Branch != "main" ||
		s.Source.Subdir != "services/api" || s.Source.DockerfilePath != "Dockerfile.prod" {
		t.Fatalf("source = %+v", s.Source)
	}
	if s.Port != 4000 || s.Public {
		t.Fatalf("expose-only service: port %d public %v", s.Port, s.Public)
	}
	if !hasWarning(p, "api", "build.args") {
		t.Error("build args must warn")
	}
}

func TestParseNeverReadsFiles(t *testing.T) {
	doc := `
include: [/etc/passwd]
services:
  a:
    image: a:1
    env_file: [/etc/passwd]
    extends: {file: /etc/passwd, service: x}
    labels: {x: y}
`
	p := parse(t, doc, Options{})
	a := find(p, "a")
	if len(a.Variables) != 0 {
		t.Fatalf("variables from env_file: %v", a.Variables)
	}
	for _, k := range []string{"env_file", "extends", "labels"} {
		if !hasWarning(p, "a", k) {
			t.Errorf("no warning for %s", k)
		}
	}
	if !hasWarning(p, "", "include") {
		t.Error("include must warn")
	}
}

func TestParseInterpolation(t *testing.T) {
	doc := `
services:
  a:
    image: "nginx:${TAG:-1.27}"
    environment:
      SECRET: ${APP_SECRET}
      HOME_DIR: ${HOME}
      LITERAL: "$$NOT_A_VAR"
`
	p := parse(t, doc, Options{Env: map[string]string{"APP_SECRET": "topsecret"}})
	a := find(p, "a")
	if a.Service.Source.Image != "nginx:1.27" {
		t.Errorf("image = %s", a.Service.Source.Image)
	}
	v := a.Values()
	if v["SECRET"] != "topsecret" || v["HOME_DIR"] != "" || v["LITERAL"] != "$NOT_A_VAR" {
		t.Errorf("values = %v", v)
	}
	if !hasWarning(p, "", "${HOME}") {
		t.Errorf("missing variable must warn (the process environment is never used): %+v", p.Warnings)
	}
}

func TestHealthMapping(t *testing.T) {
	cases := []struct {
		test     string
		port     string
		wantPath string
	}{
		{`["CMD", "wget", "-qO-", "http://127.0.0.1:8080/healthz"]`, "8080", "/healthz"},
		{`["CMD-SHELL", "wget --spider -q http://localhost:8080 || exit 1"]`, "8080", "/"},
		{`curl -f http://localhost:9000/health`, "8080", ""}, // other port: TCP
		{`["CMD", "node", "healthcheck.js"]`, "8080", ""},
		{`["CMD-SHELL", "nc -z localhost 8080"]`, "8080", ""},
	}
	for _, c := range cases {
		doc := "services:\n  a:\n    image: a:1\n    ports: ['" + c.port + "']\n    healthcheck:\n      test: " + c.test + "\n"
		p := parse(t, doc, Options{})
		if got := find(p, "a").Service.Health.Path; got != c.wantPath {
			t.Errorf("%s: path %q, want %q", c.test, got, c.wantPath)
		}
	}
}

func TestSlugify(t *testing.T) {
	for in, want := range map[string]string{"My App": "my-app", "db_1": "db-1", "__x__": "x", "Ünïcode": "n-code"} {
		if got := Slugify(in); got != want {
			t.Errorf("Slugify(%q) = %q, want %q", in, got, want)
		}
	}
}
