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
      "bad key": y
      discovery.type: single-node
      plugins.security.disabled: "true"
      my-key: "1"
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
	if got := strings.Join(web.Entrypoint, "|"); got != "/bin/tini|--" {
		t.Errorf("entrypoint = %q", got)
	}
	if got := strings.Join(web.Command, "|"); got != "npm|run|start|--|--port|3000" {
		t.Errorf("command = %q", got)
	}
	if web.Health.Path != "/api/health?full=1" || web.Health.IntervalSeconds != 5 || web.Health.TimeoutSeconds != 3 || web.Health.StartTimeoutSecs != 150 {
		t.Errorf("health = %+v", web.Health)
	}
	wv := find(p, "web")
	if strings.Join(wv.Variables, ",") != "DATABASE_URL,discovery.type,lower_case,my-key,plugins.security.disabled" || wv.Values()["DATABASE_URL"] != "postgres://u:p@db:5432/app" {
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
	for _, w := range [][2]string{{"web", "ports"}, {"web", "environment"}, {"web", "depends_on"},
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
    restart: always
    user: "0"
    sysctls: {net.core.somaxconn: 1024}
    deploy:
      placement: {constraints: [node.role==manager]}
    x-custom: ok
secrets:
  tok: {file: /etc/shadow}
networks:
  front: {}
x-anchors: {}
`
	p := parse(t, doc, Options{})
	for _, k := range []string{"privileged", "cap_add", "devices", "network_mode", "pid", "ipc", "extra_hosts", "secrets",
		"restart", "sysctls", "deploy.placement"} {
		if !hasWarning(p, "app", k) {
			t.Errorf("no warning for %s: %+v", k, p.Warnings)
		}
	}
	for _, k := range []string{"secrets", "networks"} {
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
		{"system mount", "services:\n  api:\n    image: a:1\n    volumes: ['data:/etc/app/data']\nvolumes:\n  data: {}\n", "outside system directories", Options{}},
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

func TestComposeOTelExtension(t *testing.T) {
	doc := `
services:
  api:
    image: nginx:1.27
    ports: ["8080"]
    x-berth-otel:
      mode: on
      service_name: checkout-api
      protocol: grpc
      traces_sampler_ratio: 0.5
      slow_threshold_ms: 350
      signals: [traces, metrics]
      browser_rum: true
      browser_allowed_origins:
        - https://app.example.com
`
	p := parse(t, doc, Options{})
	api := find(p, "api")
	if api == nil || api.Service.OTel == nil {
		t.Fatalf("expected OTel config on api, got %+v", api)
	}
	o := api.Service.OTel
	if o.Mode != "on" || o.ServiceName != "checkout-api" || o.Protocol != "grpc" || o.SlowThresholdMS != 350 || !o.BrowserRUM || len(o.BrowserAllowedOrigins) != 1 || o.BrowserAllowedOrigins[0] != "https://app.example.com" {
		t.Fatalf("unexpected parsed x-berth-otel: %+v", o)
	}
	if len(p.Warnings) != 0 {
		t.Fatalf("x-berth-otel should not emit unsupported key warnings: %+v", p.Warnings)
	}

	// Hook scripts, unknown keys, and wildcard browser origins are rejected.
	for name, bad := range map[string]string{
		"script":   "services:\n  a:\n    image: a:1\n    x-berth-otel:\n      mode: on\n      sampling_script: 'export default () => ({})'\n",
		"unknown":  "services:\n  a:\n    image: a:1\n    x-berth-otel:\n      mode: on\n      bogus: true\n",
		"wildcard": "services:\n  a:\n    image: a:1\n    x-berth-otel:\n      browser_rum: true\n      browser_allowed_origins: ['https://*.example.com']\n",
	} {
		if _, err := Parse(context.Background(), []byte(bad), Options{}); err == nil {
			t.Errorf("%s: expected error, got nil", name)
		}
	}
}

func TestComposeExposeExtraPorts(t *testing.T) {
	doc := `
services:
  otel-lgtm:
    image: grafana/otel-lgtm:0.11.4
    ports: ["3000"]
    expose: ["4318", "4317", "3000", "4317/tcp"]
  victoriatraces:
    image: victoriametrics/victoria-traces:v0.13.0
    ports: ["10428"]
    expose: ["4317"]
  jaeger:
    image: jaegertracing/jaeger:2.6.0
    ports: ["16686"]
    expose: ["4317", "4318"]
  many:
    image: example/app:1
    ports: ["8080"]
    expose: ["9002", "9001", "9003", "9004", "9005", "9006/udp"]
  expose-only:
    image: example/internal:1
    expose: ["4000", "4318", "4317"]
`
	p := parse(t, doc, Options{})
	check := func(name string, wantPort int, wantExtra []int) {
		t.Helper()
		s := find(p, name)
		if s == nil {
			t.Fatalf("service %s missing", name)
		}
		if s.Service.Port != wantPort {
			t.Errorf("%s: Port = %d, want %d", name, s.Service.Port, wantPort)
		}
		if len(s.Service.ExtraPorts) != len(wantExtra) {
			t.Fatalf("%s: ExtraPorts = %v, want %v", name, s.Service.ExtraPorts, wantExtra)
		}
		for i := range wantExtra {
			if s.Service.ExtraPorts[i] != wantExtra[i] {
				t.Fatalf("%s: ExtraPorts = %v, want %v", name, s.Service.ExtraPorts, wantExtra)
			}
		}
	}
	check("otel-lgtm", 3000, []int{4317, 4318})
	check("victoriatraces", 10428, []int{4317})
	check("jaeger", 16686, []int{4317, 4318})
	check("many", 8080, []int{9001, 9002, 9003, 9004})
	check("expose-only", 4000, []int{4317, 4318})
	if !hasWarning(p, "many", "expose") {
		t.Fatalf("expected expose warning for >4 extra ports and UDP port: %+v", p.Warnings)
	}
	if hasWarning(p, "otel-lgtm", "expose") || hasWarning(p, "victoriatraces", "expose") || hasWarning(p, "jaeger", "expose") {
		t.Fatalf("unexpected expose warning on OTel templates: %+v", p.Warnings)
	}
}

func TestSharedNamedVolumeWarns(t *testing.T) {
	doc := `
services:
  web:
    image: a:1
    volumes: [uploads:/uploads, solo:/solo]
  worker:
    image: a:1
    volumes: [uploads:/uploads]
  other:
    image: a:1
    volumes: ['/anon', 'xvol:/x']
volumes:
  uploads: {}
  solo: {}
  xvol: {}
`
	p := parse(t, doc, Options{})
	var got []Warning
	for _, w := range p.Warnings {
		if w.Key == "volumes" && strings.Contains(w.Message, "not shared") {
			got = append(got, w)
		}
	}
	if len(got) != 1 || !strings.Contains(got[0].Message, "uploads") || !strings.Contains(got[0].Message, "web, worker") {
		t.Fatalf("warnings = %+v", p.Warnings)
	}
}

func TestParseUser(t *testing.T) {
	for _, c := range []struct{ user, want string }{{"1000:1000", "1000:1000"}, {"node", "node"}, {"0", "0"}, {"", ""}} {
		doc := "services:\n  app:\n    image: a:1\n"
		if c.user != "" {
			doc += "    user: \"" + c.user + "\"\n"
		}
		p := parse(t, doc, Options{})
		if got := find(p, "app").Service.User; got != c.want {
			t.Errorf("user %q: service user %q, want %q", c.user, got, c.want)
		}
		if hasWarning(p, "app", "user") {
			t.Errorf("user %q: unexpected warning", c.user)
		}
	}
	_, err := Parse(context.Background(), []byte("services:\n  app:\n    image: a:1\n    user: \"a b;c\"\n"), Options{})
	if err == nil || !strings.Contains(err.Error(), "user") {
		t.Fatalf("invalid user accepted: %v", err)
	}
}

// A PORT in the file wins at run time, so the import must not say Berth overrides it; a PORT that
// differs from the container port is still worth a note, because traffic goes to the latter.
func TestParsePortVariableWarning(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		warns     bool
	}{
		{"same as the container port", `PORT: "3000"`, false},
		{"different", `PORT: "3001"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := parse(t, "services:\n  web:\n    image: ghcr.io/acme/web:1\n    ports: [\"3000\"]\n    environment:\n      "+tc.env+"\n", Options{})
			if got := hasWarning(p, "web", "environment"); got != tc.warns {
				t.Fatalf("warning = %v, want %v: %+v", got, tc.warns, p.Warnings)
			}
			for _, w := range p.Warnings {
				if strings.Contains(w.Message, "overridden") || strings.Contains(w.Message, "set by Berth") {
					t.Fatalf("stale warning: %q", w.Message)
				}
				if tc.warns && !strings.Contains(w.Message, "kept as written") {
					t.Fatalf("warning %q", w.Message)
				}
			}
		})
	}
}

