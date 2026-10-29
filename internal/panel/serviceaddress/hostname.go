// Package serviceaddress chooses endpoints that remain usable during rolling upgrades.
package serviceaddress

import (
	"context"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Hostname keeps legacy endpoints until both local aliases and remote proxies support
// short names. Offline enrolled agents also gate promotion: they may later rejoin with
// old proxy code. This is control-plane selection, never a database lookup on DNS queries.
func Hostname(ctx context.Context, os store.OrgStore, sys store.SystemStore, serviceID string, env *core.Environment) (string, error) {
	legacy := core.ServiceHostname(serviceID, env.ID)
	short := env.ServiceHostname(serviceID)
	if short == legacy {
		return legacy, nil
	}
	nodes, err := sys.ListNodes(ctx)
	if err != nil {
		return "", err
	}
	for _, node := range nodes {
		if !node.ShortEnvironmentDNS {
			return legacy, nil
		}
	}
	instances, err := os.ServiceInstances(ctx, serviceID, env.ID)
	if err != nil {
		return "", err
	}
	for _, instance := range instances {
		if instance.DNSCode != env.DNSCode {
			return legacy, nil
		}
	}
	return short, nil
}
