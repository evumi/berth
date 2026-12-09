package deploy

import (
	"context"
	"errors"
	"strings"
	"sync"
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
			err := waitWorkerDatabases(ctx, os, svc, previewEnv, 10*time.Millisecond, time.Millisecond, nil)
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
	go func() {
		result <- waitWorkerDatabases(ctx, os, svc, previewEnv, time.Second, time.Millisecond, nil)
	}()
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

// linkedApp creates an app (any non-worker source) linked to a postgres database "db" and
// returns both plus the database deployment status helper's inputs.
func linkedApp(t *testing.T, links bool) (store.OrgStore, *core.Service, *core.Service) {
	t.Helper()
	ctx := context.Background()
	os := memstore.New().Org("org")
	app := &core.Service{ID: "app", ProjectID: "project", Slug: "web", Source: core.Source{Type: core.SourceImage, Image: "example/web:1"}}
	db := &core.Service{ID: "db", ProjectID: "project", Slug: "pg", Name: "pg", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}
	for _, s := range []*core.Service{app, db} {
		if err := os.CreateService(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if links {
		if err := linkErr(os.AddServiceLink(ctx, &store.ServiceLink{DatabaseID: db.ID, ServiceID: app.ID})); err != nil {
			t.Fatal(err)
		}
	}
	return os, app, db
}

func TestLinkedDatabaseWait(t *testing.T) {
	for _, tc := range []struct {
		name    string
		links   bool
		status  core.DeployStatus // "" = no database deployment
		timeout bool
		waits   bool
		failed  bool
	}{
		{name: "queued waits until the overall wait times out", links: true, status: core.DeployQueued, timeout: true, waits: true},
		{name: "building waits", links: true, status: core.DeployBuilding, timeout: true, waits: true},
		{name: "no database deployment proceeds", links: true},
		{name: "failed database deployment fails at once", links: true, status: core.DeployFailed, failed: true},
		{name: "cancelled database deployment proceeds", links: true, status: core.DeployCancelled},
		{name: "live without instance proceeds", links: true, status: core.DeployLive},
		{name: "unlinked database is ignored", links: false, status: core.DeployQueued},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			os, app, db := linkedApp(t, tc.links)
			if tc.status != "" {
				if err := os.CreateDeployment(ctx, &core.Deployment{ID: "dep", ServiceID: db.ID, EnvironmentID: "preview", Status: tc.status, CreatedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			var events []string
			parks := &parkCount{}
			start := time.Now()
			err := waitLinkedDatabases(ctx, os, app, previewEnv, 30*time.Millisecond, 30*time.Millisecond, time.Millisecond, nil, parks.park, func(m string) { events = append(events, m) })
			if tc.failed {
				if err == nil || !strings.Contains(err.Error(), "database pg failed to deploy") || time.Since(start) > 25*time.Millisecond {
					t.Fatalf("wanted an immediate failure naming the database, got %v", err)
				}
			} else if tc.timeout {
				if err == nil || !strings.Contains(err.Error(), "database pg is not ready") {
					t.Fatalf("wanted bounded wait, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if time.Since(start) > 25*time.Millisecond {
				t.Fatalf("proceeded only after %s", time.Since(start))
			}
			if got := len(events) > 0 && events[0] == "Waiting for database pg to be ready"; got != tc.waits {
				t.Fatalf("events %q, waits=%v", events, tc.waits)
			}
			// The slot is released only for a wait, and always given back.
			if wantParks := 0; tc.waits {
				wantParks = 1
				if parks.parks != wantParks || parks.open != 0 {
					t.Fatalf("parks %d open %d", parks.parks, parks.open)
				}
			} else if parks.parks != wantParks {
				t.Fatalf("parked %d times without a wait", parks.parks)
			}
		})
	}
}

func TestLinkedDatabaseWaitsThenProceeds(t *testing.T) {
	ctx := context.Background()
	os, app, db := linkedApp(t, true)
	dep := &core.Deployment{ID: "dep", ServiceID: db.ID, EnvironmentID: "preview", Status: core.DeployQueued, CreatedAt: time.Now()}
	if err := os.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var events []string
	parks := &parkCount{}
	result := make(chan error, 1)
	go func() {
		result <- waitLinkedDatabases(ctx, os, app, previewEnv, time.Second, time.Second, time.Millisecond, nil, parks.park, func(m string) { mu.Lock(); events = append(events, m); mu.Unlock() })
	}()
	select {
	case err := <-result:
		t.Fatalf("returned before the database was ready: %v", err)
	case <-time.After(20 * time.Millisecond):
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
	mu.Lock()
	defer mu.Unlock()
	if parks.parks != 1 || parks.open != 0 {
		t.Fatalf("parks %d open %d", parks.parks, parks.open)
	}
	if len(events) != 2 || events[0] != "Waiting for database pg to be ready" {
		t.Fatalf("events %q, want one start and one stop event", events)
	}
}

func TestLinkedDatabaseWaitSkipsWorkersAndDatabases(t *testing.T) {
	ctx := context.Background()
	os, _, db := linkedApp(t, true)
	if err := os.CreateDeployment(ctx, &core.Deployment{ID: "dep", ServiceID: db.ID, EnvironmentID: "preview", Status: core.DeployQueued, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, src := range []core.Source{{Type: core.SourceWorker}, {Type: core.SourceDatabase, DatabaseKind: "postgres"}} {
		svc := &core.Service{ID: "app", ProjectID: "project", Source: src}
		if err := waitLinkedDatabases(ctx, os, svc, previewEnv, 10*time.Millisecond, 10*time.Millisecond, time.Millisecond, nil, (&parkCount{}).park, func(string) { t.Fatal("event") }); err != nil {
			t.Fatalf("%s: %v", src.Type, err)
		}
	}
}

// parkCount counts park calls, unparks, and releases.
type parkCount struct{ parks, unparks, open int }

func (p *parkCount) park() (func(context.Context) error, func()) {
	p.parks++
	p.open++
	active := true
	unpark := func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if active {
			p.unparks++
			p.open--
			active = false
		}
		return nil
	}
	release := func() {
		if active {
			p.open--
			active = false
		}
	}
	return unpark, release
}

// A database whose deployment is in progress in another environment is not this app's
// dependency there: the app is not held back for it.
func TestLinkedDatabaseWaitIgnoresOtherEnvironment(t *testing.T) {
	ctx := context.Background()
	os, app, db := linkedApp(t, true)
	if err := os.CreateDeployment(ctx, &core.Deployment{ID: "dep", ServiceID: db.ID, EnvironmentID: "production", Status: core.DeployQueued, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	parks := &parkCount{}
	if err := waitLinkedDatabases(ctx, os, app, previewEnv, 10*time.Millisecond, 10*time.Millisecond, time.Millisecond, nil, parks.park, func(string) { t.Fatal("event") }); err != nil || parks.parks != 0 {
		t.Fatalf("err %v parks %d", err, parks.parks)
	}
}

// The time a database's deployment waits in the global queue does not count against the app: it
// stays queued for longer than the running bound, then runs, and the app goes ahead.
func TestLinkedDatabaseQueuedLongerThanActiveBound(t *testing.T) {
	ctx := context.Background()
	os, app, db := linkedApp(t, true)
	dep := &core.Deployment{ID: "dep", ServiceID: db.ID, EnvironmentID: "preview", Status: core.DeployQueued, CreatedAt: time.Now()}
	if err := os.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var events []string
	result := make(chan error, 1)
	// 30ms of running time allowed, 5s overall: queued for 150ms is five times the old bound.
	go func() {
		result <- waitLinkedDatabases(ctx, os, app, previewEnv, 30*time.Millisecond, 5*time.Second, time.Millisecond, nil, (&parkCount{}).park, func(m string) { mu.Lock(); events = append(events, m); mu.Unlock() })
	}()
	select {
	case err := <-result:
		t.Fatalf("gave up while the database was only queued: %v", err)
	case <-time.After(150 * time.Millisecond):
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

// Once the deployment runs, the running bound applies and the message says so.
func TestLinkedDatabaseGivesUpNamingTheState(t *testing.T) {
	for _, tc := range []struct {
		status core.DeployStatus
		state  string
	}{{core.DeployQueued, "still queued"}, {core.DeployStarting, "still in progress"}} {
		t.Run(string(tc.status), func(t *testing.T) {
			ctx := context.Background()
			os, app, db := linkedApp(t, true)
			if err := os.CreateDeployment(ctx, &core.Deployment{ID: "dep", ServiceID: db.ID, EnvironmentID: "preview", Status: tc.status, CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			var events []string
			err := waitLinkedDatabases(ctx, os, app, previewEnv, 20*time.Millisecond, 40*time.Millisecond, time.Millisecond, nil, (&parkCount{}).park, func(m string) { events = append(events, m) })
			if err == nil || !strings.Contains(err.Error(), "database pg is not ready: its deployment is "+tc.state) {
				t.Fatalf("error %v, want it to name database pg and say %q", err, tc.state)
			}
			if got := events[len(events)-1]; got != "Gave up waiting for database pg: its deployment is "+tc.state {
				t.Fatalf("last event %q", got)
			}
		})
	}
}

// A failed newest deployment is reported at once with the database named, even when another
// linked database is still starting; a routable older instance wins over a failed newer one.
func TestLinkedDatabaseFailedNamesDatabase(t *testing.T) {
	ctx := context.Background()
	os, app, db := linkedApp(t, true)
	if err := os.CreateDeployment(ctx, &core.Deployment{ID: "dep", ServiceID: db.ID, EnvironmentID: "preview", Status: core.DeployFailed, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var events []string
	parks := &parkCount{}
	err := waitLinkedDatabases(ctx, os, app, previewEnv, time.Minute, time.Hour, time.Millisecond, nil, parks.park, func(m string) { events = append(events, m) })
	if err == nil || !strings.Contains(err.Error(), "database pg failed to deploy") || !strings.Contains(err.Error(), "dep") {
		t.Fatalf("error %v", err)
	}
	if len(events) != 1 || !strings.Contains(events[0], "database pg failed to deploy") || parks.parks != 0 {
		t.Fatalf("events %q parks %d", events, parks.parks)
	}
}
