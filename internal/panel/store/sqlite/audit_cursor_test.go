package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// TestAuditLogCursorTies: entries sharing a timestamp are neither skipped nor repeated across
// pages, and a cursor naming another org's entry matches none of this org's ties.
func TestAuditLogCursorTies(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "acme", 1)
	b := buildGraph(t, db, "other", 2)
	os := db.Org(a.org.ID)
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC) // newer than the fixture's entries
	var want []string
	for i := 0; i < 5; i++ {
		e := &core.AuditEntry{Action: "tie", Target: "x", At: at}
		must(t, os.Audit(ctx, e))
		want = append([]string{e.ID}, want...) // newest first = reverse insertion
	}
	var got []string
	var cur store.AuditCursor
	for page := 0; page < 10; page++ {
		es, err := os.AuditLog(ctx, 2, cur)
		must(t, err)
		for _, e := range es {
			if e.Action == "tie" {
				got = append(got, e.ID)
			}
		}
		if len(es) < 2 {
			break
		}
		last := es[len(es)-1]
		cur = store.AuditCursor{At: last.At, ID: last.ID}
	}
	if len(got) != len(want) {
		t.Fatalf("got %d tied entries, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order %v, want %v", got, want)
		}
	}
	// The old time-only cursor still means "strictly older".
	es, err := os.AuditLog(ctx, 50, store.AuditCursor{At: at})
	must(t, err)
	for _, e := range es {
		if e.Action == "tie" {
			t.Fatal("time cursor returned an entry at the cursor time")
		}
	}
	// B's entry id as the tie-breaker: A's entries at that time are not returned as ties.
	eb := &core.AuditEntry{Action: "b", Target: "y", At: at}
	must(t, db.Org(b.org.ID).Audit(ctx, eb))
	es, err = os.AuditLog(ctx, 50, store.AuditCursor{At: at, ID: eb.ID})
	must(t, err)
	for _, e := range es {
		if e.Action == "tie" || e.OrgID != a.org.ID {
			t.Fatalf("cross-org cursor returned %+v", e)
		}
	}
}
