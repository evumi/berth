package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilityscope"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// waitWorkerDatabases gates migrations and startup on managed libSQL dependencies. Explicit
// external LIBSQL_URL values without a managed link have no platform deployment to await.
func waitWorkerDatabases(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, timeout, poll time.Duration, park func() (func(context.Context) error, func())) error {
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
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	var unpark func(context.Context) error
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	for {
		if err := wctx.Err(); err != nil {
			return fmt.Errorf("waiting for managed libSQL database readiness: %w", err)
		}
		ready := true
		for _, db := range dependencies {
			envID := where[db.ID]
			healthy, err := routable(wctx, os, &db, envID)
			if err != nil {
				return err
			}
			if healthy {
				continue
			}
			ready = false
			deployments, err := os.Deployments(wctx, db.ID, envID, 1)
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
			if unpark != nil {
				if err := unpark(ctx); err != nil {
					return fmt.Errorf("waiting for managed libSQL database readiness: %w", err)
				}
			}
			return nil
		}
		if unpark == nil && park != nil {
			unpark, release = park() // the database must be able to deploy even with one worker slot
		}
		select {
		case <-wctx.Done():
			return fmt.Errorf("waiting for managed libSQL database readiness: %w", wctx.Err())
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
// deployment is queued or in progress. A database without a deployment, or whose newest one was
// cancelled, is not waited for (the app then fails or runs on its own terms); one whose newest
// deployment failed fails the app at once, naming the database, because waiting cannot help.
//
// Two bounds. active limits the time the database's deployment is running (not queued): it
// covers the image pull and the start, so the caller passes PullTimeout+RunTimeout. The time the
// deployment sits in the global deployment queue behind other deployments does not count against
// it, since that is nothing the app or the database did (a database waited 6 minutes for a slot
// and the app failed at 5). maxWait bounds the whole wait, queue included, so an app is never
// held forever; the caller passes BuildTimeout, the longest single stage Berth allows. When
// either runs out the error and the deployment event name the database and say whether its
// deployment is queued or in progress.
//
// park is called once, only when there is something to wait for: its unpark re-acquires a
// deploy concurrency slot before returning, and its release runs on every return path so a
// cancelled or failed wait never leaks a parked slot.
func waitLinkedDatabases(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, active, maxWait, poll time.Duration, nowFn func() time.Time, park func() (func(context.Context) error, func()), event func(string)) error {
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
	if active <= 0 {
		active = 20 * time.Minute
	}
	if maxWait <= 0 {
		maxWait = time.Hour
	}
	maxWait = max(maxWait, active)
	if poll <= 0 {
		poll = time.Second
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	announced := map[string]bool{}
	type waiting struct {
		name   string
		queued bool
	}
	pending := func() ([]waiting, error) {
		var out []waiting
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
			if len(newest) == 0 {
				continue
			}
			if newest[0].Status == core.DeployFailed {
				msg := "database " + db.Name + " failed to deploy: its newest deployment (" + newest[0].ID + ") failed, so the app cannot reach it; fix the database and deploy again"
				event("Not starting: " + msg)
				return nil, errors.New(msg)
			}
			if !newest[0].InProgress() {
				continue
			}
			out = append(out, waiting{name: db.Name, queued: newest[0].Status == core.DeployQueued})
			if !announced[db.ID] {
				announced[db.ID] = true
				event("Waiting for database " + db.Name + " to be ready")
			}
		}
		return out, nil
	}
	started := nowFn()
	last := started
	var running time.Duration // time with a waited-for deployment out of the queue
	var unpark func(context.Context) error
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	for {
		waits, err := pending()
		if err != nil {
			return err
		}
		if len(waits) > 0 && unpark == nil && park != nil {
			unpark, release = park() // the database must be able to deploy even with one worker slot
		}
		if len(waits) == 0 {
			if unpark != nil {
				if err := unpark(ctx); err != nil {
					return err
				}
			}
			if len(announced) > 0 {
				event("Done waiting for linked databases")
			}
			return nil
		}
		now := nowFn()
		if slices.ContainsFunc(waits, func(w waiting) bool { return !w.queued }) {
			running += now.Sub(last)
		}
		last = now
		if waited := now.Sub(started); running >= active || waited >= maxWait {
			w := waits[0]
			state := "in progress"
			if w.queued {
				state = "queued"
			}
			msg := fmt.Sprintf("database %s is not ready: its deployment is still %s after waiting %s (%s of it running)", w.name, state, waited.Round(time.Second), running.Round(time.Second))
			event("Gave up waiting for database " + w.name + ": its deployment is still " + state)
			return errors.New(msg)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for database %s: %w", waits[0].name, ctx.Err())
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
