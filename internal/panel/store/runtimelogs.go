package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// RuntimeLogCursor is a position in a service's runtime log: the (At, ID) of a line.
type RuntimeLogCursor struct {
	At time.Time
	ID int64
}

// RuntimeLogFilter narrows RuntimeLogs. ServiceID and EnvironmentID are required. From is
// inclusive and To exclusive on the line's own time; zero means unbounded. ReceivedSince hides
// lines older than the retention window before the next sweep removes them. Without Asc the
// result is newest first and strictly before Before (zero: from the newest); with Asc it is
// oldest first and strictly after After. Limit <= 0 means 100, at most 1000.
type RuntimeLogFilter struct {
	ServiceID     string
	EnvironmentID string
	InstanceID    string
	NodeID        string
	Stderr        *bool
	From, To      time.Time
	ReceivedSince time.Time
	Before        RuntimeLogCursor
	After         RuntimeLogCursor
	Asc           bool
	Limit         int
}

// RuntimeLogStore is the org-scoped part of runtime log history and log drains (embedded in
// OrgStore).
type RuntimeLogStore interface {
	// AppendRuntimeLogs stores lines of this org's services, and advances each instance's
	// collection cursor to its newest line (System lines never move a cursor). A line whose
	// service or environment is not the org's is dropped, never written. now is the receipt
	// time retention counts from.
	AppendRuntimeLogs(ctx context.Context, lines []core.RuntimeLogLine, now time.Time) error
	RuntimeLogs(ctx context.Context, f RuntimeLogFilter) ([]core.RuntimeLogLine, error)
	// RuntimeLogLine loads one stored line of the org by id (core.ErrNotFound).
	RuntimeLogLine(ctx context.Context, id int64) (*core.RuntimeLogLine, error)

	// Log drains. Header values are sealed by the caller with the drain's ID in the AAD.
	LogDrains(ctx context.Context) ([]core.LogDrain, error)
	LogDrain(ctx context.Context, id string) (*core.LogDrain, error)
	LogDrainHeaders(ctx context.Context, id string) (SealedSecret, error)
	CreateLogDrain(ctx context.Context, d *core.LogDrain, headers SealedSecret) error
	// UpdateLogDrain writes the configuration and, when headers is set, the sealed headers.
	UpdateLogDrain(ctx context.Context, d *core.LogDrain, headers *SealedSecret) error
	DeleteLogDrain(ctx context.Context, id string) error
	// PutLogDrainDelivery records the persisted delivery outcome; a missing drain is a no-op.
	PutLogDrainDelivery(ctx context.Context, id string, lastSuccess, lastError time.Time, errorClass string) error
}

// RuntimeLogRetention bounds stored runtime logs. Bytes count the line plus a fixed per-line
// metadata allowance (RuntimeLogOverhead), not SQLite pages. Deletes run in transactions of
// at most ChunkRows lines (default 5000) with ChunkPause between them, so the sweep never
// holds the single writer for long.
type RuntimeLogRetention struct {
	ReceivedBefore  time.Time
	ServiceMaxBytes int64
	OrgMaxBytes     int64
	ChunkRows       int
	ChunkPause      time.Duration
}

// RuntimeLogWrite is one org's part of a collector flush: lines to store (none when history
// is off) and the newest collected time per instance (the restart checkpoint).
type RuntimeLogWrite struct {
	OrgID   string
	Lines   []core.RuntimeLogLine
	Cursors map[string]time.Time
}

// RuntimeLogOverhead is the per-line metadata allowance counted against the byte budgets.
const RuntimeLogOverhead = 128

// RuntimeLogSystemStore is the cross-org part the collector needs (embedded in SystemStore).
type RuntimeLogSystemStore interface {
	// RuntimeLogCursors returns the newest collected line time per instance id.
	RuntimeLogCursors(ctx context.Context) (map[string]time.Time, error)
	// WriteRuntimeLogs applies a flush of several orgs in one transaction. Each write is
	// applied in its own org's scope exactly as AppendRuntimeLogs would (lines of services or
	// environments that are not w.OrgID's are dropped), and its cursors only ever move
	// forward and only for instances that are not another org's.
	WriteRuntimeLogs(ctx context.Context, writes []RuntimeLogWrite, received time.Time) error
	// PruneRuntimeLogs deletes lines received before r.ReceivedBefore, lines of deleted
	// services and environments, then the oldest lines of every service and org over its byte
	// budget, and cursors of instances that are gone.
	PruneRuntimeLogs(ctx context.Context, r RuntimeLogRetention) (int64, error)
	// AllLogDrains lists every org's drains (the exporter's start-up load).
	AllLogDrains(ctx context.Context) ([]core.LogDrain, error)
}
