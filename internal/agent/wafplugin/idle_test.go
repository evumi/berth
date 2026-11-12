package wafplugin

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A disabled plugin must leave the agent idle (issue #93): the loop used to wake every second
// and remove the runtime directory again each time.
func TestDisabledLoopSleeps(t *testing.T) {
	dir := t.TempDir()
	runtimeDir := filepath.Join(dir, "waf-runtime")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := New(context.Background(), Config{DataDir: dir, Version: "v1.2.3"})
	defer m.Close()
	waitGone(t, runtimeDir)
	// Recreated behind the loop's back: only a loop that still ticks would remove it again.
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(runtimeDir); err != nil {
		t.Fatalf("the disabled loop kept polling: %v", err)
	}
	if m.Status().State != "disabled" {
		t.Fatal(m.Status())
	}
}

func waitGone(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was not removed", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
