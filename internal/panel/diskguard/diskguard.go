// Package diskguard decides when a node's data disk is too full to take new images and acts on
// it: placement avoids such a node (internal/panel/scheduler) and an image cleanup runs there
// ahead of the nightly one. The disk figures are the agent's heartbeat (disk_total_mb,
// disk_free_mb); an agent that reports none (total 0) is never low.
package diskguard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// The one place the threshold lives. A node is low when its free space is under
// max(MinFreeMB, LowPercent of the disk), but never more than MaxPercent of the disk, so a
// small disk is not low all the time (then every node would be, and nothing would be avoided).
const (
	LowPercent = 10
	MinFreeMB  = 5 << 10 // 5 GiB: room for one large image pull plus its layers
	MaxPercent = 25
)

// ThresholdMB is the free space below which a node of totalMB counts as low.
func ThresholdMB(totalMB int) int {
	t := max(MinFreeMB, totalMB*LowPercent/100)
	return min(t, totalMB*MaxPercent/100)
}

// Low reports whether a disk with freeMB left of totalMB is below the threshold. totalMB <= 0
// (an agent too old to report its disk) is never low.
func Low(totalMB, freeMB int) bool {
	return totalMB > 0 && freeMB < ThresholdMB(totalMB)
}

// Describe is the human form used in events and logs, e.g. "1.2 GiB free of 75.0 GiB".
func Describe(totalMB, freeMB int) string {
	return fmt.Sprintf("%s free of %s", GiB(freeMB), GiB(totalMB))
}

// GiB formats MiB as GiB with one decimal.
func GiB(mb int) string { return fmt.Sprintf("%.1f GiB", float64(mb)/1024) }

// ErrCleanupDisabled is what Config.Clean returns when the operator has node cleanup turned
// off: the guard then deletes nothing and only says so in the log.
var ErrCleanupDisabled = errors.New("node cleanup is disabled")

// Node is what the guard needs to know about a node.
type Node struct{ ID, Name string }

// Config wires the guard. Nodes lists the connected worker nodes, Disk reads a node's last
// heartbeat figures, Clean runs an image-only cleanup on the node.
type Config struct {
	Nodes    func(ctx context.Context) ([]Node, error)
	Disk     func(nodeID string) (totalMB, freeMB int, ok bool)
	Clean    func(ctx context.Context, nodeID string) error
	Log      *slog.Logger
	Now      func() time.Time
	Interval time.Duration // between checks (default 1 minute)
	Cooldown time.Duration // between cleanups of one node (default 30 minutes)
}

// Guard starts an image cleanup on a node that drops below the threshold.
type Guard struct {
	cfg  Config
	mu   sync.Mutex
	last map[string]time.Time
	wg   sync.WaitGroup
}

func New(c Config) *Guard {
	if c.Log == nil {
		c.Log = slog.Default()
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Interval <= 0 {
		c.Interval = time.Minute
	}
	if c.Cooldown <= 0 {
		c.Cooldown = 30 * time.Minute
	}
	return &Guard{cfg: c, last: map[string]time.Time{}}
}

// Run checks until ctx ends and waits for in-flight cleanups to finish.
func (g *Guard) Run(ctx context.Context) {
	t := time.NewTicker(g.cfg.Interval)
	defer t.Stop()
	for {
		g.Check(ctx)
		select {
		case <-ctx.Done():
			g.wg.Wait()
			return
		case <-t.C:
		}
	}
}

// Check cleans every connected node that is low and was not cleaned within the cooldown. The
// attempt counts even when the cleanup fails or is refused (a scheduled run in progress), so a
// full node that cannot be helped does not trigger one every minute.
func (g *Guard) Check(ctx context.Context) {
	nodes, err := g.cfg.Nodes(ctx)
	if err != nil {
		g.cfg.Log.Warn("disk guard: list nodes", "err", err)
		return
	}
	present := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		present[n.ID] = true
	}
	g.mu.Lock()
	for id := range g.last {
		if !present[id] {
			delete(g.last, id)
		}
	}
	g.mu.Unlock()
	now := g.cfg.Now()
	for _, n := range nodes {
		total, free, ok := g.cfg.Disk(n.ID)
		if !ok || !Low(total, free) {
			continue
		}
		g.mu.Lock()
		last, seen := g.last[n.ID]
		due := !seen || now.Sub(last) >= g.cfg.Cooldown
		if due {
			g.last[n.ID] = now
		}
		g.mu.Unlock()
		if !due {
			continue
		}
		diskDesc := Describe(total, free)
		// A cleanup can take minutes; it must not hold up the check of the other nodes.
		g.wg.Go(func() {
			if err := g.cfg.Clean(ctx, n.ID); errors.Is(err, ErrCleanupDisabled) {
				g.cfg.Log.Warn("node disk is low but node cleanup is disabled; no images were deleted", "node", n.ID, "name", n.Name, "disk", diskDesc)
			} else if err != nil {
				g.cfg.Log.Warn("disk guard: image cleanup", "node", n.ID, "name", n.Name, "disk", diskDesc, "err", err)
			} else {
				g.cfg.Log.Warn("node disk is low; cleaned unused images ahead of schedule", "node", n.ID, "name", n.Name, "disk", diskDesc)
			}
		})
	}
}

// Wait blocks until the cleanups Check started have returned.
func (g *Guard) Wait() { g.wg.Wait() }