func TestComposeKindExtension(t *testing.T) {
	doc := `
services:
  rpc:
    image: grpc:1
    ports: ["50051"]
    x-berth-kind: grpc
    healthcheck:
      test: ["CMD", "curl", "-f", "http://localhost:50051/health"]
  web:
    image: nginx:1.27
    ports: ["8080"]
`
	p := parse(t, doc, Options{})
	rpc, web := find(p, "rpc"), find(p, "web")
	if rpc.Service.Kind != core.ServiceGRPC || rpc.Service.Health.Path != "" || rpc.Service.Port != 50051 {
		t.Fatalf("grpc service: %+v", rpc.Service)
	}
	if web.Service.Kind != core.ServiceHTTP {
		t.Fatalf("default kind %q", web.Service.Kind)
	}
	if _, err := Parse(context.Background(), []byte("services:\n  a:\n    image: a:1\n    ports: [\"1\"]\n    x-berth-kind: tcp\n"), Options{}); err == nil || !strings.Contains(err.Error(), "x-berth-kind") {
		t.Fatalf("bad kind: %v", err)
	}
}

func warningMessage(p *Plan, service, key string) string {
	for _, w := range p.Warnings {
		if w.Service == service && w.Key == key {
			return w.Message
		}
	}
	return ""
}

