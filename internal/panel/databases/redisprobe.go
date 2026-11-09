package databases

import (
	"time"

	"github.com/evumi/berth/internal/core"
)

// ProbePasswordDeployed reports whether the probe password derived from svc's current
// REDIS_PASSWORD is the one its running members use: every live member started after the
// variable last changed. A password changed without a redeploy leaves the members (and the probe
// user they created) on the old one; probes with the new one would fail (WRONGPASS) and no
// failover would ever be confirmed, so callers then send no probe credentials (the agents keep
// the ones they have). A database without the variable or without live members counts as
// deployed.
func ProbePasswordDeployed(vars []core.Variable, insts []core.Instance, serviceID string) bool {
	var changed time.Time
	for _, v := range vars {
		if v.ServiceID == serviceID && v.Key == credentialKey("redis") && v.UpdatedAt.After(changed) {
			changed = v.UpdatedAt
		}
	}
	if changed.IsZero() {
		return true
	}
	for _, i := range insts {
		if i.ServiceID != serviceID || i.Member == ProxyMember {
			continue
		}
		switch i.State {
		case core.InstanceStarting, core.InstanceHealthy, core.InstanceDraining:
			if i.CreatedAt.Before(changed) {
				return false
			}
		}
	}
	return true
}
