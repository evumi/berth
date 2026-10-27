package memstore

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestWorkerDeletionMatchesSQLiteCascade(t *testing.T) {
	for _, deleteProject := range []bool{false, true} {
		name := "service"
		if deleteProject {
			name = "project"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			db := New()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			makeWorker := func(org string) (store.OrgStore, *store.WorkerDocument) {
				check(db.System().CreateOrg(ctx, &core.Org{ID: org}, "user", nil))
				os := db.Org(org)
				_, err := os.CreateProject(ctx, &core.Project{ID: "project-" + org})
				check(err)
				svc := &core.Service{ID: "service-" + org, ProjectID: "project-" + org, Source: core.Source{Type: core.SourceWorker}}
				check(os.CreateService(ctx, svc))
				doc := &store.WorkerDocument{ProjectID: svc.ProjectID, ServiceID: svc.ID, Revision: "first", Database: "sqlite"}
				check(os.PutWorkerDocument(ctx, doc, ""))
				check(os.SetWorkerLockfile(ctx, doc.ProjectID, doc.Revision, "lock-first"))
				doc.Revision = "second"
				check(os.PutWorkerDocument(ctx, doc, "first"))
				return os, doc
			}
			a, docA := makeWorker("org-a")
			b, docB := makeWorker("org-b")
			if err := b.DeleteService(ctx, docA.ServiceID); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("cross-tenant deletion: %v", err)
			}
			if deleteProject {
				check(a.DeleteProject(ctx, docA.ProjectID))
			} else {
				check(a.DeleteService(ctx, docA.ServiceID))
			}
			if _, err := a.WorkerDocument(ctx, docA.ProjectID); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("orphan draft: %v", err)
			}
			for _, revision := range []string{"first", "second"} {
				if _, err := a.WorkerRevision(ctx, docA.ProjectID, revision); !errors.Is(err, core.ErrNotFound) {
					t.Fatalf("orphan revision %s: %v", revision, err)
				}
				if err := a.SetWorkerLockfile(ctx, docA.ProjectID, revision, "orphan-lock"); !errors.Is(err, core.ErrNotFound) {
					t.Fatalf("orphan lock %s: %v", revision, err)
				}
			}
			if _, err := b.WorkerDocument(ctx, docB.ProjectID); err != nil {
				t.Fatalf("other tenant draft removed: %v", err)
			}
			if _, err := b.WorkerRevision(ctx, docB.ProjectID, "first"); err != nil {
				t.Fatalf("other tenant history removed: %v", err)
			}
			if !deleteProject {
				replacement := &core.Service{ID: "replacement", ProjectID: docA.ProjectID, Source: core.Source{Type: core.SourceWorker}}
				check(a.CreateService(ctx, replacement))
				check(a.PutWorkerDocument(ctx, &store.WorkerDocument{ProjectID: docA.ProjectID, ServiceID: replacement.ID, Revision: "fresh", Database: "sqlite"}, ""))
			}
		})
	}
}
