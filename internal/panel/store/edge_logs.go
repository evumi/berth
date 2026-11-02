package store

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/core"
)

// Edge history belongs to system nodes and is only exposed to platform admins.
type EdgeLogSystemStore interface {
	AppendNodeEdgeLogs(context.Context, string, core.EdgeLogSnapshot, time.Time) error
	NodeEdgeLogPage(context.Context, string, EdgeLogFilter) (core.EdgeLogPage, error)
	PruneNodeEdgeLogs(context.Context, string, time.Time, int64) error
}

type EdgeLogFilter struct {
	Before int64
	Level  string
	Since  time.Time // first receipt by the panel, not the node's wall clock
	Limit  int
}

func ValidEdgeLogSnapshot(v core.EdgeLogSnapshot) bool {
	if v.State != "ready" || len(v.BootID) < 16 || len(v.BootID) > 64 || len(v.Entries) > core.EdgeLogLimit {
		return false
	}
	for _, c := range v.BootID {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	var last int64
	for _, e := range v.Entries {
		if e.Sequence <= last || e.At.IsZero() || !core.ValidEdgeLogMessage(e.Message) || !ValidEdgeLogLevel(e.Level) || e.Level == "" {
			return false
		}
		last = e.Sequence
	}
	return true
}
func ValidEdgeLogLevel(s string) bool {
	return s == "" || s == "DEBUG" || s == "INFO" || s == "WARN" || s == "ERROR"
}
