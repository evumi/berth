package sqlite

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestWorkerHistoryPrunesBlobsAndPreservesActiveRevisions(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "history-a", 1)
	b := buildGraph(t, db, "history-b", 2)
	os := db.Org(a.org.ID)
	a.service.Source.Type = core.SourceWorker
	must(t, os.UpdateService(ctx, a.service))
	previous := ""
	for i := 0; i < 9; i++ {
		doc := &store.WorkerDocument{ProjectID: a.project.ID, ServiceID: a.service.ID, Revision: fmt.Sprint(i), Mode: store.WorkerModeApp, Database: "libsql", CreatedAt: time.Unix(int64(100+i), 0), Files: []store.WorkerFile{{Path: "package.json", Content: `{"name":"app"}`}}}
		must(t, os.PutWorkerDocument(ctx, doc, previous))
		previous = doc.Revision
		if i == 0 || i == 1 {
			status := core.DeployLive
			if i == 1 {
				status = core.DeployQueued
			}
			must(t, os.CreateDeployment(ctx, &core.Deployment{ID: fmt.Sprintf("pinned-%d", i), ServiceID: a.service.ID, EnvironmentID: a.prod.ID, CommitSHA: doc.Revision, Status: status}))
		}
	}
	vs, err := os.WorkerVersions(ctx, a.project.ID, 100)
	must(t, err)
	if len(vs) != 5 || vs[0].Revision != "8" || vs[4].Revision != "4" {
		t.Fatalf("history: %+v", vs)
	}
	for _, rev := range []string{"0", "1", "4", "8"} {
		_, err = os.WorkerRevision(ctx, a.project.ID, rev)
		must(t, err)
	}
	for _, rev := range []string{"2", "3"} {
		if _, err = os.WorkerRevision(ctx, a.project.ID, rev); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("old source retained: %s %v", rev, err)
		}
	}
	if _, err = db.Org(b.org.ID).WorkerVersions(ctx, a.project.ID, 5); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("cross-tenant history", err)
	}
	must(t, os.UpdateDeploymentStatus(ctx, "pinned-0", core.DeployLive, core.DeploySuperseded, "", time.Now()))
	must(t, os.UpdateDeploymentStatus(ctx, "pinned-1", core.DeployQueued, core.DeployCancelled, "", time.Now()))
	var count int
	must(t, db.q.QueryRowContext(ctx, `SELECT count(*) FROM worker_versions WHERE org_id=? AND project_id=?`, a.org.ID, a.project.ID).Scan(&count))
	if count != 5 {
		t.Fatalf("released source/lock blobs still retained: %d", count)
	}
}
