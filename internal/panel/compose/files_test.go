package compose

import (
	"strings"
	"testing"
)

func TestParseConfigs(t *testing.T) {
	doc := `
services:
  prom:
    image: prom/prometheus:v3.0.0
    entrypoint: /bin/prometheus --config.file=/etc/prometheus/prometheus.yml --web.config.file="/etc/prometheus/web config.yml"
    configs:
      - source: prom
        target: /etc/prometheus/prometheus.yml
        mode: 0440
        uid: "65534"
        gid: "65534"
      - web
  other:
    image: busybox
    entrypoint: ["/bin/sh", "-c"]
    command: ["true"]
configs:
  prom:
    content: |
      scrape_configs:
        - job_name: self
          static_configs: [{targets: ["localhost:9090"]}]
  web:
    content: "user: ${WEB_USER:-admin}\nliteral: $$HOME\nhash: $$2y$$10$$abc\n"
`
	p := parse(t, doc, Options{Env: map[string]string{"WEB_USER": "ops"}})
	prom := find(p, "prom")
	if got := strings.Join(prom.Service.Entrypoint, "|"); got != `/bin/prometheus|--config.file=/etc/prometheus/prometheus.yml|--web.config.file=/etc/prometheus/web config.yml` {
		t.Errorf("string entrypoint split as %q", got)
	}
	if got := strings.Join(find(p, "other").Service.Entrypoint, "|"); got != "/bin/sh|-c" {
		t.Errorf("list entrypoint %q", got)
	}
	if len(prom.Files) != 2 {
		t.Fatalf("files %+v", prom.Files)
	}
	byPath := map[string]PlannedFile{}
	for _, f := range prom.Files {
		byPath[f.Path] = f
	}
	pf := byPath["/etc/prometheus/prometheus.yml"]
	if pf.Mode != 0o440 || pf.UID != 65534 || pf.GID != 65534 || !strings.HasPrefix(pf.content, "scrape_configs:") || pf.Size != len(pf.content) {
		t.Errorf("long form %+v", pf)
	}
	// Short form: the file appears at /<name>, read-only, owned by root; ${VAR} is interpolated
	// and $$ is a literal $.
	web := byPath["/web"]
	if web.Mode != 0o444 || web.UID != 0 || web.content != "user: ops\nliteral: $HOME\nhash: $2y$10$abc\n" {
		t.Errorf("short form %+v", web)
	}
	for _, w := range p.Warnings {
		if w.Key == "configs" {
			t.Errorf("configs warned: %+v", w)
		}
	}
	// Content never travels in the plan's JSON.
	if c, ok := prom.FileContent("/web"); !ok || !strings.Contains(c, "ops") {
		t.Error("FileContent")
	}
}

func TestParseConfigsRefused(t *testing.T) {
	for _, tc := range []struct{ name, cfg, want string }{
		{"file source", "{file: ./prometheus.yml}", "has no host files"},
		{"external", "{external: true}", "external"},
		{"environment", "{environment: PROM_CONF}", "environment:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := "services:\n  a:\n    image: x\n    configs: [c]\nconfigs:\n  c: " + tc.cfg + "\n"
			_, err := Parse(t.Context(), []byte(doc), Options{})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "content:") && tc.name != "external" {
				t.Fatalf("got %v", err)
			}
		})
	}
	for name, doc := range map[string]string{
		"undefined":    "services:\n  a:\n    image: x\n    configs: [nope]\nconfigs:\n  c: {content: x}\n",
		"proc":         "services:\n  a:\n    image: x\n    configs: [{source: c, target: /proc/x}]\nconfigs:\n  c: {content: x}\n",
		"too large":    "services:\n  a:\n    image: x\n    configs: [c]\nconfigs:\n  c: {content: \"" + strings.Repeat("a", 65<<10) + "\"}\n",
		"under volume": "services:\n  a:\n    image: x\n    volumes: [\"d:/data\"]\n    configs: [{source: c, target: /data/c.yml}]\nconfigs:\n  c: {content: x}\nvolumes:\n  d: {}\n",
		"above volume": "services:\n  a:\n    image: x\n    volumes: [\"d:/data/sub\"]\n    configs: [{source: c, target: /data}]\nconfigs:\n  c: {content: x}\nvolumes:\n  d: {}\n",
	} {
		if _, err := Parse(t.Context(), []byte(doc), Options{}); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// 17 files.
	var b strings.Builder
	b.WriteString("services:\n  a:\n    image: x\n    configs: [")
	for i := range 17 {
		b.WriteString("c" + string(rune('a'+i)) + ",")
	}
	b.WriteString("]\nconfigs:\n")
	for i := range 17 {
		b.WriteString("  c" + string(rune('a'+i)) + ": {content: x}\n")
	}
	if _, err := Parse(t.Context(), []byte(b.String()), Options{}); err == nil || !strings.Contains(err.Error(), "at most 16") {
		t.Errorf("17 files: %v", err)
	}
}

func TestParseEmptyEntrypointWarns(t *testing.T) {
	p := parse(t, "services:\n  a:\n    image: x\n    entrypoint: []\n", Options{})
	if len(find(p, "a").Service.Entrypoint) != 0 || !hasWarning(p, "a", "entrypoint") {
		t.Fatalf("%+v", p.Warnings)
	}
}
