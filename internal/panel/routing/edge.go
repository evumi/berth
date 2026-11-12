package routing

import (
	"context"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// EdgeService is the Traefik service of the ingress node's local edge proxy (preview
// protection and toolbar). Its URL is a placeholder the agent fills in.
const (
	EdgeService  = "berth-edge"
	EdgeURLToken = "${BERTH_EDGE_URL}"
)

// EdgeSource says which hostnames go through the edge proxy (internal/panel/gate).
type EdgeSource interface {
	EdgeInput(ctx context.Context, domains []core.Domain) (*EdgeInput, error)
}

// EdgeInput is the edge part of the route table.
type EdgeInput struct {
	// ClientIPPolicy is the platform policy; nil preserves older panel semantics.
	ClientIPPolicy *core.WAFClientIP
	NodeRegions    map[string]string
	PanelURL       string
	PublicKeys     [][]byte
	Revoked        []string
	// Hosts are the domains (by domain id) that go through the edge.
	Hosts map[string]EdgeHost
	// Cache is the platform response cache setting (docs/EDGE-CACHE.md); nil: agents keep
	// their defaults.
	Cache *core.EdgeCachePlatform
	// Purges are the recent manual cache purges every ingress node runs once (by id).
	Purges []EdgePurge
}

// EdgePurge is one manual cache purge: a host and an optional path prefix.
type EdgePurge struct {
	ID, Host, Prefix string
}

// EdgeHost is one domain's edge settings.
type EdgeHost struct {
	Geo    *core.GeoProfile
	Script *core.ScriptProfile
	WAF    *core.WAFProfile
	// Analytics is set for production domains of services bound to Evumi in host mode. It is
	// not fail-closed: a host without an edge still serves its app, just without the script.
	Analytics   *core.AnalyticsProfile
	Protected   bool
	Toolbar     bool
	ForwardUser bool
	CacheOff    bool // the service turned the response cache off
	Deployment  *agentpb.EdgeDeployment
}

// SetEdge installs the edge source. Call before the first push; nil: no hostname goes through
// the edge.
func (r *Refresher) SetEdge(src EdgeSource) {
	r.mu.Lock()
	r.edge = src
	r.mu.Unlock()
}

// edgeOnly lists the (service, env) groups whose every domain goes through the edge: their
// backends live in the edge table only, so Traefik gets no service for them.
// grpc reports the (service, env) groups that serve gRPC, which never go through the edge.
func edgeOnly(in Input, grpc func(svc, env string) bool) map[[2]string]bool {
	if in.Edge == nil {
		return nil
	}
	edge, direct := map[[2]string]bool{}, map[[2]string]bool{}
	for _, dm := range in.Domains {
		k := [2]string{dm.ServiceID, dm.EnvironmentID}
		// gRPC never goes through the edge (render.go): Traefik keeps its backends.
		if _, ok := in.Edge.Hosts[dm.ID]; ok && !grpc(dm.ServiceID, dm.EnvironmentID) {
			edge[k] = true
		} else {
			direct[k] = true
		}
	}
	for k := range direct {
		delete(edge, k)
	}
	return edge
}

func edgeBackends(byWeight map[int][]string) []*agentpb.EdgeBackend {
	var out []*agentpb.EdgeBackend
	for w, urls := range byWeight {
		for _, u := range urls {
			out = append(out, &agentpb.EdgeBackend{Url: u, Weight: int32(w)})
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Url != out[b].Url {
			return out[a].Url < out[b].Url
		}
		return out[a].Weight < out[b].Weight
	})
	return out
}

func newEdge(in *EdgeInput) *agentpb.ApplyEdge {
	ae := &agentpb.ApplyEdge{PanelUrl: strings.TrimRight(in.PanelURL, "/")}
	for _, k := range in.PublicKeys {
		ae.GatePublicKeys = append(ae.GatePublicKeys, append([]byte(nil), k...))
	}
	ae.RevokedShareIds = append([]string(nil), in.Revoked...)
	sort.Strings(ae.RevokedShareIds)
	if c := in.Cache; c != nil {
		ae.Cache = &agentpb.EdgeCacheConfig{Enabled: c.Enabled, MemoryMb: int32(c.MemoryMB), DiskMb: int32(c.DiskMB), MaxObjectMb: int32(c.MaxObjectMB)}
		if c.DiskMB == 0 {
			ae.Cache.DiskMb = -1 // 0 on the wire means "default" to the agent
		}
	}
	for _, p := range in.Purges {
		ae.Purge = append(ae.Purge, &agentpb.EdgePurge{Id: p.ID, Host: strings.ToLower(p.Host), Prefix: p.Prefix})
	}
	sort.Slice(ae.Purge, func(a, b int) bool { return ae.Purge[a].Id < ae.Purge[b].Id })
	return ae
}

// protectedOnly keeps the protected hosts (the ones that must fail closed without an edge).
func (e *EdgeInput) protectedOnly() *EdgeInput {
	if e == nil {
		return nil
	}
	out := *e
	out.Hosts = map[string]EdgeHost{}
	for id, h := range e.Hosts {
		if h.failClosed() {
			out.Hosts[id] = h
		}
	}
	return &out
}

// failClosed reports whether the host must never reach its app without the edge.
func (h EdgeHost) failClosed() bool {
	return h.Protected || h.Script != nil && h.Script.FailClosed || h.WAF != nil && h.WAF.FailClosed
}

// guarded reports whether the edge enforces anything on the host: a gRPC route, which bypasses
// the edge, must then fail closed. Besides failClosed that is a blocking WAF (its rules, rate
// limits and IP rules) or any script, whatever its fail mode.
func (h EdgeHost) guarded() bool {
	return h.failClosed() || h.Script != nil || h.WAF != nil && h.WAF.Block
}

func (e *EdgeInput) host(domainID string) (EdgeHost, bool) {
	if e == nil {
		return EdgeHost{}, false
	}
	h, ok := e.Hosts[domainID]
	return h, ok
}
