package edge

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/evumi/berth/internal/agent/atomicfile"
	"github.com/evumi/berth/internal/agentpb"
)

func testTable(version, host string) *agentpb.ApplyEdge {
	return &agentpb.ApplyEdge{
		Version: version,
		Hosts: []*agentpb.EdgeHost{{
			Host:     host,
			Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9"}},
		}},
	}
}

func newPersistingEdge(state string) *Server {
	return New(Config{StateFile: state, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
}

func TestTableSurvivesRestart(t *testing.T) {
	state := filepath.Join(t.TempDir(), "edge-table.json")
	first := newPersistingEdge(state)
	if err := first.Apply(testTable("0000000000000001-a", "web.example.com")); err != nil {
		t.Fatal(err)
	}
	restarted := newPersistingEdge(state)
	if v := restarted.Version(); v != "0000000000000001-a" {
		t.Fatalf("version after restart = %q", v)
	}
	if _, ok := restarted.tab.Load().hosts["web.example.com"]; !ok {
		t.Fatal("protected host unknown after restart")
	}
}

func TestMissingOrCorruptStateStartsEmpty(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name    string
		content string
	}{
		{"missing", ""},
		{"corrupt", "{not json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := filepath.Join(dir, tt.name+".json")
			if tt.content != "" {
				if err := atomicfile.Write(state, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			s := newPersistingEdge(state)
			if s.Version() != "" || len(s.tab.Load().hosts) != 0 {
				t.Fatalf("expected an empty table, got version %q", s.Version())
			}
		})
	}
}

// A table saved by an older route version is replaced by a newer Apply, and a stale Apply after
// the restart is still refused.
func TestStaleSavedTableIsSupersededByNewerApply(t *testing.T) {
	state := filepath.Join(t.TempDir(), "edge-table.json")
	if err := newPersistingEdge(state).Apply(testTable("0000000000000001-a", "old.example.com")); err != nil {
		t.Fatal(err)
	}
	s := newPersistingEdge(state)
	if err := s.Apply(testTable("0000000000000002-b", "new.example.com")); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(testTable("0000000000000001-a", "old.example.com")); !errors.Is(err, ErrStale) {
		t.Fatalf("older table applied: %v", err)
	}
	reloaded := newPersistingEdge(state)
	if reloaded.Version() != "0000000000000002-b" {
		t.Fatalf("saved version = %q, want the newer one", reloaded.Version())
	}
	if _, ok := reloaded.tab.Load().hosts["new.example.com"]; !ok {
		t.Fatal("newer table not saved")
	}
	if _, ok := reloaded.tab.Load().hosts["old.example.com"]; ok {
		t.Fatal("superseded host still served after restart")
	}
}

func TestStateFileIsOwnerOnly(t *testing.T) {
	state := filepath.Join(t.TempDir(), "edge-table.json")
	if err := newPersistingEdge(state).Apply(testTable("0000000000000001-a", "web.example.com")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(state)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("state mode = %v, want 0600", fi.Mode().Perm())
	}
}

// A state file that cannot be written must not refuse the table: the push belongs to a Routes
// command whose tenant routes have to apply, and the table serves from memory.
func TestUnwritableStateStillAppliesTable(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newPersistingEdge(filepath.Join(blocker, "edge-table.json"))
	if err := s.Apply(testTable("0000000000000001-a", "web.example.com")); err != nil {
		t.Fatalf("unwritable state file refused the table: %v", err)
	}
	if _, ok := s.tab.Load().hosts["web.example.com"]; !ok || s.Version() != "0000000000000001-a" {
		t.Fatal("table not applied in memory")
	}
}
