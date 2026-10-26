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
	// EdgeUnavailableService has no servers: Traefik answers 503. Protected hostnames use it on
	// ingress nodes without a running edge proxy (Options.NoEdge).
	EdgeUnavailableService = "berth-edge-unavailable"
)

// EdgeSource says which hostnames go through the edge proxy (internal/panel/gate).
type EdgeSource interface {
	EdgeInput(ctx context.Context, domains []core.Domain) (*EdgeInput, error)
}

// EdgeInput is the edge part of the route table.
type EdgeInput struct {
	PanelURL   string
	PublicKeys [][]byte
	Revoked    []string
	// Hosts are the domains (by domain id) that go through the edge.
	Hosts map[string]EdgeHost
}

// EdgeHost is one domain's edge settings.
type EdgeHost struct {
	Protected   bool
	Toolbar     bool
	ForwardUser bool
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
func edgeOnly(in Input) map[[2]string]bool {
	if in.Edge == nil {
		return nil
	}
	edge, direct := map[[2]string]bool{}, map[[2]string]bool{}
	for _, dm := range in.Domains {
		k := [2]string{dm.ServiceID, dm.EnvironmentID}
		if _, ok := in.Edge.Hosts[dm.ID]; ok {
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
		if h.Protected {
			out.Hosts[id] = h
		}
	}
	return &out
}

func (e *EdgeInput) host(domainID string) (EdgeHost, bool) {
	if e == nil {
		return EdgeHost{}, false
	}
	h, ok := e.Hosts[domainID]
	return h, ok
}
