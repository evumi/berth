package routing

import (
	"context"
	"encoding/json"
	"net/netip"
	"regexp"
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
	// Computed, when set, is told the version of the routes this input became, before they are sent.
	Computed func(version string)
	// ClientIPPolicy is the platform policy; nil preserves older panel semantics.
	ClientIPPolicy *core.WAFClientIP
	NodeRegions    map[string]string
	PanelURL       string
	PublicKeys     [][]byte
	Revoked        []string
	// Hosts are the domains (by domain id) that go through the edge.
	Hosts map[string]EdgeHost
	// Guards tell the project and the allow list of public bucket domains, for the IP block list.
	Guards map[string]*core.WAFDetectionProfile
	// Cache is the platform response cache setting (docs/EDGE-CACHE.md); nil: agents keep
	// their defaults.
	Cache *core.EdgeCachePlatform
	// Purges are the recent manual cache purges every ingress node runs once (by id).
	Purges []EdgePurge
	// VisitorSalt and NextVisitorSalt are daily-rotated in-memory 32-byte keys shared across
	// ingress nodes for seamless HyperLogLog visitor deduplication across UTC midnight.
	VisitorSalt        []byte
	VisitorSaltDay     string
	NextVisitorSalt    []byte
	NextVisitorSaltDay string
	// PowKey, PrevPowKey, and NextPowKey are daily-rotated 32-byte HMAC keys shared across
	// ingress nodes for Edge Proof-of-Work Attack Mode clearance cookies and challenges.
	PowKey     []byte
	PrevPowKey []byte
	NextPowKey []byte
	// FlagsKey is a persistent 32-byte HMAC key shared across ingress nodes to sign /_berth/flags cookies.
	FlagsKey []byte
}

// EdgePurge is one manual cache purge: a host and an optional path prefix.
type EdgePurge struct {
	ID, Host, Prefix string
}

// EdgeHost is one domain's edge settings.
type EdgeHost struct {
	Geo        *core.GeoProfile
	Script     *core.ScriptProfile
	WAF        *core.WAFProfile
	AttackMode *core.AttackModeProfile
	// Detection is not fail-closed and does not make a host need the edge: where the edge does
	// not serve the host, its clients are not judged.
	Detection *core.WAFDetectionProfile
	// Gateway is who may name the visitor for a proxy of the customer's own; nil trusts nobody.
	Gateway *core.WAFGatewayProfile
	// Analytics is set for production domains of services bound to Evumi in host mode. It is
	// not fail-closed: a host without an edge still serves its app, just without the script.
	Analytics *core.AnalyticsProfile
	// OTelRUM enables the first-party Browser RUM OTLP/HTTP trace endpoint (/_berth/otel/v1/traces)
	// on this domain with strict Origin allowlist checks. Never fail-closed.
	OTelRUM     *core.OTelRUMProfile
	Protected   bool
	Toolbar     bool
	ForwardUser bool
	CacheOff    bool // the service turned the response cache off
	Deployment  *agentpb.EdgeDeployment
	Redirects   []core.EdgeRedirect
	FlagsJSON   []byte // compact client-exposed flags.EdgePayload JSON for /_berth/flags
}

// StorageSource says which bucket domains are public right now and how their edge storage
// hosts are configured (internal/panel/objectstorage). The result is keyed by domain id and
// holds only domains whose bucket is public: a missing key is a private (or unknown) bucket.
type StorageSource interface {
	StorageHosts(ctx context.Context, domains []core.Domain) (map[string]core.StorageEdgeHost, error)
}

// StorageMembersSource names the members of every storage cluster (internal/panel/objectstorage):
// the head service that owns the storage domains and the other members whose instances are pooled
// behind them. The result holds only members that are in the cluster.
type StorageMembersSource interface {
	StorageMembers(ctx context.Context) (map[string][]string, error)
}

// SetStorageMembers installs the cluster source. Call before the first push; nil: every storage
// domain routes to its own service only.
func (r *Refresher) SetStorageMembers(src StorageMembersSource) {
	r.mu.Lock()
	r.members = src
	r.mu.Unlock()
}

// StorageDeploymentPrefix starts the pseudo deployment id of an edge storage host.
const StorageDeploymentPrefix = "stor-"

// SetStorage installs the storage source. Call before the first push; nil: every bucket
// domain goes to the panel's anonymous storage proxy.
func (r *Refresher) SetStorage(src StorageSource) {
	r.mu.Lock()
	r.storage = src
	r.mu.Unlock()
}

