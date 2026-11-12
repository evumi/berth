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
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return "", err
	}
	return Choose(svc, env, func() ([]core.Node, error) { return sys.ListNodes(ctx) },
		func() ([]core.Instance, error) { return os.ServiceInstances(ctx, serviceID, env.ID) })
}

// Choose is Hostname over already loaded data, for callers that list many services at once.
// nodes and instances (the service's in env, any state) are called only when needed.
func Choose(svc *core.Service, env *core.Environment, nodes func() ([]core.Node, error), instances func() ([]core.Instance, error)) (string, error) {
	legacy := core.ServiceHostname(svc.ID, env.ID)
	short := env.ServiceHostname(svc.ID)
	if svc.ProjectID != env.ProjectID {
		return "", core.ErrNotFound
	}
	current := svc.ServiceHostname(*env)
	serviceReady := true
	if short == legacy {
		return legacy, nil
	}
	ns, err := nodes()
	if err != nil {
		return "", err
	}
	for _, node := range ns {
		if !node.ShortServiceDNS {
			serviceReady = false
		}
		if !node.ShortEnvironmentDNS {
			return legacy, nil
		}
	}
	is, err := instances()
	if err != nil {
		return "", err
	}
	active := 0
	for _, instance := range is {
		if instance.State == core.InstanceStopped || instance.State == core.InstanceFailed {
			continue
		}
		active++
		if instance.ServiceDNSLabel != svc.DNSLabel {
			serviceReady = false
		}
		if instance.DNSCode != env.DNSCode {
			return legacy, nil
		}
	}
	if serviceReady && active > 0 {
		return current, nil
	}
	return short, nil
}
