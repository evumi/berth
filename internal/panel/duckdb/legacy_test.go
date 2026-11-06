package duckdb

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestLegacyWriter(t *testing.T) {
	const (
		v012os = "ghcr.io/evumi/evumi@sha256:ed1f826a8de8420d9878668fbfcf9d606596cf1f0edbabe1f6e6538ccd901a6b"
		v023os = "ghcr.io/evumi/evumi@sha256:e8bf8f1f290adbb6915fa4e73757bfffdc95c9d7da93b0b271d40cc23c5365af"
	)
	for _, tt := range []struct {
		name, image, writer string
		command             []string
		want                bool
	}{
		{"handoff digest", v012os, WriterHandoff, legacyCommand, true},
		{"lease digest", v023os, WriterLease, legacyCommand, true},
		{"handoff-only digest as lease", v012os, WriterLease, legacyCommand, false},
		{"other entrypoint", v012os, WriterHandoff, []string{"bun", "run", "apps/app/server.ts"}, false},
		{"tag", "ghcr.io/evumi/evumi:0.2.12-object-storage", WriterHandoff, legacyCommand, false},
		{"later release", "ghcr.io/evumi/evumi@sha256:" + strings.Repeat("0", 64), WriterHandoff, legacyCommand, false},
		{"no writer", v012os, "", legacyCommand, false},
	} {
		if got := LegacyWriter(tt.image, tt.command, tt.writer); got != tt.want {
			t.Errorf("%s: %v", tt.name, got)
		}
	}
	if keys := InstanceHostKeys(v023os); !slices.Equal(keys, []string{InstanceHostKey, legacyHostKey}) {
		t.Errorf("0.2.23 keys %v", keys)
	}
	if keys := InstanceHostKeys(v012os); !slices.Equal(keys, []string{InstanceHostKey}) {
		t.Errorf("0.2.12 keys %v", keys)
	}
}

// The catalog template pins a digest from before writer labels: it must stay deployable.
func TestTemplateAnalyticsIsLegacyTrusted(t *testing.T) {
	b, err := os.ReadFile("../templates/catalog/evumi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const digest = "ghcr.io/evumi/evumi@sha256:ed1f826a8de8420d9878668fbfcf9d606596cf1f0edbabe1f6e6538ccd901a6b"
	if !strings.Contains(string(b), "image: "+digest+"\n      command: [\"bun\", \"--smol\", \"run\", \"apps/analytics/src/index.ts\"]") {
		t.Skip("the template's analytics image changed: it must declare the writer label, or be listed here")
	}
	if !LegacyWriter(digest, legacyCommand, WriterHandoff) {
		t.Fatal("the template's analytics digest is not trusted")
	}
}

// The container learns the protocol it is deployed under, so an image that can run several
// modes refuses to start in the wrong one.
func TestEnvAnnouncesWriter(t *testing.T) {
	env := &core.Environment{Kind: core.EnvProduction}
	got, _, err := Env(&core.DuckDB{MountPath: "/d", Storage: core.DuckDBStorageLocal, Writer: WriterHandoff}, env, nil)
	if err != nil || got[WriterKey] != WriterHandoff {
		t.Fatalf("env %v err %v", got, err)
	}
	got, _, _ = Env(&core.DuckDB{MountPath: "/d", Storage: core.DuckDBStorageLocal}, env, nil)
	if _, ok := got[WriterKey]; ok {
		t.Fatalf("single writer announced a protocol: %v", got)
	}
}
