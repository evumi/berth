package deploy

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

// previewEnv is a pull request preview; its libSQL dependency is per environment (no mode row).
var previewEnv = &core.Environment{ID: "preview", ProjectID: "project", Kind: core.EnvPreview}

func TestWorkerDatabaseReadiness(t *testing.T) {
	for _, scenario := range []string{"unlinked external", "missing deployment", "failed", "other environment", "healthy live", "queued timeout", "live timeout", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			ms := memstore.New()
			os := ms.Org("org")
			svc := &core.Service{ID: "app", ProjectID: "project", Slug: "worker", Source: core.Source{Type: core.SourceWorker, RepoURL: "https://example.com/app.git"}}
			db := &core.Service{ID: "db", ProjectID: svc.ProjectID, Slug: "database", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"}}
			if err := os.CreateService(ctx, svc); err != nil {
				t.Fatal(err)
			}
			if err := os.CreateService(ctx, db); err != nil {
				t.Fatal(err)
			}
			if scenario != "unlinked external" {
				if err := linkErr(os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: db.ID, ServiceID: svc.ID})); err != nil {
					t.Fatal(err)
				}
			}
			dep := &core.Deployment{ID: "dep", ServiceID: db.ID, EnvironmentID: "preview", Status: core.DeployQueued, CreatedAt: time.Now()}
			switch scenario {
			case "failed":
				dep.Status = core.DeployFailed
			case "healthy live", "other environment", "live timeout":
				dep.Status = core.DeployLive
			}
			if scenario == "other environment" {
				dep.EnvironmentID = "production"
			}
			if scenario != "missing deployment" {
				if err := os.CreateDeployment(ctx, dep); err != nil {
					t.Fatal(err)
				}
			}
			if dep.Status == core.DeployLive && scenario != "live timeout" {
				if err := os.CreateInstance(ctx, &core.Instance{ID: "instance", DeploymentID: dep.ID, ServiceID: db.ID, EnvironmentID: dep.EnvironmentID, State: core.InstanceHealthy, Weight: 1}); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "cancelled" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			err := waitWorkerDatabases(ctx, os, svc, previewEnv, 10*time.Millisecond, time.Millisecond)
			switch scenario {
			case "unlinked external", "healthy live":
				if err != nil {
					t.Fatal(err)
				}
			case "queued timeout", "live timeout":
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("wanted bounded wait: %v", err)
				}
			case "cancelled":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("wanted cancellation: %v", err)
				}
			default:
				if err == nil {
					t.Fatal("unready dependency accepted")
				}
			}
		})
	}
}

func TestWorkerDatabaseWaitsForQueuedDeployment(t *testing.T) {
	ctx := context.Background()
	ms := memstore.New()
	os := ms.Org("org")
	svc := &core.Service{ID: "app", ProjectID: "project", Source: core.Source{Type: core.SourceWorker, RepoURL: "https://example.com/app.git"}}
	db := &core.Service{ID: "db", ProjectID: svc.ProjectID, Slug: "db", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"}}
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateService(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := linkErr(os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: db.ID, ServiceID: svc.ID})); err != nil {
		t.Fatal(err)
	}
	dep := &core.Deployment{ID: "dep", ServiceID: db.ID, EnvironmentID: "preview", Status: core.DeployQueued, CreatedAt: time.Now()}
	if err := os.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- waitWorkerDatabases(ctx, os, svc, previewEnv, time.Second, time.Millisecond) }()
	select {
	case err := <-result:
		t.Fatalf("returned before dependency ready: %v", err)
	case <-time.After(10 * time.Millisecond):
	}
	if err := os.CreateInstance(ctx, &core.Instance{ID: "instance", DeploymentID: dep.ID, ServiceID: db.ID, EnvironmentID: "preview", State: core.InstanceHealthy, Weight: 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.UpdateDeploymentStatus(ctx, dep.ID, core.DeployQueued, core.DeployLive, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

// linkErr drops AddServiceLink's added result where a test checks only the error.
func linkErr(_ bool, err error) error { return err }
