package moeplugin

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A disabled executor must leave the agent idle (issue #93): the loop used to wake every
// second and remove the runtime directory again each time.
func TestDisabledLoopSleeps(t *testing.T) {
	dir := t.TempDir()
	runtimeDir := filepath.Join(dir, "moe-runtime")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := New(context.Background(), Config{DataDir: dir, Version: "v1.2.3"})
	defer m.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(runtimeDir); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the runtime directory of a disabled executor was not removed")
		}
		time.Sleep(10 * time.Millisecond)
	}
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
