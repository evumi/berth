package capabilities

import (
	"context"
	"errors"

	"github.com/evumi/berth/internal/core"
)

// Reclaim clears only this preview's Valkey namespace and user. Definitions/config remain
// available for resume. Failure leaves the preview archiving and is retried by the sweep.
func (m *Manager) Reclaim(ctx context.Context, orgID, envID string) error {
	os := m.Store.Org(orgID)
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return err
	}
	unlock := m.lock(env.ProjectID)
	defer unlock()
	env, err = os.Environment(ctx, envID)
	if err != nil {
		return err
	}
	if env.Kind != core.EnvPreview || !env.Status.RemovesData() {
		return core.ErrConflict
	}
	pv, err := os.ProjectValkey(ctx, env.ProjectID)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	u, err := os.ValkeyUser(ctx, envID)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	t, err := m.target(ctx, os, pv)
	if err != nil {
		return err
	}
	replies, err := m.exec(ctx, t, []string{"ACL", "DELUSER", u.Username}, []string{"EVAL", unlinkPrefixScript, "0", UserPrefix(u) + "*"}, []string{"ACL", "SAVE"})
	if err != nil {
		return err
	}
	for _, r := range replies {
		if r.GetError() != "" {
			return errors.New("preview data cleanup failed")
		}
	}
	if err := os.DeleteValkeyUser(ctx, envID); err != nil && !errors.Is(err, core.ErrNotFound) {
		return err
	}
	m.envChanged(orgID, envID)
	return nil
}
