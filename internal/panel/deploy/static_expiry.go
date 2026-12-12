package deploy

import (
	"context"
	"errors"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (o *Orchestrator) staticExpiryLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		o.sweepStaticExpiry(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (o *Orchestrator) sweepStaticExpiry(ctx context.Context) {
	orgs, err := o.store.System().ListOrgs(ctx)
	if err != nil {
		o.log.Warn("list organizations for site expiry", "err", err)
		return
	}
	for _, org := range orgs {
		if ctx.Err() != nil {
			return
		}
		scoped := o.store.Org(org.ID)
		ids, err := scoped.ExpiredStaticServices(ctx, o.cfg.Now())
		if err != nil {
			o.log.Warn("list expired static sites", "org", org.ID, "err", err)
			continue
		}
		for _, id := range ids {
			if err := o.expireStatic(ctx, scoped, id); err != nil && !errors.Is(err, core.ErrNotFound) {
				o.log.Warn("expire static site", "org", org.ID, "service", id, "err", err)
			}
		}
	}
}

// Recheck under the same write transaction as the pause and audit. A TTL
// extended after the scan must not take an otherwise healthy site offline.
func (o *Orchestrator) expireStatic(ctx context.Context, scoped store.OrgStore, id string) error {
	done, ok := o.pauseExclusive(id)
	if !ok {
		return nil
	}
	defer done()
	var expired *core.Service
	var envs []core.Environment
	err := o.store.Tx(ctx, func(tx store.Store) error {
		org := tx.Org(scoped.OrgID())
		svc, err := org.Service(ctx, id)
		if err != nil {
			return err
		}
		now := o.cfg.Now().UTC()
		if svc.Deleting || !svc.StaticExpired(now) || Pausable(svc) != "" {
			return nil
		}
		if !svc.Paused {
			if err := org.SetServicePaused(ctx, id, now); err != nil {
				return err
			}
		}
		marked, err := org.MarkStaticExpired(ctx, id, *svc.Static.ExpiresAt)
		if err != nil || !marked {
			return err
		}
		envs, err = org.Environments(ctx, svc.ProjectID)
		if err != nil {
			return err
		}
		if err := detachStaticAnalytics(ctx, org, id, envs); err != nil {
			return err
		}
		if err := org.Audit(ctx, &core.AuditEntry{Action: "service.static_expired", Target: "service:" + id, At: now, Meta: "{}"}); err != nil {
			return err
		}
		expired = svc
		return nil
	})
	if err != nil || expired == nil {
		return err
	}
	message := "Static site expired. The service remains paused."
	if !expired.Paused {
		// Reuse the normal pause path so in-flight publishes cannot resurrect a route.
		if _, err = o.stopPaused(ctx, scoped, expired); err != nil {
			return err
		}
		message = "Static site expired. The service was paused and its edge routes were withdrawn."
	}
	for _, env := range envs {
		live, err := scoped.LiveDeployment(ctx, id, env.ID)
		if errors.Is(err, core.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		o.event(ctx, scoped, live.ID, "", message)
	}
	return nil
}

// Both expiry and teardown withdraw routes. Drop the same production binding
// as Untrack locally so neither operation has to contact the provider.
func detachStaticAnalytics(ctx context.Context, org store.OrgStore, service string, envs []core.Environment) error {
	for _, env := range envs {
		if env.Kind != core.EnvProduction {
			continue
		}
		if err := org.DeleteAnalyticsBinding(ctx, service, env.ID); err != nil && !errors.Is(err, core.ErrNotFound) {
			return err
		}
	}
	return nil
}
