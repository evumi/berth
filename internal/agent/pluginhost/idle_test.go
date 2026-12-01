package pluginhost

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// A disabled plugin supervision loop must leave the agent completely idle
// (issue #93): zero polling ticks, zero active timers, runtime directory
// cleaned once, and zero leaked goroutines after Close.
func TestDisabledLoopSleepsWithoutTimersOrGoroutineLeaks(t *testing.T) {
	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()

	dir := t.TempDir()
	runtimeDir := filepath.Join(dir, "otel-runtime")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}

	var ticks atomic.Int64
	var disabledCalls atomic.Int64
	loop := NewLoop(context.Background(), LoopHooks{
		RuntimeDir: runtimeDir,
		Interval:   50 * time.Millisecond,
		Enabled:    func() bool { return false },
		OnDisabled: func() { disabledCalls.Add(1) },
		OnTick:     func(context.Context) { ticks.Add(1) },
	})

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(runtimeDir); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			loop.Close()
			t.Fatal("runtime directory of disabled plugin was not removed")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Recreate behind the loop's back; if any timer were ticking it would remove it again.
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		loop.Close()
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(runtimeDir); err != nil {
		loop.Close()
		t.Fatalf("disabled loop kept polling: %v", err)
	}
	if ticks.Load() != 0 {
		loop.Close()
		t.Fatalf("disabled loop ran %d enabled ticks", ticks.Load())
	}
	if disabledCalls.Load() != 1 {
		loop.Close()
		t.Fatalf("OnDisabled called %d times while idle, want 1", disabledCalls.Load())
	}

	loop.Close()

	// Verify zero leaked goroutines after Close.
	leakDeadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > baseGoroutines && time.Now().Before(leakDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > baseGoroutines {
		t.Fatalf("goroutine leak: before=%d after=%d", baseGoroutines, got)
	}
}

func TestLoopTransitionsEnabledToDisabledStopsTicker(t *testing.T) {
	var enabled atomic.Bool
	var ticks atomic.Int64
	enabled.Store(true)

	loop := NewLoop(context.Background(), LoopHooks{
		Interval: 30 * time.Millisecond,
		Enabled:  func() bool { return enabled.Load() },
		OnTick:   func(context.Context) { ticks.Add(1) },
	})
	defer loop.Close()

	deadline := time.Now().Add(2 * time.Second)
	for ticks.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if ticks.Load() < 2 {
		t.Fatalf("expected enabled loop to tick, got %d", ticks.Load())
	}

	// Disable and kick -> ticker must stop cleanly.
	enabled.Store(false)
	loop.Kick()
	time.Sleep(80 * time.Millisecond)
	frozen := ticks.Load()
	time.Sleep(150 * time.Millisecond)
	if after := ticks.Load(); after != frozen {
		t.Fatalf("loop continued ticking after disable: before=%d after=%d", frozen, after)
	}
}
