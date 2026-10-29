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
	services, err := os.Services(ctx, svc.ProjectID)
	if err != nil {
		return err
	}
	var dependencies []core.Service
	for _, db := range services {
		if db.Source.Type != core.SourceDatabase || db.Source.DatabaseKind != "libsql" {
			continue
		}
		links, err := os.ServiceLinks(ctx, db.ID)
		if err != nil {
			return err
		}
		for _, link := range links {
			if link.ServiceID == svc.ID {
				dependencies = append(dependencies, db)
				break
			}
		}
	}
	if len(dependencies) == 0 {
		return nil
	}
	// A database previews share (D2, or a shared preview database) runs in the project's
	// preview resource scope, not in the pull request: wait for it there.
	where := map[string]string{}
	for i := range dependencies {
		where[dependencies[i].ID] = env.ID
		if env.Kind != core.EnvPreview || env.CapabilityScope {
			continue
		}
		shared := dependencies[i].Platform == core.PlatformD2
		if !shared {
			if _, shared, err = databases.SharedPreview(ctx, os, &dependencies[i]); err != nil {
				return err
			}
		}
		if shared {
			scope, err := capabilityscope.Preview(ctx, os, svc.ProjectID)
			if err != nil {
				return err
			}
			where[dependencies[i].ID] = scope.ID
		}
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
