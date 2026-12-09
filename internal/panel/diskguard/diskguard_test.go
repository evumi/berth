package diskguard

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLow(t *testing.T) {
	tests := []struct {
		name        string
		total, free int
		low         bool
	}{
		{"old agent reports nothing", 0, 0, false},
		{"plenty", 100 << 10, 50 << 10, false},
		{"under 10 percent of a big disk", 1000 << 10, 99 << 10, true},
		{"at 10 percent of a big disk", 1000 << 10, 100 << 10, false},
		{"under 5 GiB on a mid disk", 40 << 10, 4 << 10, true},
		{"just over 5 GiB on a mid disk", 40 << 10, 6 << 10, false},
		{"small disk capped at a quarter", 8 << 10, 3 << 10, false},
		{"small disk below a quarter", 8 << 10, 1 << 10, true},
		{"full", 75 << 10, 135, true},
	}
	for _, tt := range tests {
		if got := Low(tt.total, tt.free); got != tt.low {
			t.Errorf("%s: Low(%d, %d) = %v, want %v", tt.name, tt.total, tt.free, got, tt.low)
		}
	}
}

func TestGuardCleansOncePerCooldown(t *testing.T) {
	now := time.Unix(1000, 0)
	disk := map[string][2]int{"a": {100 << 10, 1 << 10}, "b": {100 << 10, 60 << 10}, "old": {0, 0}}
	var cleaned []string
	g := New(Config{
		Nodes: func(context.Context) ([]Node, error) {
			return []Node{{ID: "a"}, {ID: "b"}, {ID: "old"}, {ID: "gone"}}, nil
		},
		Disk: func(id string) (int, int, bool) {
			d, ok := disk[id]
			return d[0], d[1], ok
		},
		Clean: func(_ context.Context, id string) error { cleaned = append(cleaned, id); return nil },
		Now:   func() time.Time { return now },
	})
	g.Check(context.Background())
	g.Check(context.Background())
	g.Wait()
	if len(cleaned) != 1 || cleaned[0] != "a" {
		t.Fatalf("cleaned = %v, want [a] once", cleaned)
	}
	now = now.Add(31 * time.Minute)
	g.Check(context.Background())
	g.Wait()
	if len(cleaned) != 2 {
		t.Fatalf("after the cooldown cleaned = %v, want a second run on a", cleaned)
	}
}

func TestGuardReportsDisabledCleanupInTheLog(t *testing.T) {
	var buf bytes.Buffer
	g := New(Config{
		Nodes: func(context.Context) ([]Node, error) { return []Node{{ID: "a"}}, nil },
		Disk:  func(string) (int, int, bool) { return 100 << 10, 1 << 10, true },
		Clean: func(context.Context, string) error { return ErrCleanupDisabled },
		Log:   slog.New(slog.NewTextHandler(&buf, nil)),
	})
	g.Check(context.Background())
	g.Wait()
	if !strings.Contains(buf.String(), "node cleanup is disabled") || strings.Contains(buf.String(), "disk guard: image cleanup") || strings.Contains(buf.String(), "cleaning unused images") {
		t.Fatalf("log: %s", buf.String())
	}
}

func TestGuardRunWaitsForInFlightCleanupOnCancel(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	finished := false
	ctx, cancel := context.WithCancel(context.Background())
	g := New(Config{
		Interval: 5 * time.Millisecond,
		Nodes:    func(context.Context) ([]Node, error) { return []Node{{ID: "a"}}, nil },
		Disk:     func(string) (int, int, bool) { return 100 << 10, 1 << 10, true },
		Clean: func(context.Context, string) error {
			close(entered)
			<-release
			finished = true
			return nil
		},
	})
	done := make(chan struct{})
	go func() {
		g.Run(ctx)
		close(done)
	}()
	<-entered
	cancel()
	select {
	case <-done:
		t.Fatal("Run returned before in-flight cleanup finished")
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not exit after cleanup finished")
	}
	if !finished {
		t.Fatal("cleanup did not finish before Run returned")
	}
}

func TestGuardZeroClockAndPrunesRemovedNodes(t *testing.T) {
	now := time.Time{} // zero clock must still trigger first cleanup (explicit map presence check)
	nodes := []Node{{ID: "a"}, {ID: "b"}}
	var mu sync.Mutex
	var cleaned []string
	g := New(Config{
		Nodes: func(context.Context) ([]Node, error) { return nodes, nil },
		Disk:  func(string) (int, int, bool) { return 100 << 10, 1 << 10, true },
		Clean: func(_ context.Context, id string) error {
			mu.Lock()
			cleaned = append(cleaned, id)
			mu.Unlock()
			return nil
		},
		Now: func() time.Time { return now },
	})
	g.Check(context.Background())
	g.Wait()
	if len(cleaned) != 2 {
		t.Fatalf("zero clock cleaned = %v, want both nodes", cleaned)
	}
	// Remove node b and run Check: b must be pruned from g.last.
	nodes = []Node{{ID: "a"}}
	now = now.Add(time.Minute)
	g.Check(context.Background())
	g.Wait()
	g.mu.Lock()
	_, hasA := g.last["a"]
	_, hasB := g.last["b"]
	g.mu.Unlock()
	if !hasA || hasB {
		t.Fatalf("g.last after node removal: hasA=%t hasB=%t, want true false", hasA, hasB)
	}
}
