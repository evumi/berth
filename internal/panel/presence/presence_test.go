package presence

import (
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestServingWindows(t *testing.T) {
	started := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name   string
		node   core.Node
		now    time.Time
		want   bool
		window time.Time
	}{
		{"online", core.Node{Status: core.NodeOnline}, started, true, time.Time{}},
		{"taken offline for good", core.Node{Status: core.NodeOnline, OfflineState: core.NodeOfflineDone}, started, false, time.Time{}},
		{"never seen", core.Node{Status: core.NodeOffline}, started, false, time.Time{}},
		// Seen by the previous process: back within the startup window.
		{"before restart, in window", core.Node{Status: core.NodeOffline, LastSeen: started.Add(-time.Minute)}, started.Add(30 * time.Second), true, started.Add(StartupWindow)},
		{"before restart, window over", core.Node{Status: core.NodeOffline, LastSeen: started.Add(-time.Minute)}, started.Add(StartupWindow), false, started.Add(StartupWindow)},
		{"down long before restart", core.Node{Status: core.NodeOffline, LastSeen: started.Add(-16 * time.Minute)}, started, false, time.Time{}},
		// Seen by this process: a stream drop keeps the backends for the grace.
		{"live drop, in grace", core.Node{Status: core.NodeOffline, LastSeen: started.Add(time.Minute)}, started.Add(2 * time.Minute), true, started.Add(3 * time.Minute)},
		{"live drop, grace over", core.Node{Status: core.NodeOffline, LastSeen: started.Add(time.Minute)}, started.Add(3 * time.Minute), false, started.Add(3 * time.Minute)},
		{"live drop, moving node still serves", core.Node{Status: core.NodeOffline, OfflineState: core.NodeOfflineMoving, LastSeen: started.Add(time.Minute)}, started.Add(90 * time.Second), true, started.Add(3 * time.Minute)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := Clock{Started: started, Now: func() time.Time { return tt.now }}
			if got := c.Serving(tt.node); got != tt.want {
				t.Fatalf("Serving=%v, want %v", got, tt.want)
			}
			if got := c.Until(tt.node); !got.Equal(tt.window) {
				t.Fatalf("Until=%v, want %v", got, tt.window)
			}
		})
	}
}

func TestGraceIsConfigurable(t *testing.T) {
	started := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	n := core.Node{Status: core.NodeOffline, LastSeen: started.Add(time.Minute)}
	now := started.Add(5 * time.Minute)
	long := Clock{Started: started, Now: func() time.Time { return now }, Grace: 10 * time.Minute}
	if !long.Serving(n) {
		t.Fatal("a longer grace did not keep the node")
	}
	// Zero and negative fall back to the default rather than withdrawing at once.
	for _, g := range []time.Duration{0, -1} {
		c := Clock{Started: started, Now: func() time.Time { return started.Add(time.Minute + 30*time.Second) }, Grace: g}
		if !c.Serving(n) {
			t.Fatalf("grace %v withdrew inside the default window", g)
		}
	}
}

// A panel restored from a backup reads last-seen times as old as its move took. Until its hold
// ends it keeps the backends of every node it has not heard from yet, including the ones whose
// last-seen is older than the startup lookback; nodes never seen still have no window.
func TestRestoreHoldKeepsBackendsOfNodesNotHeardFromYet(t *testing.T) {
	started := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	hold := started.Add(30 * time.Minute)
	RestoreHold = hold
	t.Cleanup(func() { RestoreHold = time.Time{} })
	for _, tt := range []struct {
		name   string
		node   core.Node
		now    time.Time
		want   bool
		window time.Time
	}{
		{"snapshot an hour old", core.Node{Status: core.NodeOffline, LastSeen: started.Add(-time.Hour)}, started.Add(10 * time.Minute), true, hold},
		{"recent snapshot, past the startup window", core.Node{Status: core.NodeOffline, LastSeen: started.Add(-time.Minute)}, started.Add(10 * time.Minute), true, hold},
		{"hold over", core.Node{Status: core.NodeOffline, LastSeen: started.Add(-time.Hour)}, hold, false, hold},
		{"never seen", core.Node{Status: core.NodeOffline}, started, false, time.Time{}},
		// Seen by this process and dropped: the ordinary grace, not the hold.
		{"live drop", core.Node{Status: core.NodeOffline, LastSeen: started.Add(time.Minute)}, started.Add(4 * time.Minute), false, started.Add(3 * time.Minute)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := Clock{Started: started, Now: func() time.Time { return tt.now }}
			if got := c.Serving(tt.node); got != tt.want {
				t.Fatalf("Serving=%v, want %v", got, tt.want)
			}
			if got := c.Until(tt.node); !got.Equal(tt.window) {
				t.Fatalf("Until=%v, want %v", got, tt.window)
			}
		})
	}
	// A hold that ends before the startup window does not shorten it.
	RestoreHold = started.Add(10 * time.Second)
	c := Clock{Started: started, Now: func() time.Time { return started.Add(30 * time.Second) }}
	if n := (core.Node{Status: core.NodeOffline, LastSeen: started.Add(-time.Minute)}); !c.Serving(n) {
		t.Fatal("a short hold cut the startup window")
	}
}
