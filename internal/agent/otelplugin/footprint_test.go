package otelplugin

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// Every agent constructs an otelplugin.Manager, most never enable OTel:
// 1. The uplink queue must store pointers, not values.
// 2. A disabled supervisor loop must sleep on a nil ticker (zero polling; matches moeplugin/idle_test.go).
func TestUplinkQueueUsesPointers(t *testing.T) {
	u := NewUplink("", "node_1", nil)
	if k := reflect.TypeOf(u.queue).Elem().Kind(); k != reflect.Pointer {
		t.Fatalf("uplink queue element kind = %v, want pointer", k)
	}
}

func TestDisabledLoopSleeps(t *testing.T) {
	dir := t.TempDir()
	runtimeDir := filepath.Join(dir, "otel-runtime")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := New(context.Background(), Config{DataDir: dir, Version: "v1.2.3", NodeID: "node_1"})
	defer m.Close()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(runtimeDir); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the runtime directory of a disabled OTel manager was not removed")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Recreate behind the loop's back: only a loop that still ticks would remove it again.
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(runtimeDir); err != nil {
		t.Fatalf("the disabled OTel loop kept polling: %v", err)
	}
	if st := m.Status(); st.State != "disabled" {
		t.Fatalf("status = %+v, want disabled", st)
	}
	if m.ShouldReport() {
		t.Fatal("disabled unconfigured OTel manager should not report in Heartbeat")
	}
}
