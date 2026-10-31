package main

import (
	"context"
	"strings"

	"github.com/evumi/berth/internal/panel/agentsrv"
)

// offlineVolumes adapts the authenticated stream hub to the orchestrator's narrow contract.
type offlineVolumes struct{ server *agentsrv.Server }

func (v offlineVolumes) MoveVolume(ctx context.Context, from, to, volume string) error {
	labels := map[string]string{"berth.managed": "1"}
	// IDs never contain hyphens; the remaining suffix is the user volume label.
	parts := strings.SplitN(strings.TrimPrefix(volume, "berth-"), "-", 4)
	if len(parts) == 4 {
		labels["berth.org"] = parts[0]
		labels["berth.service"] = parts[1]
		labels["berth.env"] = parts[2]
	}
	_, err := v.server.MoveVolume(ctx, from, to, volume, labels)
	return err
}
