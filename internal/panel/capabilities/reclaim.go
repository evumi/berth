package capabilities

import "context"

// Reclaim leaves project capability resources intact when a deployment preview is archived.
func (m *Manager) Reclaim(ctx context.Context, orgID, envID string) error { return nil }
