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
	config, flags, queues previews.ConfigHooks
	storage, cron         interface {
		Reclaim(context.Context, string, string) error
	}
}

func (h previewHooks) SnapshotPreview(ctx context.Context, orgID string, preview *core.Environment) error {
	var flagsErr error
	if h.flags != nil {
		flagsErr = h.flags.SnapshotPreview(ctx, orgID, preview)
	}
	return errors.Join(h.config.SnapshotPreview(ctx, orgID, preview), flagsErr, h.queues.SnapshotPreview(ctx, orgID, preview))
}

func (h previewHooks) Drop(ctx context.Context, orgID, envID string) error {
	var flagsErr, storageErr, cronErr error
	if h.flags != nil {
		flagsErr = h.flags.Drop(ctx, orgID, envID)
	}
	if h.storage != nil {
		storageErr = h.storage.Reclaim(ctx, orgID, envID)
	}
	if h.cron != nil {
		cronErr = h.cron.Reclaim(ctx, orgID, envID)
	}
	return errors.Join(h.config.Drop(ctx, orgID, envID), flagsErr, h.queues.Drop(ctx, orgID, envID), storageErr, cronErr)
}

func (h previewHooks) Reclaim(ctx context.Context, orgID, envID string) error {
	var queueErr, storageErr, cronErr error
	if cleaner, ok := h.queues.(interface {
		Reclaim(context.Context, string, string) error
	}); ok {
		queueErr = cleaner.Reclaim(ctx, orgID, envID)
	}
	if h.storage != nil {
		storageErr = h.storage.Reclaim(ctx, orgID, envID)
	}
	if h.cron != nil {
		cronErr = h.cron.Reclaim(ctx, orgID, envID)
	}
	return errors.Join(queueErr, storageErr, cronErr)
}

// perDay maps --queue-messages-per-day to capabilities.Manager.MessagesPerDay (0: no limit).
func perDay(n int) int {
	if n <= 0 {
		return -1
	}
	return n
}
