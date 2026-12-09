package templates

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/compose"
)

func TestDryRunRedactsFilesAndWarningsWithoutCorruptingStructuralFields(t *testing.T) {
	const secret = "Sup3rS3cretValue!"
	doc := derivedHead + `compose: |
  services:
    app:
      image: nginx:1.27
      ports: ["8080"]
      command: ["app", "--token", "${API_TOKEN}"]
      entrypoint: ["/bin/sh", "-c", "echo ${API_TOKEN}"]
      volumes:
        - data:/data
        - type: tmpfs
          target: /tmp/${API_TOKEN}
      configs:
        - source: cfg
          target: /etc/app/${API_TOKEN}.yml
  volumes:
    data: {}
  configs:
    cfg:
      content: "token: ${API_TOKEN}\n"
variables:
  - key: API_TOKEN
    description: {en: e, zh: z}
    required: true
  - key: MODE
    description: {en: e, zh: z}
    default: recreate
  - key: KIND
    description: {en: e, zh: z}
    default: http
  - key: VOL
    description: {en: e, zh: z}
    default: data
`
	tpl, err := ParseCustom([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	given := map[string]string{
		"API_TOKEN": secret,
		"MODE":      "recreate",
		"KIND":      "http",
		"VOL":       "data",
	}

	// Dry run: files, command, entrypoint and warnings are scrubbed, while structural fields stay intact.
	_, org, p, _, in := setup(t)
	dry, err := in.Install(ctx, org, p.ID, "usr_x", tpl, given, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(dry)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("dry-run JSON leaked secret:\n%s", raw)
	}
	if len(dry.Planned) != 1 {
		t.Fatalf("planned = %d, want 1", len(dry.Planned))
	}
	pl := dry.Planned[0]
	if len(pl.Files) != 1 || pl.Files[0].Path != "/etc/app/${API_TOKEN}.yml" {
		t.Fatalf("file path = %+v, want /etc/app/${API_TOKEN}.yml", pl.Files)
	}
	if len(dry.Warnings) == 0 {
		t.Fatal("expected tmpfs warning")
	}
	foundWarning := false
	for _, w := range dry.Warnings {
		if strings.Contains(w.Message, secret) || strings.Contains(w.Key, secret) {
			t.Fatalf("warning leaked secret: %+v", w)
		}
		if strings.Contains(w.Message, "${API_TOKEN}") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("expected scrubbed tmpfs warning, got %+v", dry.Warnings)
	}
	if pl.Service.Strategy != core.StrategyRecreate {
		t.Errorf("Strategy corrupted to %q, want %q", pl.Service.Strategy, core.StrategyRecreate)
	}
	if pl.Service.Kind != core.ServiceHTTP {
		t.Errorf("Kind corrupted to %q, want %q", pl.Service.Kind, core.ServiceHTTP)
	}
	if len(pl.Service.Volumes) != 1 || pl.Service.Volumes[0].Name != "data" {
		t.Errorf("Volumes corrupted to %+v, want Name=data", pl.Service.Volumes)
	}

	// Real install: warnings must also be scrubbed.
	_, org, p, _, in = setup(t)
	realRes, err := in.Install(ctx, org, p.ID, "usr_x", tpl, given, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range realRes.Warnings {
		if strings.Contains(w.Message, secret) || strings.Contains(w.Key, secret) {
			t.Fatalf("install warning leaked secret: %+v", w)
		}
	}
}

func TestPlanRedactsParseAndCheckErrors(t *testing.T) {
	const secret = "DbP@ssword9988!"
	ctx := context.Background()

	t.Run("compose parse error", func(t *testing.T) {
		doc := derivedHead + `compose: |
  services:
    app:
      image: nginx:1.27
      user: "bad ${DB_PASSWORD} user"
variables:
  - key: DB_PASSWORD
    description: {en: e, zh: z}
    required: true
`
		tpl, err := ParseCustom([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		_, org, p, _, in := setup(t)
		_, err = in.Install(ctx, org, p.ID, "usr_x", tpl, map[string]string{"DB_PASSWORD": secret}, true, nil)
		if err == nil {
			t.Fatal("expected parse error")
		}
		var ce *compose.Error
		if !errors.As(err, &ce) {
			t.Fatalf("want *compose.Error so API maps to 422, got %T: %v", err, err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("parse error leaked secret: %v", err)
		}
		if !strings.Contains(err.Error(), "${DB_PASSWORD}") {
			t.Fatalf("parse error missing scrubbed placeholder: %v", err)
		}
	})

	t.Run("importer check error", func(t *testing.T) {
		doc := derivedHead + `compose: |
  services:
    app:
      image: example/app:1.0
      command: ["--secret", "${API_TOKEN}"]
variables:
  - key: API_TOKEN
    description: {en: e, zh: z}
    required: true
`
		tpl, err := ParseCustom([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		_, org, p, _, in := setup(t)
		in.Importer.Validate = func(s *core.Service) error {
			return errors.New("rejected command: " + strings.Join(s.Command, " "))
		}
		_, err = in.Install(ctx, org, p.ID, "usr_x", tpl, map[string]string{"API_TOKEN": secret}, true, nil)
		if err == nil {
			t.Fatal("expected check error")
		}
		var ce *compose.Error
		if !errors.As(err, &ce) {
			t.Fatalf("want *compose.Error, got %T: %v", err, err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("check error leaked secret: %v", err)
		}
		if !strings.Contains(err.Error(), "${API_TOKEN}") {
			t.Fatalf("check error missing scrubbed placeholder: %v", err)
		}
	})
}
