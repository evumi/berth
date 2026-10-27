package sqlite

import (
	"context"
	"errors"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"testing"
)

func TestWorkerSnapshotsCASLockAndCascade(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "worker", 987)
	os := db.Org(a.org.ID)
	d := &store.WorkerDocument{ProjectID: a.project.ID, ServiceID: a.service.ID, Revision: "a", Files: []store.WorkerFile{{Path: "functions/index.ts", Content: "export function GET() {return 1}"}}, Database: "sqlite"}
	must(t, os.PutWorkerDocument(ctx, d, ""))
	must(t, os.SetWorkerLockfile(ctx, a.project.ID, "a", "lock-a"))
	if err := os.SetWorkerLockfile(ctx, a.project.ID, "a", "lock-b"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("lock drift %v", err)
	}
	d.Revision = "b"
	d.Files[0].Content = "export function GET() {return 2}"
	if err := os.PutWorkerDocument(ctx, d, ""); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("stale edit %v", err)
	}
	must(t, os.PutWorkerDocument(ctx, d, "a"))
	old, err := os.WorkerRevision(ctx, a.project.ID, "a")
	must(t, err)
	if old.Files[0].Content == d.Files[0].Content || old.Lockfile != "lock-a" {
		t.Fatal("old snapshot changed")
	}
	current, err := os.WorkerDocument(ctx, a.project.ID)
	must(t, err)
	if current.Revision != "b" {
		t.Fatal("draft did not advance")
	}
	must(t, os.DeleteService(ctx, a.service.ID))
	if _, err := os.WorkerRevision(ctx, a.project.ID, "a"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("orphaned source %v", err)
	}
}
