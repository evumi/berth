package main

import (
	"context"
	"errors"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/previews"
)

// ---- queues and alarms (ARCHITECTURE "Queues and alarms") ----

// previewHooks gives a new preview production's config document and its queue definitions,
// and drops both when the preview closes.
type previewHooks struct {
	config, queues previews.ConfigHooks
}

func (h previewHooks) SnapshotPreview(ctx context.Context, orgID string, preview *core.Environment) error {
	return errors.Join(h.config.SnapshotPreview(ctx, orgID, preview), h.queues.SnapshotPreview(ctx, orgID, preview))
}

func (h previewHooks) Drop(ctx context.Context, orgID, envID string) error {
	return errors.Join(h.config.Drop(ctx, orgID, envID), h.queues.Drop(ctx, orgID, envID))
}

// perDay maps --queue-messages-per-day to capabilities.Manager.MessagesPerDay (0: no limit).
func perDay(n int) int {
	if n <= 0 {
		return -1
	}
	return n
}
