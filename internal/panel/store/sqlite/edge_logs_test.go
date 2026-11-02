package sqlite

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func edgeSnapshot(boot string, start, end int64, at time.Time) core.EdgeLogSnapshot {
	v := core.EdgeLogSnapshot{State: "ready", BootID: boot}
	for i := start; i <= end; i++ {
		level := "INFO"
		if i%2 == 0 {
			level = "WARN"
		}
		v.Entries = append(v.Entries, core.EdgeLogEntry{Sequence: i, At: at, Level: level, Message: "edge: routes applied"})
	}
	return v
}
func TestEdgeLogHistoryPersistenceAndPagination(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "history.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, id := range []string{"n", "other"} {
		if err := db.System().UpsertNode(ctx, &core.Node{ID: id, Name: id, Ingress: true}); err != nil {
			t.Fatal(err)
		}
	}
	v := edgeSnapshot("abcdefghijklmnop", 1, 5, now)
	if err := db.System().AppendNodeEdgeLogs(ctx, "n", v, now); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	st := db.System()
	if err := st.AppendNodeEdgeLogs(ctx, "n", v, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	f := store.EdgeLogFilter{Limit: 2, Since: now.Add(-time.Hour)}
	page, err := st.NodeEdgeLogPage(ctx, "n", f)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 2 || page.Entries[0].Sequence != 4 || page.Entries[1].Sequence != 5 || page.Next == "" {
		t.Fatalf("bad latest: %+v", page)
	}
	f.Before, _ = strconv.ParseInt(page.Next, 10, 64)
	page, err = st.NodeEdgeLogPage(ctx, "n", f)
	if err != nil || len(page.Entries) != 2 || page.Entries[0].Sequence != 2 || page.Entries[1].Sequence != 3 {
		t.Fatalf("bad older: %+v %v", page, err)
	}
	page, err = st.NodeEdgeLogPage(ctx, "n", store.EdgeLogFilter{Level: "WARN", Limit: 200})
	if err != nil || len(page.Entries) != 2 {
		t.Fatalf("filter: %+v %v", page, err)
	}
	other, err := st.NodeEdgeLogPage(ctx, "other", store.EdgeLogFilter{})
	if err != nil || len(other.Entries) != 0 {
		t.Fatal("node isolation", err)
	}
	// Restarted agents have a new boot ID even when timestamps and sequences repeat.
	if err := st.AppendNodeEdgeLogs(ctx, "n", edgeSnapshot("ponmlkjihgfedcba", 1, 1, now), now); err != nil {
		t.Fatal(err)
	}
	all, err := st.NodeEdgeLogPage(ctx, "n", store.EdgeLogFilter{})
	if err != nil || len(all.Entries) != 6 {
		t.Fatal("restart lost events", err, len(all.Entries))
	}
}
func TestEdgeLogRetentionAndGap(t *testing.T) {
	db := openTest(t)
	st := db.System()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := st.UpsertNode(ctx, &core.Node{ID: "n", Name: "n", Ingress: true}); err != nil {
		t.Fatal(err)
	}
	v := edgeSnapshot("abcdefghijklmnop", 10, 12, now)
	if err := st.AppendNodeEdgeLogs(ctx, "n", v, now); err != nil {
		t.Fatal(err)
	}
	p, err := st.NodeEdgeLogPage(ctx, "n", store.EdgeLogFilter{})
	if err != nil || len(p.Entries) != 4 || p.Entries[0].Message != "edge: runtime events lost before collection" {
		t.Fatalf("gap: %+v %v", p, err)
	}
	// A budget for two fixed payloads retains only the latest two events.
	if err := st.PruneNodeEdgeLogs(ctx, "n", now.Add(-time.Hour), int64(2*(len("edge: routes applied")+128))); err != nil {
		t.Fatal(err)
	}
	p, err = st.NodeEdgeLogPage(ctx, "n", store.EdgeLogFilter{})
	if err != nil || len(p.Entries) != 2 || p.Entries[0].Sequence != 11 {
		t.Fatal("size cap", p, err)
	}
	if err := st.PruneNodeEdgeLogs(ctx, "n", now.Add(time.Hour), 1<<20); err != nil {
		t.Fatal(err)
	}
	// Repeated snapshots cannot resurrect expired or size-pruned history.
	if err := st.AppendNodeEdgeLogs(ctx, "n", v, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	p, err = st.NodeEdgeLogPage(ctx, "n", store.EdgeLogFilter{})
	if err != nil || len(p.Entries) != 0 {
		t.Fatal("expired records reinserted", p, err)
	}
	bad := edgeSnapshot("abcdefghijklmnop", 13, 13, now)
	bad.Entries[0].Message = "request token=private"
	if err := st.AppendNodeEdgeLogs(ctx, "n", bad, now); err == nil {
		t.Fatal("unapproved message stored")
	}
	if err := st.AppendNodeEdgeLogs(ctx, "n", edgeSnapshot("abcdefghijklmnop", 13, 13, now), now); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteNode(ctx, "n"); err != nil {
		t.Fatal(err)
	}
	var logs, cursors int
	if err := db.q.QueryRowContext(ctx, `SELECT count(*) FROM node_edge_logs`).Scan(&logs); err != nil {
		t.Fatal(err)
	}
	if err := db.q.QueryRowContext(ctx, `SELECT count(*) FROM node_edge_log_cursors`).Scan(&cursors); err != nil {
		t.Fatal(err)
	}
	if logs != 0 || cursors != 0 {
		t.Fatal("node deletion retained history")
	}
}