// A second ports entry is an internal extra port, exactly like expose, and the warning says so.
func TestSecondPortsEntryBecomesExtraPort(t *testing.T) {
	p := parse(t, "services:\n  forgejo:\n    image: f:1\n    ports: [\"3000\", \"2222\", \"2222\", \"3000\"]\n    expose: [\"2222\", \"9000\"]\n", Options{})
	s := find(p, "forgejo").Service
	if s.Port != 3000 || !s.Public || len(s.ExtraPorts) != 2 || s.ExtraPorts[0] != 2222 || s.ExtraPorts[1] != 9000 {
		t.Fatalf("port %d extra %v", s.Port, s.ExtraPorts)
	}
	if m := warningMessage(p, "forgejo", "ports"); !strings.Contains(m, "internal extra port") || strings.Contains(m, "only inside the environment network") {
		t.Fatalf("warning: %q", m)
	}
}

// UDP and SCTP between services are not forwarded: they are dropped with a warning, never
// turned into TCP extra ports.
func TestUDPAndSCTPPortsAreDroppedWithWarning(t *testing.T) {
	p := parse(t, "services:\n  dns:\n    image: d:1\n    ports: [\"3000\", \"5353:53/udp\"]\n    expose: [\"53\", \"53/udp\", \"7000/sctp\"]\n", Options{})
	s := find(p, "dns").Service
	if len(s.ExtraPorts) != 1 || s.ExtraPorts[0] != 53 {
		t.Fatalf("extra %v, want only the TCP 53", s.ExtraPorts)
	}
	n := 0
	for _, w := range p.Warnings {
		if w.Service == "dns" && (w.Key == "expose" || w.Key == "ports") && strings.Contains(w.Message, "x-berth-public-ports") {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("want 3 unsupported-protocol warnings, got %d: %+v", n, p.Warnings)
	}
}

func TestUnknownBerthExtensionWarns(t *testing.T) {
	p := parse(t, "services:\n  a:\n    image: a:1\n    ports: [\"80\"]\n    x-berth-knid: grpc\n    x-other: 1\n    x-berth-kind: http\n", Options{})
	m := warningMessage(p, "a", "x-berth-knid")
	if !strings.Contains(m, "x-berth-knid") || !strings.Contains(m, "x-berth-kind") || !strings.Contains(m, "x-berth-public-ports") || !strings.Contains(m, "x-berth-otel") {
		t.Fatalf("warning: %q", m)
	}
	if hasWarning(p, "a", "x-berth-kind") || hasWarning(p, "a", "x-other") {
		t.Fatalf("known or foreign extension warned: %+v", p.Warnings)
	}
}

func TestPublicPortsExtension(t *testing.T) {
	p := parse(t, "services:\n  dns:\n    image: d:1\n    ports: [\"3000\"]\n    x-berth-public-ports: [\"2222/tcp\", \"53/udp\", 2223, \"25\"]\n", Options{})
	got := find(p, "dns").PublicPorts
	want := []PublicPortSpec{{2222, core.PublicPortTCP}, {53, core.PublicPortUDP}, {2223, core.PublicPortTCP}, {25, core.PublicPortTCP}}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %+v want %+v", got, want)
		}
	}
	for name, doc := range map[string]string{
		"not a list":   "x-berth-public-ports: 2222",
		"bad protocol": "x-berth-public-ports: [\"2222/sctp\"]",
		"bad port":     "x-berth-public-ports: [\"70000\"]",
		"duplicate":    "x-berth-public-ports: [\"22\", \"22/tcp\"]",
		"expose clash": "expose: [\"2222\"]\n    x-berth-public-ports: [\"2222\"]",
		"replicas":     "deploy: {replicas: 2}\n    x-berth-public-ports: [\"2222\"]",
		"grpc":         "x-berth-kind: grpc\n    x-berth-public-ports: [\"2222\"]",
		"too many":     "x-berth-public-ports: [\"1\",\"2\",\"3\",\"4\",\"5\",\"6\",\"7\",\"8\",\"9\"]",
	} {
		_, err := Parse(context.Background(), []byte("services:\n  a:\n    image: a:1\n    ports: [\"3000\"]\n    "+doc+"\n"), Options{})
		if err == nil || !strings.Contains(err.Error(), "x-berth-public-ports") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := Parse(context.Background(), []byte("services:\n  a:\n    image: a:1\n    ports: [\"3000\", \"2222\"]\n    x-berth-public-ports: [\"2222\"]\n"), Options{}); err == nil || !strings.Contains(err.Error(), "x-berth-public-ports") {
		t.Errorf("second ports entry clash: %v", err)
	}
	// The same container port may be the service port and public (HTTP and TCP), and a UDP port
	// may share a number with an internal TCP extra port.
	parse(t, "services:\n  a:\n    image: a:1\n    ports: [\"3000\"]\n    expose: [\"53\"]\n    x-berth-public-ports: [\"3000\", \"53/udp\"]\n", Options{})
}

func TestStopGraceDefaultsByVolumes(t *testing.T) {
	p := parse(t, `
services:
  db:
    image: a:1
    volumes: [data:/data]
  cache:
    image: a:1
  slow:
    image: a:1
    volumes: [slow:/sdata]
    stop_grace_period: 90s
  quick:
    image: a:1
    volumes: [qvol:/qdata]
    stop_grace_period: 5s
volumes:
  data: {}
  slow: {}
  qvol: {}
`, Options{})
	for name, want := range map[string]int{"db": 30, "cache": 10, "slow": 90, "quick": 5} {
		if got := find(p, name).Service.StopGrace; got != want {
			t.Errorf("%s: StopGrace = %d, want %d", name, got, want)
		}
	}
}
