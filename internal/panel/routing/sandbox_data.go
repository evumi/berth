package routing

import (
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// SandboxDataRouterPrefix prefixes Traefik routers for P2d direct worker sandbox data planes.
const SandboxDataRouterPrefix = "sbxdata-"

// SandboxDataNode identifies one online worker node whose lazy direct sandbox data-plane HTTP/WS
// listener is active (SandboxDataPort > 0).
type SandboxDataNode struct {
	NodeID      string
	BackendAddr string
}

func validSandboxNodeSegment(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func sandboxDataNodeReachable(n SandboxDataNode, ingressNodeID string) bool {
	return ingressNodeID == "" || n.NodeID == "" || n.NodeID == ingressNodeID || !core.LoopbackBackend(n.BackendAddr)
}

// renderSandboxDataRoutes adds one static Traefik path-prefix router per active sandbox worker
// node under https://<SandboxDataDomain>/v1/n/<node_id>/... so creating or destroying individual
// sandboxes never triggers a Traefik config reload. Compression and HTML error pages are omitted
// so WebSockets, SSE file watches, and binary file streams pass through unbuffered.
func renderSandboxDataRoutes(
	in Input,
	opt Options,
	d doc,
	reserved, hosts map[string]bool,
	expect []string,
) []string {
	if in.SandboxDataDomain == "" || len(in.SandboxDataNodes) == 0 {
		return expect
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(in.SandboxDataDomain), "."))
	if !validHost.MatchString(host) || reserved[host] {
		return expect
	}
	nodes := slices.Clone(in.SandboxDataNodes)
	slices.SortFunc(nodes, func(a, b SandboxDataNode) int {
		if c := strings.Compare(a.NodeID, b.NodeID); c != 0 {
			return c
		}
		return strings.Compare(a.BackendAddr, b.BackendAddr)
	})
	seen := map[string]bool{}
	anyRendered := false
	for _, n := range nodes {
		if !validSandboxNodeSegment(n.NodeID) || seen[n.NodeID] || !validBackend(n.BackendAddr) {
			continue
		}
		if !sandboxDataNodeReachable(n, opt.NodeID) {
			continue
		}
		seen[n.NodeID] = true
		anyRendered = true
		routerName := SandboxDataRouterPrefix + safe(n.NodeID)
		svcName := "svc-" + routerName
		d.HTTP.Services[svcName] = service{
			LoadBalancer: lb([]string{"http://" + n.BackendAddr}, nil),
		}
		expect = append(expect, svcName)
		d.HTTP.Routers[routerName] = router{
			EntryPoints: []string{"websecure"},
			Rule:        "Host(`" + host + "`) && PathPrefix(`/v1/n/" + n.NodeID + "/`)",
			Service:     svcName,
			TLS:         &struct{}{},
			Middlewares: []string{robotsMW},
		}
	}
	if anyRendered {
		hosts[host] = true
	}
	return expect
}