// edgeStorage reports whether the node's agent serves EdgeHost.storage; unknown counts as "no".
func (r *Refresher) edgeStorage(nodeID string) bool {
	c, ok := r.relayCaps.(interface{ EdgeStorage(string) bool })
	return ok && c.EdgeStorage(nodeID)
}

// staticEdge reports whether the node's agent serves EdgeHost.static; unknown counts as "no".
func (r *Refresher) staticEdge(nodeID string) bool {
	c, ok := r.relayCaps.(interface{ StaticEdge(string) bool })
	return ok && c.StaticEdge(nodeID)
}

func (r *Refresher) staticWaiting(nodeID string) bool {
	c, ok := r.relayCaps.(interface{ StaticWaiting(string) bool })
	return ok && c.StaticWaiting(nodeID)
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
	if in == nil {
		return &agentpb.ApplyEdge{} // storage hosts only: no gate, no platform cache setting
	}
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
	if len(in.VisitorSalt) > 0 && in.VisitorSaltDay != "" {
		ae.VisitorSalt = append([]byte(nil), in.VisitorSalt...)
		ae.VisitorSaltDay = in.VisitorSaltDay
	}
	if len(in.NextVisitorSalt) > 0 && in.NextVisitorSaltDay != "" {
		ae.NextVisitorSalt = append([]byte(nil), in.NextVisitorSalt...)
		ae.NextVisitorSaltDay = in.NextVisitorSaltDay
	}
	if len(in.PowKey) > 0 {
		ae.PowKey = append([]byte(nil), in.PowKey...)
	}
	if len(in.PrevPowKey) > 0 {
		ae.PrevPowKey = append([]byte(nil), in.PrevPowKey...)
	}
	if len(in.NextPowKey) > 0 {
		ae.NextPowKey = append([]byte(nil), in.NextPowKey...)
	}
	if len(in.FlagsKey) > 0 {
		ae.FlagsKey = append([]byte(nil), in.FlagsKey...)
	}
	return ae
}

