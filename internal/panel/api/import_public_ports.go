package api

import (
	"context"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/compose"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/store"
)

// checkImportPublicPorts is Importer.CheckPublicPorts: the rules putPublicPorts applies to
// the service kind and to the org's public port quota, for a whole plan at once.
func (s *server) checkImportPublicPorts(ctx context.Context, os store.OrgStore, plan *compose.Plan) error {
	total := 0
	for _, p := range plan.Services {
		if len(p.PublicPorts) == 0 {
			continue
		}
		if ok, why := publicPortsAvailable(&p.Service); !ok {
			return invalid("x-berth-public-ports", p.ComposeName+": "+why)
		}
		total += len(p.PublicPorts)
	}
	return quotaError(s.quotaChecker().CheckPublicPorts(ctx, s.quotaOrg(os), "", total))
}

// assignImportPublicPorts is Importer.AssignPublicPorts: the ports are allocated by the same
// function the API uses, in direct mode without a node (the node is chosen at first deploy,
// which keeps the allocated host port while it is free there).
func (s *server) assignImportPublicPorts(ctx context.Context, tx store.Store, orgID string, svc *core.Service, ports []core.ServicePublicPort) ([]core.ServicePublicPort, error) {
	settings, err := dbexternal.LoadPublicPortSettings(ctx, tx.System())
	if err != nil {
		return nil, err
	}
	pol := s.externalPolicy()
	custom, _, err := dbexternal.ParseCustomPortRanges(settings.AllowedCustomPorts, pol)
	if err != nil {
		return nil, err
	}
	return dbexternal.AssignServicePublicPorts(ctx, tx, orgID, svc.ID, ports, pol, custom)
}

// directPortExtraConflict refuses a direct TCP public port on a container port that is also an
// internal extra port: the agent cannot publish one port both ways, so the next deployment
// would fail with the service already stopped.
func directPortExtraConflict(field string, svc *core.Service, ports []core.ServicePublicPort) error {
	if len(svc.ExtraPorts) == 0 {
		return nil
	}
	primary := svc.Port
	if primary <= 0 {
		primary = dbexternal.FirstTCPContainerPort(ports)
	}
	for _, p := range ports {
		if p.Mode != core.PublicPortDirect || p.Protocol != core.PublicPortTCP || p.ContainerPort == primary {
			continue
		}
		for _, e := range svc.ExtraPorts {
			if e == p.ContainerPort {
				return invalid(field, "container port "+itoa(e)+" is an internal extra port (extra_ports, Compose expose) and cannot also be a direct public port: remove it from extra_ports, or make the public port forwarded (TCP only)")
			}
		}
	}
	return nil
}
