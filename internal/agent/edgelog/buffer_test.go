package edgelog

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestEdgeLogsBoundedOrderedAndSanitized(t *testing.T) {
	b := New()
	h := b.Handler(slog.NewTextHandler(io.Discard, nil))
	logger := slog.New(h).With("token", "private-token").WithGroup("request")
	logger.Info("dynamic private-token", "url", "https://secret")
	for i := range 250 {
		r := slog.NewRecord(time.Unix(int64(i), 0), slog.LevelDebug, "edge: backend error", 0)
		r.Add("err", "private-token", "host", "private.example")
		if err := h.Handle(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	logger.Info("edge: listener started", "authorization", "private-token")
	s := b.Snapshot()
	if len(s.Entries) != core.EdgeLogLimit || s.Entries[0].At.Unix() != 51 || s.Entries[len(s.Entries)-1].Message != "edge: listener started" {
		t.Fatalf("bad ring: %+v", s)
	}
	data, _ := json.Marshal(s)
	if strings.Contains(string(data), "private") || strings.Contains(string(data), "authorization") {
		t.Fatalf("attributes leaked: %s", data)
	}
	s.Entries[0].Message = "mutated"
	if b.Snapshot().Entries[0].Message == "mutated" {
		t.Fatal("snapshot aliases buffer")
	}
}

func TestEdgeLogsConcurrent(t *testing.T) {
	b := New()
	l := slog.New(b.Handler(slog.NewTextHandler(io.Discard, nil)))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 500 {
				l.Debug("edge: backend error")
				b.Snapshot()
			}
		})
	}
	wg.Wait()
	if len(b.Snapshot().Entries) != core.EdgeLogLimit {
		t.Fatal("unbounded or missing events")
	}
}

func TestEdgeLogsSnapshotForCompatibility(t *testing.T) {
	b := New()
	l := slog.New(b.Handler(slog.NewTextHandler(io.Discard, nil)))
	l.Warn("edge: backend error (upstream closed connection)")
	l.Warn("edge: backend error (connection reset)")
	l.Info("edge: listener started")

	detailed := b.SnapshotFor(true)
	if len(detailed.Entries) != 3 {
		t.Fatalf("got %d entries, want 3", len(detailed.Entries))
	}
	if detailed.Entries[0].Message != "edge: backend error (upstream closed connection)" {
		t.Fatalf("detailed[0] = %q", detailed.Entries[0].Message)
	}
	if detailed.Entries[1].Message != "edge: backend error (connection reset)" {
		t.Fatalf("detailed[1] = %q", detailed.Entries[1].Message)
	}
	if detailed.Entries[2].Message != "edge: listener started" {
		t.Fatalf("detailed[2] = %q", detailed.Entries[2].Message)
	}

	legacy := b.SnapshotFor(false)
	if len(legacy.Entries) != 3 {
		t.Fatalf("got %d legacy entries, want 3", len(legacy.Entries))
	}
	if legacy.Entries[0].Message != core.EdgeBackendErrorMessage {
		t.Fatalf("legacy[0] = %q, want %q", legacy.Entries[0].Message, core.EdgeBackendErrorMessage)
	}
	if legacy.Entries[1].Message != core.EdgeBackendErrorMessage {
		t.Fatalf("legacy[1] = %q, want %q", legacy.Entries[1].Message, core.EdgeBackendErrorMessage)
	}
	if legacy.Entries[2].Message != "edge: listener started" {
		t.Fatalf("legacy[2] = %q, want %q", legacy.Entries[2].Message, "edge: listener started")
	}
}
