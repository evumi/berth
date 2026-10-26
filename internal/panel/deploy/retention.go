package deploy

import (
	"context"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

// Build log and timeline retention (ARCHITECTURE "Deployment log retention"). Deployment rows
// are never deleted (history and rollback need them); only their logs and events are.
const (
	DefaultLogKeep   = 10
	DefaultLogMaxAge = 5 * 24 * time.Hour
)

func (o *Orchestrator) logRetention() store.DeployLogRetention {
	return store.DeployLogRetention{Keep: o.cfg.LogKeep, Since: o.cfg.Now().Add(-o.cfg.LogMaxAge), Batch: 100}
}

// pruneLogs applies retention to one service in one environment, after one of its
// deployments finished. Failures only cost disk until the next sweep.
func (o *Orchestrator) pruneLogs(orgID, serviceID, envID string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	n, err := o.store.Org(orgID).PruneDeployLogs(ctx, serviceID, envID, o.logRetention())
	if err != nil {
		o.log.Warn("prune deployment logs", "org", orgID, "service", serviceID, "environment", envID, "err", err)
	} else if n > 0 {
		o.log.Debug("pruned deployment logs", "org", orgID, "service", serviceID, "environment", envID, "deployments", n)
	}
}

// SweepLogs applies retention everywhere: the store names the (org, service, environment)
// triples with something to prune, and each is pruned through its own org.
func (o *Orchestrator) SweepLogs(ctx context.Context) (int, error) {
	r := o.logRetention()
	scopes, err := o.store.System().DeployLogScopes(ctx, r)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, sc := range scopes {
		if ctx.Err() != nil {
			return total, ctx.Err()
		}
		n, err := o.store.Org(sc.OrgID).PruneDeployLogs(ctx, sc.ServiceID, sc.EnvironmentID, r)
		total += n
		if err != nil {
			o.log.Warn("prune deployment logs", "org", sc.OrgID, "service", sc.ServiceID, "environment", sc.EnvironmentID, "err", err)
		}
	}
	return total, nil
}

// logRetentionLoop sweeps at startup and then every LogSweep until ctx ends.
func (o *Orchestrator) logRetentionLoop(ctx context.Context) {
	if o.cfg.LogSweep < 0 {
		return
	}
	for {
		n, err := o.SweepLogs(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			o.log.Warn("deployment log retention sweep", "err", err)
		case n > 0:
			o.log.Info("deployment log retention sweep", "pruned", n)
		}
		// A real timer, not cfg.Sleep: tests replace that with an instant one.
		t := time.NewTimer(o.cfg.LogSweep)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}
