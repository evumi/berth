// Package presence decides whether a node whose agent stream is down still serves: its live
// containers keep running, so the HTTP routes and the east-west proxies keep its backends for a
// bounded time and let Traefik's health checks deal with the ones that are really dead. One
// predicate and one clock, shared by routing and eastwest, so the two never disagree.
package presence

import (
	"time"

	"github.com/evumi/berth/internal/core"
)

// ProcessStart is the clock every subsystem measures the startup window against.
var ProcessStart = time.Now()

// RestoreHold, when set, is until when a panel restored from a backup keeps the backends of
// every node it has not heard from yet (set once at startup, before any subsystem reads it).
// The snapshot's last-seen times are as old as the move took, so the startup window alone
// would withdraw running services from the routes while their nodes are still finding the
// new panel. It matches the failover hold (disaster.ClaimRestoreHold).
var RestoreHold time.Time

const (
	// StartupWindow: agents back off up to a minute while the panel is down, so a node last seen
	// by the previous process gets this long to reconnect before its backends are withdrawn.
	StartupWindow = 90 * time.Second
	// StartupLookback: a node last seen longer than this before the panel started was down
	// before the panel was, not waiting for it.
	StartupLookback = 15 * time.Minute
	// DefaultDisconnectGrace is how long a node that dropped its stream while this process ran
	// (a network blip, an agent self-update restart) keeps its backends. It matches the default
	// of deploy.Config.OfflineGrace, after which the orchestrator moves the services anyway.
	DefaultDisconnectGrace = 2 * time.Minute
)

// Clock is the time base of the predicate. The zero value uses ProcessStart, time.Now and
// DefaultDisconnectGrace.
type Clock struct {
	Started time.Time
	Now     func() time.Time
	// Grace bounds the live-disconnect window; zero or negative: DefaultDisconnectGrace.
	Grace time.Duration
}

func (c Clock) started() time.Time {
	if c.Started.IsZero() {
		return ProcessStart
	}
	return c.Started
}

func (c Clock) now() time.Time {
	if c.Now == nil {
		return time.Now()
	}
	return c.Now()
}

func (c Clock) grace() time.Duration {
	if c.Grace <= 0 {
		return DefaultDisconnectGrace
	}
	return c.Grace
}

// Reconnecting reports whether a disconnected node is expected back soon enough to keep its
// backends: seen by the previous process and still inside StartupWindow, or seen by this
// process and still inside the grace. A node never seen is not reconnecting.
func (c Clock) Reconnecting(n core.Node) bool {
	until := c.Until(n)
	return !until.IsZero() && c.now().Before(until)
}

// Until is when a disconnected node's reconnect window ends (the moment to render the routes
// without it); zero when the node has no window.
func (c Clock) Until(n core.Node) time.Time {
	if n.Status != core.NodeOffline || n.LastSeen.IsZero() {
		return time.Time{}
	}
	started := c.started()
	if n.LastSeen.Before(started) {
		if hold := RestoreHold; !hold.IsZero() && hold.After(started.Add(StartupWindow)) {
			return hold
		}
		if !n.LastSeen.After(started.Add(-StartupLookback)) {
			return time.Time{}
		}
		return started.Add(StartupWindow)
	}
	return n.LastSeen.Add(c.grace())
}

// Serving reports whether the node's live instances belong in the route tables: online, or
// disconnected but reconnecting, and not taken offline for good.
func (c Clock) Serving(n core.Node) bool {
	if n.OfflineState == core.NodeOfflineDone {
		return false
	}
	return n.Status == core.NodeOnline || c.Reconnecting(n)
}
