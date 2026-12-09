package api

import (
	"context"
	"errors"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// checkVolumeShares applies core.CheckVolumeShares (the compose importer's rules) to svc as it
// is about to be saved, against the project's stored services. Only the org-scoped store is
// read, so an owner id of another organization or project is "not a service of this project"
// (422 volumes), never a hint that it exists.
func checkVolumeShares(ctx context.Context, os store.OrgStore, svc *core.Service) error {
	if svc.ID == "" && !svc.SharesVolumes() {
		return nil // a new service without shared volumes has no followers either
	}
	all, err := os.Services(ctx, svc.ProjectID)
	if err != nil {
		return err
	}
	if err := core.CheckVolumeShares(svc, all); err != nil {
		if e, ok := errors.AsType[*core.VolumeShareError](err); ok {
			return invalid("volumes", e.Msg)
		}
		return err
	}
	return nil
}

// volumeOwnerConflict refuses to delete a service whose volume other services still mount: its
// volumes would be removed while they run on them, and their next deployment would start on a
// new, empty volume. Refusing (409) is safer than dropping the followers' mounts behind their
// back. Deleting a follower is fine: the shared volume belongs to the owner and stays.
func volumeOwnerConflict(ctx context.Context, os store.OrgStore, svc *core.Service) error {
	all, err := os.Services(ctx, svc.ProjectID)
	if err != nil {
		return err
	}
	followers := core.VolumeFollowers(svc.ID, all)
	if len(followers) == 0 {
		return nil
	}
	names := make([]string, len(followers))
	for i, f := range followers {
		names[i] = f.Name
	}
	return conflict(svc.Name + " shares its volumes with " + strings.Join(names, ", ") + "; delete them first, or remove the shared volume from them")
}
