package memstore

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type memoryEdgeLog struct {
	entry    core.StoredEdgeLog
	received time.Time
}
type edgeCursor struct {
	boot     string
	sequence int64
}

func (s *system) AppendNodeEdgeLogs(_ context.Context, node string, v core.EdgeLogSnapshot, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nodes[node] == nil {
		return core.ErrNotFound
	}
	if !store.ValidEdgeLogSnapshot(v) {
		return core.ErrInvalid
	}
	if s.edgeLogs == nil {
		s.edgeLogs = map[string][]memoryEdgeLog{}
		s.edgeCursors = map[string]edgeCursor{}
	}
	c := s.edgeCursors[node]
	if c.boot != v.BootID {
		c = edgeCursor{boot: v.BootID}
	}
	add := func(e core.EdgeLogEntry) {
		s.edgeLogSeq++
		s.edgeLogs[node] = append(s.edgeLogs[node], memoryEdgeLog{core.StoredEdgeLog{ID: s.edgeLogSeq, EdgeLogEntry: e}, now})
	}
	for _, e := range v.Entries {
		if e.Sequence <= c.sequence {
			continue
		}
		if e.Sequence > c.sequence+1 {
			add(core.EdgeLogEntry{Sequence: e.Sequence - 1, At: now, Level: "WARN", Message: "edge: runtime events lost before collection"})
		}
		add(e)
		c.sequence = e.Sequence
	}
	s.edgeCursors[node] = c
	return nil
}
func (s *system) NodeEdgeLogPage(_ context.Context, node string, f store.EdgeLogFilter) (core.EdgeLogPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := core.EdgeLogPage{Entries: []core.StoredEdgeLog{}}
	if !store.ValidEdgeLogLevel(f.Level) || f.Before < 0 {
		return out, core.ErrInvalid
	}
	limit := f.Limit
	if limit <= 0 || limit > core.EdgeLogLimit {
		limit = core.EdgeLogLimit
	}
	entries := s.edgeLogs[node]
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.received.Before(f.Since) || f.Before > 0 && e.entry.ID >= f.Before || f.Level != "" && e.entry.Level != f.Level {
			continue
		}
		if len(out.Entries) == limit {
			out.Next = strconv.FormatInt(out.Entries[limit-1].ID, 10)
			break
		}
		out.Entries = append(out.Entries, e.entry)
	}
	slices.Reverse(out.Entries)
	return out, nil
}
func (s *system) PruneNodeEdgeLogs(_ context.Context, node string, since time.Time, maxBytes int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if maxBytes <= 0 {
		return core.ErrInvalid
	}
	entries := s.edgeLogs[node]
	kept := []memoryEdgeLog{}
	var used int64
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.received.Before(since) {
			continue
		}
		used += int64(len(e.entry.Message) + 128)
		if used <= maxBytes {
			kept = append(kept, e)
		}
	}
	slices.Reverse(kept)
	if s.edgeLogs != nil {
		s.edgeLogs[node] = kept
	}
	return nil
}
