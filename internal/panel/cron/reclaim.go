package cron

import (
	"context"
	"errors"
	"fmt"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Reclaim releases retained containers only after preview teardown is authorized. Unknown
// outcomes stay unknown; deleting the environment's runtime data does not establish success.
func (m *Manager) Reclaim(ctx context.Context, orgID, envID string) error {
	os := m.Store.Org(orgID)
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return err
	}
	if env.Kind != core.EnvPreview || !env.Status.RemovesData() {
		return core.ErrConflict
	}
	m.cancelWhere(func(a *activeRun) bool { return a.org == orgID && a.env == envID }, "the preview's runtime data was reclaimed", 0)
	runs, err := os.CronRunsForCleanup(ctx, envID)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range runs {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		if r.Status == store.RunQueued {
			r.Status, r.FinishedAt, r.Error = store.RunCancelled, m.now(), "cancelled before preview data reclamation"
			r.CancelRequested = true
			if err := os.UpdateCronRun(ctx, &r, store.RunQueued); err == nil {
				continue
			} else if !errors.Is(err, core.ErrConflict) {
				errs = append(errs, err)
				continue
			}
			current, err := os.CronRun(ctx, r.ID)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			r = *current
		}
		// A queued run may have started while the first cancellation sweep ran.
		m.mu.Lock()
		a := m.active[r.ID]
		m.mu.Unlock()
		if a != nil {
			m.requestCancel(a, "the preview's runtime data was reclaimed")
		}
		if r.NodeID == "" || r.ExecutionKind == "http" {
			continue
		}
		if m.Orch == nil {
			errs = append(errs, errors.New("cron job cleanup is not available"))
			continue
		}
		// Legacy migrated runs have no execution_kind. Their original org/node/run still
		// identifies safe scoped cleanup, without consulting a changed job definition.
		if err := m.Orch.RemoveJob(r.NodeID, orgID, r.ID); err != nil {
			errs = append(errs, fmt.Errorf("reclaim cron run %s: %w", r.ID, err))
		}
	}
	return errors.Join(errs...)
}
