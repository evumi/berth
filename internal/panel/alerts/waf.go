package alerts

import (
	"context"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// wafBanned counts the addresses under a ban in force per service target. Only the count leaves
// here: alerts never carry an address. An error means nothing is known, not that nobody is banned.
func (m *Manager) wafBanned(ctx context.Context, os store.OrgStore, in roundInput) (map[string]int, error) {
	bans, err := os.WAFBans(ctx, in.now, core.WAFMaxOrgBans)
	if err != nil {
		m.cfg.Log.Warn("alert waf bans", "org", os.OrgID(), "err", err)
		return nil, err
	}
	out := map[string]int{}
	seen := map[[2]string]bool{} // one address may hold more than one ban
	for _, b := range bans {
		k := [2]string{"svc:" + b.ServiceID + ":" + b.EnvironmentID, b.Client}
		if !seen[k] {
			seen[k] = true
			out[k[0]]++
		}
	}
	return out, nil
}

func observeWAFBan(r *store.AlertRule, t *target, banned map[string]int, err error) observation {
	o := observation{kind: KindWAFBan, t: t, rule: r}
	if r == nil || !r.Enabled {
		return o
	}
	if err != nil {
		o.unknown = true
		return o
	}
	o.value = float64(banned[t.key])
	o.firing = o.value >= r.Threshold
	return o
}
