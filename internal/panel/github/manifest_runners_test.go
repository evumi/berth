package github

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestBeginManifestEnableRunners(t *testing.T) {
	app := New(Config{})
	s := &Settings{App: app}

	// Default (EnableRunners=false): must NOT ask for administration:write or workflow_job.
	st1, err := s.BeginManifest("https://berth.example.com", ManifestRequest{
		Owner: "user", Name: "berth-default",
	}, "usr_1", []byte("sess1"), "org_1")
	if err != nil {
		t.Fatalf("BeginManifest default: %v", err)
	}
	var m1 struct {
		Perms  map[string]string `json:"default_permissions"`
		Events []string          `json:"default_events"`
	}
	if err := json.Unmarshal(st1.Manifest, &m1); err != nil {
		t.Fatal(err)
	}
	if _, ok := m1.Perms["administration"]; ok {
		t.Fatalf("default manifest must not request administration permission: %+v", m1.Perms)
	}
	if slices.Contains(m1.Events, "workflow_job") {
		t.Fatalf("default manifest must not subscribe to workflow_job: %+v", m1.Events)
	}

	// Opt-in (EnableRunners=true): includes administration:write and workflow_job without mutating globals.
	st2, err := s.BeginManifest("https://berth.example.com", ManifestRequest{
		Owner: "user", Name: "berth-runners", EnableRunners: true,
	}, "usr_1", []byte("sess2"), "org_1")
	if err != nil {
		t.Fatalf("BeginManifest runners: %v", err)
	}
	var m2 struct {
		Perms  map[string]string `json:"default_permissions"`
		Events []string          `json:"default_events"`
	}
	if err := json.Unmarshal(st2.Manifest, &m2); err != nil {
		t.Fatal(err)
	}
	if m2.Perms["administration"] != "write" {
		t.Fatalf("expected administration:write, got %+v", m2.Perms)
	}
	if !slices.Contains(m2.Events, "workflow_job") {
		t.Fatalf("expected workflow_job event, got %+v", m2.Events)
	}
	// Global defaults remain untouched.
	if _, ok := Permissions["administration"]; ok {
		t.Fatalf("global Permissions map mutated")
	}
	if slices.Contains(Events, "workflow_job") {
		t.Fatalf("global Events slice mutated")
	}
}
