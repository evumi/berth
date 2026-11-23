package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/panelmove"
)

// The agents the old panel serves are not in the snapshots: the target fetches them from the
// old panel while it still serves them, checks them, and installs them where the new panel
// serves agents from, so node installs and agent upgrades keep working after a move.
func TestMoveInFetchesAndInstallsAgents(t *testing.T) {
	body := []byte("agent-binary-amd64")
	sum := sha256.Sum256(body)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/downloads/berth-agent-linux-amd64" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	root := t.TempDir()
	a := &autoMoveIn{from: []string{"http://127.0.0.1:1", srv.URL}, host: &fakeHost{}}
	b := &panelmove.Bundle{User: "berth", AgentBinaries: map[string]string{"berth-agent-linux-amd64": hex.EncodeToString(sum[:])}}
	staged := filepath.Join(root, "panel.agents")
	if err := a.fetchAgents(context.Background(), b, staged, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(root, "panel", "agent-binaries")
	if err := a.installAgents(b, staged, to); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(to, "berth-agent-linux-amd64"))
	if err != nil || string(got) != string(body) {
		t.Fatalf("installed %q, %v", got, err)
	}

	bad := &panelmove.Bundle{AgentBinaries: map[string]string{"berth-agent-linux-amd64": "00"}}
	if err := a.fetchAgents(context.Background(), bad, filepath.Join(root, "x"), time.Now()); err == nil {
		t.Fatal("a binary with another digest was accepted")
	}
}

// The new panel serves agents from its --agent-binaries, moved under its data directory.
func TestBundleAgentBinDirFor(t *testing.T) {
	b := &panelmove.Bundle{DataDir: "/var/lib/berth/panel", Args: []string{"--data-dir", "/var/lib/berth/panel"}}
	if got := b.AgentBinDirFor("/var/lib/berth/panel"); got != "/var/lib/berth/panel/agent-binaries" {
		t.Fatalf("default agent dir %s", got)
	}
	b.Args = append(b.Args, "--agent-binaries", "/var/lib/berth/panel/bins")
	if got := b.AgentBinDirFor("/data/panel"); got != "/data/panel/bins" {
		t.Fatalf("moved agent dir %s", got)
	}
}
