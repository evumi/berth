package routing

import (
	"slices"
	"strings"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
)

// SandboxPreviewRouterPrefix prefixes Traefik routers for P1a sandbox temporary preview ports.
const SandboxPreviewRouterPrefix = "sbx-"

func sandboxRouteReachable(rt core.SandboxPreviewRoute, nodeID string) bool {
	return nodeID == "" || rt.NodeID == "" || rt.NodeID == nodeID || !core.LoopbackBackend(rt.BackendAddr)
}

func renderSandboxPreviewRoutes(
	in Input,
	opt Options,
	d doc,
	reserved, hosts map[string]bool,
	ae *agentpb.ApplyEdge,
	expect []string,
) (*agentpb.ApplyEdge, []string) {
	if len(in.SandboxPreviewRoutes) == 0 {
		return ae, expect
	}
	routes := slices.Clone(in.SandboxPreviewRoutes)
	slices.SortFunc(routes, func(a, b core.SandboxPreviewRoute) int {
		if c := strings.Compare(strings.ToLower(a.Hostname), strings.ToLower(b.Hostname)); c != 0 {
			return c
		}
		if c := strings.Compare(a.SandboxID, b.SandboxID); c != 0 {
			return c
		}
		return strings.Compare(a.BackendAddr, b.BackendAddr)
	})

	for _, rt := range routes {
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rt.Hostname), "."))
		if !validHost.MatchString(host) || reserved[host] || hosts[host] {
			continue
		}
		if !validBackend(rt.BackendAddr) {
			continue
		}
		if !sandboxRouteReachable(rt, opt.NodeID) {
			continue
		}
		hosts[host] = true
		routerName := SandboxPreviewRouterPrefix + safe(host)

		if rt.Protected {
			if opt.NoEdge {
				d.HTTP.Routers[routerName] = pageRouter(d, opt, errorpage.EdgeUnavailable, hostRule(host), 0)
				continue
			}
			if ae == nil {
				ae = newEdge(in.Edge)
			}
			ae.Hosts = append(ae.Hosts, &agentpb.EdgeHost{
				Host:             host,
				OrgId:            rt.OrgID,
				EnvId:            rt.SandboxID,
				Protected:        true,
				CacheOff:         true,
				SandboxTokenHash: rt.TokenHash,
				Backends: []*agentpb.EdgeBackend{{
					Url:    "http://" + rt.BackendAddr,
					Weight: 1,
					NodeId: rt.NodeID,
					Region: in.NodeRegions[rt.NodeID],
				}},
			})
			d.HTTP.Routers[routerName] = router{
				EntryPoints: []string{"websecure"},
				Rule:        hostRule(host),
				Service:     EdgeService,
				TLS:         &struct{}{},
				Middlewares: []string{robotsMW, compressMiddleware},
			}
			continue
		}

		svcName := "svc-" + routerName
		d.HTTP.Services[svcName] = service{
			LoadBalancer: lb([]string{"http://" + rt.BackendAddr}, nil),
		}
		expect = append(expect, svcName)
		d.HTTP.Routers[routerName] = router{
			EntryPoints: []string{"websecure"},
			Rule:        hostRule(host),
			Service:     svcName,
			TLS:         &struct{}{},
			Middlewares: []string{errorsMiddleware, robotsMW, compressMiddleware},
		}
	}
	return ae, expect
}
