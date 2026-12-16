// Package edgelog keeps a bounded, sanitized view of Edge runtime events.
package edgelog

import (
	"context"
	"crypto/rand"
	"log/slog"
	"sync"

	"github.com/evumi/berth/internal/core"
)

type Buffer struct {
	mu          sync.Mutex
	bootID      string
	sequence    int64
	entries     [core.EdgeLogLimit]core.EdgeLogEntry
	next, count int
}

func New() *Buffer { return &Buffer{bootID: rand.Text()} }

func (b *Buffer) Snapshot() core.EdgeLogSnapshot {
	return b.SnapshotFor(true)
}

// SnapshotFor returns the bounded event snapshot; when detailedBackendErrors is false
// (an older panel), classified backend error messages are normalized to the legacy message.
func (b *Buffer) SnapshotFor(detailedBackendErrors bool) core.EdgeLogSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := core.EdgeLogSnapshot{BootID: b.bootID, State: "ready", Entries: make([]core.EdgeLogEntry, 0, b.count)}
	for i := 0; i < b.count; i++ {
		e := b.entries[(b.next-b.count+i+core.EdgeLogLimit)%core.EdgeLogLimit]
		e.Message = core.NormalizeEdgeLogMessage(e.Message, detailedBackendErrors)
		out.Entries = append(out.Entries, e)
	}
	return out
}

func (b *Buffer) Handler(parent slog.Handler) slog.Handler {
	return b.HandlerWithLevel(parent, slog.LevelDebug)
}

func (b *Buffer) HandlerWithLevel(parent slog.Handler, level slog.Level) slog.Handler {
	return &handler{buffer: b, parent: parent, level: level}
}

type handler struct {
	buffer *Buffer
	parent slog.Handler
	level  slog.Level
}

func (h *handler) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= h.level || h.parent.Enabled(ctx, l)
}
func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= h.level && core.ValidEdgeLogMessage(r.Message) {
		b := h.buffer
		b.mu.Lock()
		b.sequence++
		b.entries[b.next] = core.EdgeLogEntry{Sequence: b.sequence, At: r.Time.UTC(), Level: r.Level.String(), Message: r.Message}
		b.next = (b.next + 1) % core.EdgeLogLimit
		if b.count < core.EdgeLogLimit {
			b.count++
		}
		b.mu.Unlock()
	}
	if h.parent.Enabled(ctx, r.Level) {
		return h.parent.Handle(ctx, r)
	}
	return nil
}
func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &handler{buffer: h.buffer, parent: h.parent.WithAttrs(attrs), level: h.level}
}
func (h *handler) WithGroup(name string) slog.Handler {
	return &handler{buffer: h.buffer, parent: h.parent.WithGroup(name), level: h.level}
}
