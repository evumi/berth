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
	for i := 0; i < 250; i++ {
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
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			for j := 0; j < 500; j++ {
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
