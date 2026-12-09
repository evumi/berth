package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// waitWorkerDatabases gates migrations and startup on managed libSQL dependencies. Explicit
// external LIBSQL_URL values without a managed link have no platform deployment to await.
func waitWorkerDatabases(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, timeout, poll time.Duration) error {
	if svc.Source.Type != core.SourceWorker {
		return nil
	}
	dependencies, err := linkedDatabases(ctx, os, svc, func(db *core.Service) bool { return db.Source.DatabaseKind == "libsql" })
	if err != nil {
		return err
	}
	if len(dependencies) == 0 {
		return nil
	}
	where, err := databaseScopes(ctx, os, svc, env, dependencies)
	if err != nil {
		return err
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	if poll <= 0 {
		poll = time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("waiting for managed libSQL database readiness: %w", err)
		}
		ready := true
		for _, db := range dependencies {
			envID := where[db.ID]
			live, err := os.LiveDeployment(ctx, db.ID, envID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				return err
			}
			healthy := false
			if err == nil {
				instances, err := os.Instances(ctx, live.ID)
				if err != nil {
					return err
				}
				for _, inst := range instances {
					if inst.ServiceID == db.ID && inst.EnvironmentID == envID && inst.State == core.InstanceHealthy && inst.Weight > 0 {
						healthy = true
						break
					}
				}
			}
			if healthy {
				continue
			}
			ready = false
			deployments, err := os.Deployments(ctx, db.ID, envID, 1)
			if err != nil {
				return err
			}
			if len(deployments) == 0 {
				return fmt.Errorf("managed libSQL database %s has no deployment queued in this environment", db.Slug)
			}
			switch deployments[0].Status {
			case core.DeployQueued, core.DeployDispatching, core.DeployWaitingRunner, core.DeployArtifactReady, core.DeployBuilding, core.DeployStarting, core.DeployHealthy, core.DeploySwitching, core.DeployLive:
			default:
				return fmt.Errorf("managed libSQL database %s is not ready; deploy it successfully in this environment", db.Slug)
			}
		}
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for managed libSQL database readiness: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// databaseScopes maps each dependency to the environment it runs in. A database previews share
// (D2, or a shared preview database) runs in the project's preview resource scope, not in the
// pull request: it is awaited there.
func databaseScopes(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, dependencies []core.Service) (map[string]string, error) {
	where := map[string]string{}
	for i := range dependencies {
		where[dependencies[i].ID] = env.ID
		if env.Kind != core.EnvPreview || env.CapabilityScope {
			continue
		}
		shared := dependencies[i].Platform == core.PlatformD2
		if !shared {
			var err error
			if _, shared, err = databases.SharedPreview(ctx, os, &dependencies[i]); err != nil {
				return nil, err
			}
		}
		if shared {
			scope, err := capabilityscope.Preview(ctx, os, svc.ProjectID)
			if err != nil {
				return nil, err
			}
			where[dependencies[i].ID] = scope.ID
		}
	}
	return where, nil
}

// routable reports whether db has a healthy instance with traffic in envID.
func routable(ctx context.Context, os store.OrgStore, db *core.Service, envID string) (bool, error) {
	live, err := os.LiveDeployment(ctx, db.ID, envID)
	if errors.Is(err, core.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	instances, err := os.Instances(ctx, live.ID)
	if err != nil {
		return false, err
	}
	for _, inst := range instances {
		if inst.ServiceID == db.ID && inst.EnvironmentID == envID && inst.State == core.InstanceHealthy && inst.Weight > 0 {
			return true, nil
		}
	}
	return false, nil
}

// waitLinkedDatabases holds a service that is not a worker back while a managed database linked
// to it is still being deployed in the same environment: the database's stable hostname does not
// resolve until it has a routable instance, so an app started earlier exits and burns the
// engine's quick restarts. It waits only for a database with no routable instance whose newest
// deployment is queued or in progress; a database without a deployment, or whose newest one
// failed or was cancelled, is not waited for (the app then fails or runs on its own terms).
// park is called once, only when there is something to wait for, and its release runs on every
// return path: a deploy with nothing to wait for keeps its worker slot and does not kick the
// scheduler into admitting another run.
func waitLinkedDatabases(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, timeout, poll time.Duration, park func() (unpark func()), event func(string)) error {
	if svc.Source.Type == core.SourceWorker || svc.Source.Type == core.SourceDatabase {
		return nil
	}
	dependencies, err := linkedDatabases(ctx, os, svc, func(*core.Service) bool { return true })
	if err != nil {
		return err
	}
	if len(dependencies) == 0 {
		return nil
	}
	where, err := databaseScopes(ctx, os, svc, env, dependencies)
	if err != nil {
		return err
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	if poll <= 0 {
		poll = time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	announced := map[string]bool{}
	pending := func() ([]string, error) {
		var names []string
		for _, db := range dependencies {
			envID := where[db.ID]
			ok, err := routable(ctx, os, &db, envID)
			if err != nil {
				return nil, err
			}
			if ok {
				continue
			}
			newest, err := os.Deployments(ctx, db.ID, envID, 1)
			if err != nil {
				return nil, err
			}
			if len(newest) == 0 || !newest[0].InProgress() {
				continue
			}
			names = append(names, db.Name)
			if !announced[db.ID] {
				announced[db.ID] = true
				event("Waiting for database " + db.Name + " to be ready")
			}
		}
		return names, nil
	}
	parked := false
	for {
		names, err := pending()
		if err != nil {
			return err
		}
		if len(names) > 0 && !parked {
			parked = true
			defer park()() // the database must be able to deploy even with one worker slot
		}
		if len(names) == 0 {
			if len(announced) > 0 {
				event("Done waiting for linked databases")
			}
			return nil
		}
		select {
		case <-ctx.Done():
			event("Gave up waiting for database " + names[0] + " to be ready")
			return fmt.Errorf("waiting for managed database %s readiness: %w", names[0], ctx.Err())
		case <-ticker.C:
		}
	}
}

// linkedDatabases returns the project's managed databases linked to svc that keep accepts.
func linkedDatabases(ctx context.Context, os store.OrgStore, svc *core.Service, keep func(*core.Service) bool) ([]core.Service, error) {
	services, err := os.Services(ctx, svc.ProjectID)
	if err != nil {
		return nil, err
	}
	var out []core.Service
	for _, db := range services {
		if db.Source.Type != core.SourceDatabase || !keep(&db) {
			continue
		}
		links, err := os.ServiceLinks(ctx, db.ID)
		if err != nil {
			return nil, err
		}
		for _, link := range links {
			if link.ServiceID == svc.ID {
				out = append(out, db)
				break
			}
		}
	}
	return out, nil
}
