package api

import (
	"context"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dnscheck"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
)

// HostDNS is placement-aware DNS of generated hostnames (hostdns.Publisher).
type HostDNS interface {
	Enabled(org core.Org) bool
	Published(host string) (ips []string, ok bool)
}

// generatedRouting is where a generated hostname resolves (docs/API.md "Domains").
type generatedRouting struct {
	// Mode: "nearest" (its own A records list the ingress nodes near the service) or
	// "wildcard" (the organization wildcard: every ingress node).
	Mode      string   `json:"mode"`
	Addresses []string `json:"addresses,omitempty"`
	// CrossRegion: the hostname resolves to ingress nodes in another region than every
	// instance. Those requests work over the mesh and cross regions each time. RemoteIngress
	// names those nodes.
	CrossRegion   bool     `json:"cross_region"`
	RemoteIngress []string `json:"remote_ingress,omitempty"`
	// PlacementDNS: the organization is selected for placement-aware DNS.
	PlacementDNS bool `json:"placement_dns"`
}

func (s *server) addGeneratedRouting(ctx context.Context, os store.OrgStore, svc *core.Service, views []domainView) error {
	var nodes []core.Node
	placements := map[string]dnscheck.Placement{}
	var org *core.Org
	for i := range views {
		d := views[i].Domain
		if !d.Generated || d.StorageBucket != "" || d.StorageEndpoint || s.d.BaseDomain == "" || !strings.HasSuffix(strings.ToLower(d.Hostname), "."+strings.ToLower(s.d.BaseDomain)) {
			continue
		}
		if nodes == nil {
			var err error
			if nodes, err = s.d.Store.System().ListNodes(ctx); err != nil {
				return err
			}
			if org, err = os.Get(ctx); err != nil {
				return err
			}
		}
		where, ok := placements[d.EnvironmentID]
		if !ok {
			instances, err := os.ServiceInstances(ctx, svc.ID, d.EnvironmentID)
			if err != nil {
				return err
			}
			// The instances the DNS publisher counts (hostdns.Wanted): healthy and routed.
			instances = slices.DeleteFunc(instances, func(i core.Instance) bool { return !routing.Routable(i) })
			where = dnscheck.PlacementOf(instances, nodes)
			placements[d.EnvironmentID] = where
		}
		rt := &generatedRouting{Mode: "wildcard"}
		if s.d.HostDNS != nil {
			rt.PlacementDNS = s.d.HostDNS.Enabled(*org)
			if ips, active := s.d.HostDNS.Published(d.Hostname); active && len(ips) > 0 {
				rt.Mode, rt.Addresses = "nearest", ips
			}
		}
		if rt.Mode == "wildcard" {
			ingresses := dnscheck.Ingresses(nodes)
			for _, ing := range ingresses {
				if dnscheck.Advice(ing, ingresses, where) == dnscheck.RelationRemote && !slices.Contains(rt.RemoteIngress, ing.Name) {
					rt.RemoteIngress = append(rt.RemoteIngress, ing.Name)
				}
			}
			rt.CrossRegion = len(rt.RemoteIngress) > 0
		}
		views[i].Routing = rt
	}
	return nil
}
