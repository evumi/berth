package deploy

import (
	"context"
	"errors"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/store"
)

// Certificate metadata is not proof of publication: a failed deployment can leave an older
// plaintext container running. Queue the replacement that publishes the TLS listener; the
// legacy listener closes when the new proxy has replaced its container, never before: that
// container is also the one internal clients reach the database through, and stopping it on
// a node that cannot enforce the allowlist or run an old agent took the database down. Until
// the replacement is live the legacy hold shows as a closing port (legacy_plaintext_ports).
func (o *Orchestrator) upgradeExternalTLS(ctx context.Context) {
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		o.log.Warn("upgrade external access to TLS: list instances", "err", err)
		return
	}
	type key struct{ org, svc, env string }
	seen := map[key]bool{}
	for _, i := range live {
		k := key{i.OrgID, i.ServiceID, i.EnvironmentID}
		if seen[k] {
			continue
		}
		seen[k] = true
		os := o.store.Org(i.OrgID)
		svc, err := os.Service(ctx, i.ServiceID)
		if err != nil || svc.Deleting || svc.Source.Type != core.SourceDatabase {
			continue
		}
		env, err := os.Environment(ctx, i.EnvironmentID)
		if err != nil || env.Kind != core.EnvProduction {
			continue
		}
		a, err := os.ExternalAccess(ctx, svc.ID)
		if err != nil {
			if !errors.Is(err, core.ErrNotFound) {
				o.log.Warn("upgrade external access to TLS: load", "service", svc.ID, "err", err)
			}
			continue
		}
		holds, err := os.ExternalHolds(ctx, svc.ID)
		if err != nil {
			o.log.Warn("upgrade external access to TLS: load publications", "service", svc.ID, "err", err)
			continue
		}
		needs := a.Enabled && !a.TLS
		for _, h := range holds {
			if port := databases.ExternalTLSPort(svc.Source.DatabaseKind); port != 0 && h.ContainerPort == port {
				continue
			}
			needs = true
			o.log.Warn("legacy plaintext publication; replacement queued", "service", svc.ID, "instance", h.InstanceID, "port", h.Port)
		}
		if !needs {
			continue
		}
		// Startup runs before dispatch; queue and policy change must survive together.
		err = o.store.Tx(ctx, func(tx store.Store) error {
			os := tx.Org(i.OrgID)
			deps, err := os.Deployments(ctx, svc.ID, env.ID, 1)
			if err != nil {
				return err
			}
			if len(deps) > 0 && !deps[0].Status.Terminal() {
				return nil
			}
			a, err := os.ExternalAccess(ctx, svc.ID)
			if err != nil {
				return err
			}
			msg := "Queued to replace a legacy plaintext external port with a TLS-only listener; the plaintext listener stays up until the new proxy has replaced it."
			if !dbexternal.TLSSupported(svc) {
				a.Enabled = false
				if err := os.SetExternalAccess(ctx, a); err != nil {
					return err
				}
				msg = "Queued to remove the legacy plaintext publication: " + dbexternal.ErrTLSUnsupported + "."
			}
			d := &core.Deployment{ID: newID("dep_"), OrgID: i.OrgID, ProjectID: svc.ProjectID,
				ServiceID: svc.ID, EnvironmentID: env.ID, Status: core.DeployQueued,
				Trigger: "config", CreatedAt: o.cfg.Now()}
			o.keepImage(ctx, os, d)
			if err := os.CreateDeployment(ctx, d); err != nil {
				return err
			}
			o.event(ctx, os, d.ID, core.DeployQueued, msg)
			return nil
		})
		if err != nil {
			o.log.Error("upgrade external access to TLS", "service", svc.ID, "err", fmt.Errorf("queue replacement: %w", err))
		}
	}
	o.Kick()
}