func edgeRedirectsPB(in []core.EdgeRedirect) []*agentpb.EdgeRedirect {
	if len(in) == 0 {
		return nil
	}
	out := make([]*agentpb.EdgeRedirect, 0, len(in))
	for _, r := range in {
		out = append(out, &agentpb.EdgeRedirect{
			SourcePath: r.SourcePath,
			TargetUrl:  r.TargetURL,
			StatusCode: int32(r.StatusCode),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SourcePath < out[j].SourcePath })
	return out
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
// the edge, must then fail closed. Besides failClosed that is a blocking WAF (CRS and custom
// rules alike: a custom block rule only blocks where the profile blocks) or any script,
// whatever its fail mode.
func (h EdgeHost) guarded() bool {
	return h.failClosed() || h.Script != nil || (h.WAF != nil && h.WAF.Block) ||
		AttackModeEnforces(h.AttackMode)
}

// AttackModeEnforces reports whether the browser check may ask everyone, so nobody may go around
// the edge. Checking by visitor is left out: it acts on attack detection, which does not close what
// goes around the edge either (gRPC, callers held while a service wakes up).
func AttackModeEnforces(p *core.AttackModeProfile) bool {
	return p != nil && (p.Enabled || p.AutoTriggerRPS > 0)
}

// attackModeSent reports whether the edge has anything to do with the profile.
func attackModeSent(p *core.AttackModeProfile) bool {
	return AttackModeEnforces(p) || p != nil && (p.Adaptive == core.AttackModeAdaptiveObserve || p.Adaptive == core.AttackModeAdaptiveOn)
}

func (e *EdgeInput) host(domainID string) (EdgeHost, bool) {
	if e == nil {
		return EdgeHost{}, false
	}
	h, ok := e.Hosts[domainID]
	return h, ok
}

// storageEdgeHost is the edge table entry of a public bucket's domain, or nil when the domain
// keeps the panel's proxy: the node has no edge (or an agent without edge storage), the bucket
// is not public, or the node reaches no storage backend.
func storageEdgeHost(in Input, opt Options, dm core.Domain, host string, sv core.Service, pools map[pool][]string, nodes map[string]string) *agentpb.EdgeHost {
	sh, ok := in.Storage[dm.ID]
	if !ok || opt.NoEdge || opt.NoEdgeStorage || sh.Bucket == "" || sh.Bucket != dm.StorageBucket || len(pools) == 0 {
		return nil
	}
	byWeight := byWeightOf(pools)
	h := &agentpb.EdgeHost{
		Host: host, OrgId: dm.OrgID, EnvId: dm.EnvironmentID, ServiceId: dm.ServiceID,
		Backends:   edgeBackends(byWeight),
		HealthPath: sv.Health.Path,
		// The cache key's generation (docs/EDGE-CACHE.md "Storage hosts"), not a deployment.
		Deployment: &agentpb.EdgeDeployment{DeploymentId: StorageDeploymentPrefix + sh.Generation},
		Storage: &agentpb.EdgeStorage{
			Bucket: sh.Bucket, Prefix: sh.Prefix,
			Cache: &agentpb.EdgeStorageCache{Mode: sh.Cache.Mode, TtlSeconds: int32(sh.Cache.TTLSeconds), SwrSeconds: int32(sh.Cache.SWRSeconds), MaxObjectMb: int32(sh.Cache.MaxObjectMB)},
		},
	}
	if sv.Health.Path != "" {
		h.HealthTimeoutSeconds = int32(sv.Health.TimeoutSeconds)
	}
	if in.Edge != nil && in.Edge.Guards[dm.ID] != nil {
		h.WafDetectionJson, _ = json.Marshal(in.Edge.Guards[dm.ID])
	}
	for _, b := range h.Backends {
		b.NodeId = nodes[b.Url]
		b.Region = in.NodeRegions[b.NodeId]
		if in.Edge != nil {
			if r := in.Edge.NodeRegions[b.NodeId]; r != "" {
				b.Region = r
			}
		}
	}
	return h
}

// Edge rejects the whole host if a proxy has an invalid service ID, even for an empty pool.
var proxyServiceID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// Resolve from the routed instances, including private HTTP services, without
// creating a public router for the target. Only same-environment IPs qualify.
func artifactProxies(in Input, opt Options, site core.Service, env string, routes []core.StaticProxyRoute) []*agentpb.EdgeStaticProxy {
	return artifactProxiesPrepared(prepareRender(in), in, opt, site, env, routes)
}

func artifactProxiesPrepared(pr *preparedRender, in Input, opt Options, site core.Service, env string, routes []core.StaticProxyRoute) []*agentpb.EdgeStaticProxy {
	var out []*agentpb.EdgeStaticProxy
	for _, route := range routes {
		if len(out) >= 10 || !core.ValidStaticProxyPrefix(route.Prefix) {
			continue
		}
		if route.ServiceID == site.ID || !proxyServiceID.MatchString(route.ServiceID) {
			continue
		}
		dst, found := in.Services[route.ServiceID]
		if found && (dst.ID != route.ServiceID || dst.OrgID != site.OrgID || dst.ProjectID != site.ProjectID) {
			continue
		}
		// The binding owns its prefix until explicitly removed. An unavailable
		// target must leave an empty pool so a broader route cannot take over.
		p := &agentpb.EdgeStaticProxy{ServiceId: route.ServiceID, Prefix: route.Prefix, StripPrefix: route.StripPrefix}
		out = append(out, p)
		if !found || !site.StaticProxyTarget(&dst) {
			continue
		}
		for _, d := range pr.domainsBySvcEnv[svcEnvKey{dst.ID, env}] {
			guard, _ := in.Edge.host(d.ID)
			p.Protected = p.Protected || guard.Protected
		}
		if dst.Paused || dst.Port <= 0 {
			continue
		}
		for _, i := range pr.instancesFor(dst.ID, env) {
			if i.OrgID != site.OrgID || i.ServiceKind() != core.ServiceHTTP || !Routable(i) || !ReachableFrom(i, opt.NodeID) {
				continue
			}
			addr, err := netip.ParseAddrPort(i.BackendAddr)
			if err != nil || addr.Port() == 0 || addr.Addr().Zone() != "" || addr.Addr().IsUnspecified() || addr.Addr().IsMulticast() || addr.Addr().IsLinkLocalUnicast() {
				continue
			}
			p.Backends = append(p.Backends, &agentpb.EdgeBackend{Url: "http://" + addr.String(), NodeId: i.NodeID, Weight: int32(i.Weight), Region: in.NodeRegions[i.NodeID]})
		}
		sort.Slice(p.Backends, func(a, b int) bool { return p.Backends[a].Url < p.Backends[b].Url })
	}
	sort.SliceStable(out, func(a, b int) bool { return len(out[a].Prefix) > len(out[b].Prefix) })
	return out
}
