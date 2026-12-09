package portable

import (
	"slices"

	"github.com/evumi/berth/internal/core"
)

// VolumesBySlug is vols with each from_service (a service id, Shared volumes) replaced by that
// service's slug: ids belong to one panel, so a document names the owner by its slug in the same
// project, and an import resolves it to the owner's id in the target. An id not in slugOf is
// kept as it is.
func VolumesBySlug(vols []core.Volume, slugOf map[string]string) []core.Volume {
	out := slices.Clone(vols)
	for i, v := range out {
		if s, ok := slugOf[v.FromService]; ok && v.FromService != "" {
			out[i].FromService = s
		}
	}
	return out
}
