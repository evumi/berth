package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
)

// nodeUsageFresh is how long after the panel last heard from a node its heartbeat still shows
// as live usage. Measured on the panel clock (LastSeen), never the agent's: a skewed agent clock
// must not flicker or hide it. 45 s leaves room for heartbeat gaps a busy Docker daemon
// stretches to 20-25 s, and still turns a stalled heartbeat loop on a live stream into null.
const nodeUsageFresh = 45 * time.Second

// nodeMemoryFresh is how old the newest node memory point may be to show as current.
const nodeMemoryFresh = 5 * time.Minute

// nodeMemory is one minute of a node's memory by owner (MB). Detailed false: the agent is too
// old to report a breakdown, so only total, used and panel are known.
type nodeMemory struct {
	At             time.Time `json:"at"`
	Detailed       bool      `json:"detailed"`
	TotalMB        int       `json:"total_mb"`
	UsedMB         int       `json:"used_mb"`
	UsedMBMax      int       `json:"used_mb_max,omitempty"`
	WorkloadsMB    int       `json:"workloads_mb"`
	WorkloadsMBMax int       `json:"workloads_mb_max,omitempty"`
	BuildkitMB     int       `json:"buildkit_mb"`
	IngressMB      int       `json:"ingress_mb"`
	ProxiesMB      int       `json:"proxies_mb"`
	RegistryMB     int       `json:"registry_mb"`
	AgentMB        int       `json:"agent_mb"`
	PanelMB        int       `json:"panel_mb"`
	OtherMB        int       `json:"other_mb"`
	// HeadscaleMB is null when the node runs no Headscale or its agent cannot tell.
	HeadscaleMB *int `json:"headscale_mb"`
}

func toNodeMemory(p store.NodeMetricPoint) nodeMemory {
	return nodeMemory{
		At: p.At, Detailed: p.Detailed, TotalMB: p.TotalMB, UsedMB: p.UsedMB, WorkloadsMB: p.WorkloadsMB,
		BuildkitMB: p.BuildkitMB, IngressMB: p.IngressMB, ProxiesMB: p.ProxiesMB, RegistryMB: p.RegistryMB,
		AgentMB: p.AgentMB, PanelMB: p.PanelMB, HeadscaleMB: p.HeadscaleMB,
		// other berth.system containers are too small to chart on their own
		OtherMB: p.OtherMB() + p.SystemOtherMB,
	}
}

type nodeWithMemory struct {
	core.Node
	Memory        *nodeMemory           `json:"memory"`
	OfflineReport *deploy.OfflineReport `json:"offline_report,omitempty"`
	// Control is the live control stream (docs/CONTROL-PLANE-OVER-MESH.md): which path it
	// uses as the panel sees it, the peer address, what the agent dialed and its last switch
	// failure. Null when the node is not connected.
	Control *agentsrv.ControlStatus `json:"control"`
	// EdgeCache is the ingress node's response cache as of its last heartbeat
	// (docs/EDGE-CACHE.md). Null when the node is not connected or reports none.
	EdgeCache *agentsrv.EdgeCacheStatus `json:"edge_cache"`
	// S3Gateway is what the node's object storage gateway reports (docs/ARCHITECTURE.md "Object
	// storage gateway"), added up over the environments it serves. Null when the node reports none.
	S3Gateway *nodeS3Gateway `json:"s3_gateway"`
	// Usage is the host's CPU and disk use from the last heartbeat of the current connection.
	// Null when the node is not connected or the panel has not heard from it for
	// nodeUsageFresh.
	Usage *nodeUsage `json:"usage"`
	// Connectivity is the node's recent control connection history (docs/API.md "Nodes").
	Connectivity nodeConnectivity `json:"connectivity"`
}

// nodeConnectivity summarizes how often the node's control connection to the panel dropped.
// Drops counts the unclean ones in the window (the node_flapping rule counts the same);
// Recent lists every disconnect of the last week, newest first, orderly closes included.
type nodeConnectivity struct {
	WindowSeconds int              `json:"window_seconds"`
	Drops         int              `json:"drops"`
	AwaySince     *time.Time       `json:"away_since,omitempty"`
	Recent        []nodeDisconnect `json:"recent"`
}

type nodeDisconnect struct {
	LeftAt      time.Time  `json:"left_at"`
	BackAt      *time.Time `json:"back_at,omitempty"`
	AwaySeconds int        `json:"away_seconds"`
	Reason      string     `json:"reason"`
	Path        string     `json:"path"`
	Clean       bool       `json:"clean"`
}

const (
	nodeConnectivityWindow = 24 * time.Hour
	nodeConnectivityRecent = 7 * 24 * time.Hour
	nodeConnectivityMax    = 20
)

// nodeConnectivities reads the history once for the whole list. A failed read leaves every
// node with an empty history rather than failing the page.
func (s *server) nodeConnectivities(ctx context.Context) map[string]nodeConnectivity {
	now := s.now()
	rows, err := s.d.Store.System().NodeDisconnects(ctx, now.Add(-nodeConnectivityRecent))
	if err != nil {
		s.log.WarnContext(ctx, "node connectivity history", "err", err)
		return nil
	}
	out := map[string]nodeConnectivity{}
	for _, d := range slices.Backward(rows) { // newest first
		c := out[d.NodeID]
		if !d.Clean && now.Sub(d.LeftAt) <= nodeConnectivityWindow {
			c.Drops++
		}
		if len(c.Recent) < nodeConnectivityMax {
			v := nodeDisconnect{LeftAt: d.LeftAt, AwaySeconds: int(d.Away(now).Seconds()), Reason: d.Reason, Path: d.Path, Clean: d.Clean}
			if !d.BackAt.IsZero() {
				back := d.BackAt
				v.BackAt = &back
			} else if c.AwaySince == nil {
				left := d.LeftAt
				c.AwaySince = &left
			}
			c.Recent = append(c.Recent, v)
		}
		out[d.NodeID] = c
	}
	return out
}

// nodeS3Gateway totals one node's S3 gateway: the client connections open now, the environments
// it serves, the dials to storage members that failed since the agent started, and how many of
// the members it probes it currently sees down.
type nodeS3Gateway struct {
	Connections  int   `json:"connections"`
	Environments int   `json:"environments"`
	DialFailures int64 `json:"dial_failures"`
	MembersDown  int   `json:"members_down"`
}

func toNodeS3Gateway(n agentsrv.S3GatewayNode) *nodeS3Gateway {
	g := &nodeS3Gateway{Connections: n.ActiveConns(), Environments: len(n.Envs)}
	down := map[string]bool{}
	for _, e := range n.Envs {
		for _, m := range e.Members {
			g.DialFailures += m.DialFailures
			if !m.Up {
				down[m.NodeID] = true
			}
		}
	}
	g.MembersDown = len(down)
	return g
}

// NodeS3Gateway reports a node's S3 gateway counters from its last heartbeat (agentsrv.Registry).
type NodeS3Gateway interface {
	S3Gateway(nodeID string) (agentsrv.S3GatewayNode, bool)
}

// nodeUsage is a node's live host usage. CPU and disk are not stored: history comes from
// polling. At is when the panel last heard from the node (its clock, not the agent's).
// DiskTotalMB 0 means an agent too old to report its disk size.
type nodeUsage struct {
	At           time.Time `json:"at"`
	CPUUsedMilli int       `json:"cpu_used_milli"`
	DiskTotalMB  int       `json:"disk_total_mb"`
	DiskFreeMB   int       `json:"disk_free_mb"`
}

func toNodeUsage(h *agentpb.Heartbeat, seen time.Time) *nodeUsage {
	return &nodeUsage{
		At:           seen.UTC(),
		CPUUsedMilli: max(0, int(h.GetCpuUsedMilli())),
		DiskTotalMB:  max(0, int(h.GetDiskTotalMb())),
		DiskFreeMB:   max(0, int(h.GetDiskFreeMb())),
	}
}

// NodeControl is the live control stream view (*agentsrv.Registry).
type NodeControl interface {
	ControlStatus(nodeID string) (agentsrv.ControlStatus, bool)
}

func (s *server) listNodes(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ns, err := s.d.Store.System().ListNodes(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var latest map[string]store.NodeMetricPoint
	if s.d.Telemetry != nil && s.d.Telemetry.TelemetryStore() != nil {
		latest, err = s.d.Telemetry.TelemetryStore().LatestNodeMetrics(ctx, s.now().Add(-nodeMemoryFresh))
		if err == nil && !s.d.Telemetry.IsMigrated() {
			if legacy, lerr := s.d.Store.System().LatestNodeMetrics(ctx, s.now().Add(-nodeMemoryFresh)); lerr == nil {
				if latest == nil {
					latest = legacy
				} else {
					for id, pt := range legacy {
						if cur, ok := latest[id]; !ok || pt.At.After(cur.At) {
							latest[id] = pt
						}
					}
				}
			}
		}
	} else {
		latest, err = s.d.Store.System().LatestNodeMetrics(ctx, s.now().Add(-nodeMemoryFresh))
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	conn := s.nodeConnectivities(ctx)
	out := make([]nodeWithMemory, len(ns))
	for i, n := range ns {
		if n.Warnings == nil {
			n.Warnings = []string{} // documented as always an array
		}
		out[i] = nodeWithMemory{Node: n, Connectivity: conn[n.ID]}
		out[i].Connectivity.WindowSeconds = int(nodeConnectivityWindow.Seconds())
		if out[i].Connectivity.Recent == nil {
			out[i].Connectivity.Recent = []nodeDisconnect{}
		}
		if n.Status == core.NodeOnline {
			out[i].Connectivity.AwaySince = nil // a row left open by a crash: the node is here
		}
		s.addOfflineReport(&out[i])
		if s.d.NodeControl != nil {
			if c, ok := s.d.NodeControl.ControlStatus(n.ID); ok {
				out[i].Control = &c
			}
		}
		if s.d.NodeEdgeCache != nil {
			if c, ok := s.d.NodeEdgeCache.EdgeCacheStatus(n.ID); ok {
				out[i].EdgeCache = &c
			}
		}
		if s.d.NodeS3Gateway != nil {
			if g, ok := s.d.NodeS3Gateway.S3Gateway(n.ID); ok {
				out[i].S3Gateway = toNodeS3Gateway(g)
			}
		}
		if s.d.EdgeAgents != nil {
			fresh := !n.LastSeen.IsZero() && s.now().Sub(n.LastSeen) <= nodeUsageFresh
			if hb, ok := s.d.EdgeAgents.LastHeartbeat(n.ID); ok && hb != nil && fresh {
				out[i].Usage = toNodeUsage(hb, n.LastSeen)
			}
		}
		if p, ok := latest[n.ID]; ok {
			m := toNodeMemory(p)
			out[i].Memory = &m
		}
	}
	writeJSON(w, http.StatusOK, items(out))
}

func (s *server) nodeMetrics(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "node")
	if _, err := s.d.Store.System().Node(ctx, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	now := s.now()
	since := now.Add(-time.Hour)
	if v := r.URL.Query().Get("since"); v != "" {
		var err error
		if since, err = time.Parse(time.RFC3339Nano, v); err != nil {
			s.writeError(w, r, invalid("since", "since must be an RFC 3339 time"))
			return
		}
	}
	var ts *telemetry.Store
	if s.d.Telemetry != nil {
		ts = s.d.Telemetry.TelemetryStore()
	}
	maxRetain := metricsRetention
	if ts != nil {
		maxRetain = time.Duration(core.TelemetryMaxRetentionDays) * 24 * time.Hour
	}
	if since.Before(now.Add(-maxRetain)) {
		since = now.Add(-maxRetain)
	}
	const metricsTierGrace = 5 * time.Minute
	if ts != nil && now.Sub(since) > metricsRetention+metricsTierGrace {
		hot1hDays := core.TelemetryDefaultMetrics1hDays
		if cfg, cerr := s.d.Telemetry.Settings(ctx); cerr == nil && cfg.Metrics1hDays > 0 {
			hot1hDays = cfg.Metrics1hDays
		}
		var rollups []core.NodeMetricRollupPoint
		var err error
		resSec := 3600
		tier := "hot"
		if now.Sub(since) > time.Duration(hot1hDays)*24*time.Hour+metricsTierGrace {
			resSec = 86400
			tier = "warm"
			rollups, err = ts.NodeMetrics1d(ctx, id, since, now)
		} else {
			rollups, err = ts.NodeMetrics1h(ctx, id, since, now)
			if err == nil && len(rollups) == 0 {
				resSec = 86400
				tier = "warm"
				rollups, err = ts.NodeMetrics1d(ctx, id, since, now)
			}
		}
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		out := make([]nodeMemory, 0, len(rollups))
		for _, p := range rollups {
			berthOwned := p.WorkloadsMBAvg + p.BuildkitMBAvg + p.IngressMBAvg + p.ProxiesMBAvg + p.RegistryMBAvg + p.AgentMBAvg + p.PanelMBAvg + p.SystemOtherMBAvg
			var headscale *int
			if p.HeadscaleMBAvg != nil {
				mb := int(*p.HeadscaleMBAvg)
				headscale = &mb
				berthOwned += *p.HeadscaleMBAvg
			}
			unattributed := max(int64(0), p.UsedMBAvg-berthOwned)
			out = append(out, nodeMemory{
				At: p.At, Detailed: p.Detailed, TotalMB: int(p.TotalMB),
				UsedMB: int(p.UsedMBAvg), UsedMBMax: int(p.UsedMBMax),
				WorkloadsMB: int(p.WorkloadsMBAvg), WorkloadsMBMax: int(p.WorkloadsMBMax),
				BuildkitMB: int(p.BuildkitMBAvg), IngressMB: int(p.IngressMBAvg),
				ProxiesMB: int(p.ProxiesMBAvg), RegistryMB: int(p.RegistryMBAvg),
				AgentMB: int(p.AgentMBAvg), PanelMB: int(p.PanelMBAvg),
				OtherMB: int(unattributed + p.SystemOtherMBAvg), HeadscaleMB: headscale,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"points": out, "resolution_seconds": resSec, "tier": tier})
		return
	}
	var pts []store.NodeMetricPoint
	var err error
	if ts != nil {
		pts, err = ts.NodeMetrics1m(ctx, id, since)
		if err == nil && !s.d.Telemetry.IsMigrated() && len(pts) == 0 {
			if legacy, lerr := s.d.Store.System().NodeMetrics(ctx, id, since); lerr == nil {
				pts = legacy
			}
		}
	} else {
		pts, err = s.d.Store.System().NodeMetrics(ctx, id, since)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]nodeMemory, len(pts))
	for i, p := range pts {
		out[i] = toNodeMemory(p)
	}
	writeJSON(w, http.StatusOK, map[string]any{"points": out, "resolution_seconds": 60, "tier": "hot"})
}

func (s *server) createJoinToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Ingress bool `json:"ingress"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Nodes == nil {
		s.writeError(w, r, unavailable("node enrollment"))
		return
	}
	tok, cmd, exp, err := s.d.Nodes.CreateJoinToken(r.Context(), req.Ingress, s.user(r).ID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": tok, "command": cmd, "expires_at": exp.UTC()})
}

func (s *server) deleteNode(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "node")
	if _, err := s.d.Store.System().Node(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	if s.d.Nodes == nil {
		s.writeError(w, r, unavailable("node management"))
		return
	}
	if err := s.d.Nodes.RemoveNode(r.Context(), id); err != nil {
		s.writeError(w, r, err)
		return
	}
	noContent(w)
}

// NodeDrainer moves a node's stateless services elsewhere (deploy.Orchestrator.DrainNode).
type NodeDrainer interface {
	DrainNode(ctx context.Context, nodeID string) (deploy.DrainReport, error)
}

// drainNode cordons the node, then queues a move of each service that can leave it. The
// response lists what moves and what stays (data on the node) and why.
func (s *server) drainNode(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "node")
	if s.d.Drainer == nil {
		s.writeError(w, r, unavailable("node drain"))
		return
	}
	if err := s.cordonNode(ctx, id); err != nil {
		s.writeError(w, r, err)
		return
	}
	rep, err := s.d.Drainer.DrainNode(ctx, id)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.auditNode(r, "node.drain", id, map[string]any{"moved": len(rep.Moved), "blocked": len(rep.Blocked)})
	writeJSON(w, http.StatusOK, rep)
}

// cordonNode sets the node's cordoned flag, keeping its roles.
func (s *server) cordonNode(ctx context.Context, id string) error {
	s.nodeSched.Lock()
	defer s.nodeSched.Unlock()
	n, err := s.d.Store.System().Node(ctx, id)
	if err != nil || n.Cordoned {
		return err
	}
	return s.d.Store.System().SetNodeScheduling(ctx, id, store.NodeScheduling{Worker: n.Worker, Builder: n.Builder, Cordoned: true})
}

// PanelEndpoints is the agent endpoint list (*agentsrv.Server): addresses agents try before
// their --panel, used to move the panel to another machine.
type PanelEndpoints interface {
	AgentEndpoints(ctx context.Context) ([]string, error)
	SetAgentEndpoints(ctx context.Context, addrs []string) ([]string, error)
	AgentEndpointStatus() []agentsrv.EndpointStatus
}

type panelEndpointsView struct {
	Endpoints []string                  `json:"endpoints"`
	Nodes     []agentsrv.EndpointStatus `json:"nodes"`
	// MeshControl: the control plane's own mesh address agents move their stream to
	// (docs/CONTROL-PLANE-OVER-MESH.md). Configured false: no mesh. Configured with an empty
	// address: the panel host is not a mesh member, so streams stay on the public entrance.
	MeshControl meshControlView `json:"mesh_control"`
	// Retired are addresses of a control plane that is gone for good; agents never dial them.
	Retired []string `json:"retired"`
}

// retiredEndpoints is optionally implemented by PanelEndpoints (*agentsrv.Server).
type retiredEndpoints interface {
	AgentRetiredEndpoints(ctx context.Context) ([]string, error)
	SetAgentRetiredEndpoints(ctx context.Context, addrs []string) ([]string, error)
}

type meshControlView struct {
	Configured bool   `json:"configured"`
	Address    string `json:"address"`
}

// meshControlOf reads the mesh control view from endpoint lists that provide it.
func meshControlOf(p PanelEndpoints) meshControlView {
	m, ok := p.(interface {
		MeshControlAddr() string
		MeshControlConfigured() bool
	})
	if !ok {
		return meshControlView{}
	}
	return meshControlView{Configured: m.MeshControlConfigured(), Address: m.MeshControlAddr()}
}

func panelEndpointsResponse(endpoints []string, nodes []agentsrv.EndpointStatus, mesh meshControlView) panelEndpointsView {
	// Protobuf empty repeated fields may arrive as nil; the HTTP contract uses arrays.
	if endpoints == nil {
		endpoints = []string{}
	}
	if nodes == nil {
		nodes = []agentsrv.EndpointStatus{}
	}
	for i := range nodes {
		if nodes[i].Endpoints == nil {
			nodes[i].Endpoints = []string{}
		}
	}
	return panelEndpointsView{Endpoints: endpoints, Nodes: nodes, MeshControl: mesh}
}

func (s *server) getPanelEndpoints(w http.ResponseWriter, r *http.Request) {
	if s.d.PanelEndpoints == nil {
		s.writeError(w, r, unavailable("panel endpoints"))
		return
	}
	eps, err := s.d.PanelEndpoints.AgentEndpoints(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	v := panelEndpointsResponse(eps, s.d.PanelEndpoints.AgentEndpointStatus(), meshControlOf(s.d.PanelEndpoints))
	if v.Retired, err = s.retiredOf(r.Context()); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// retiredOf is the retired list as an array ([] when the panel keeps none).
func (s *server) retiredOf(ctx context.Context) ([]string, error) {
	re, ok := s.d.PanelEndpoints.(retiredEndpoints)
	if !ok {
		return []string{}, nil
	}
	out, err := re.AgentRetiredEndpoints(ctx)
	if out == nil {
		out = []string{}
	}
	return out, err
}

// ingressEndpointConflict names the first ingress hostname (name:443) among addrs that the
// platform or a tenant already serves, and why it cannot be an agent endpoint.
func (s *server) ingressEndpointConflict(ctx context.Context, addrs []string) (host, why string, err error) {
	hosts := agentsrv.IngressHosts(addrs)
	if len(hosts) == 0 {
		return "", "", nil
	}
	for _, h := range hosts {
		if s.ownHost(h) {
			return h, "is a hostname of the panel or the mesh", nil
		}
	}
	domains, err := s.d.Store.System().AllDomains(ctx)
	if err != nil {
		return "", "", err
	}
	for _, d := range domains {
		if slices.Contains(hosts, strings.ToLower(strings.TrimSuffix(d.Hostname, "."))) {
			return strings.ToLower(d.Hostname), "is a domain of a service", nil
		}
	}
	return "", "", nil
}

func (s *server) putPanelEndpoints(w http.ResponseWriter, r *http.Request) {
	if s.d.PanelEndpoints == nil {
		s.writeError(w, r, unavailable("panel endpoints"))
		return
	}
	var req struct {
		Endpoints []string `json:"endpoints"`
		// Retired absent: unchanged. Present without endpoints: only the retired list is set.
		Retired *[]string `json:"retired"`
	}
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	setLive := req.Endpoints != nil || req.Retired == nil
	live, err := agentsrv.ValidPanelEndpoints(req.Endpoints)
	if err != nil {
		s.writeError(w, r, invalid("endpoints", "each endpoint must be host:port (at most 8)"))
		return
	}
	// A name on 443 becomes a TLS passthrough route on every ingress node, ahead of any HTTP
	// route for that name: it must not be the panel's, the mesh's or a tenant's.
	if setLive {
		if host, why, err := s.ingressEndpointConflict(r.Context(), live); err != nil {
			s.writeError(w, r, err)
			return
		} else if host != "" {
			s.writeError(w, r, invalid("endpoints", host+" on port 443 is served through the ingress and "+why))
			return
		}
	}
	var retired []string
	re, canRetire := s.d.PanelEndpoints.(retiredEndpoints)
	if req.Retired != nil {
		if !canRetire {
			s.writeError(w, r, unavailable("retired panel endpoints"))
			return
		}
		var err error
		if retired, err = agentsrv.ValidRetiredEndpoints(*req.Retired); err != nil {
			s.writeError(w, r, invalid("retired", "each endpoint must be host:port (at most 16)"))
			return
		}
		// Refuse before anything is stored: an address cannot be live and retired, and a
		// request must not save its endpoints and then fail on its retired list.
		if mesh := meshControlOf(s.d.PanelEndpoints).Address; mesh != "" && slices.Contains(retired, strings.ToLower(mesh)) {
			s.writeError(w, r, invalid("retired", mesh+" is the control plane's mesh address"))
			return
		}
		if setLive {
			for _, a := range retired {
				if slices.Contains(live, a) {
					s.writeError(w, r, invalid("retired", a+" is also in endpoints"))
					return
				}
			}
		}
	}
	var eps []string
	if setLive {
		eps, err = s.d.PanelEndpoints.SetAgentEndpoints(r.Context(), req.Endpoints)
		// The ingress nodes get or lose the passthrough routes of name:443 entries. The list is
		// stored either way; a push that did not reach a node follows with the next one.
		if err == nil && s.d.Routes != nil {
			if rerr := s.d.Routes.RefreshRoutes(r.Context()); rerr != nil {
				s.log.WarnContext(r.Context(), "refresh routes after the agent endpoints changed", "err", rerr)
			}
		}
	} else {
		eps, err = s.d.PanelEndpoints.AgentEndpoints(r.Context())
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	details := map[string]any{"endpoints": eps}
	if req.Retired != nil {
		if retired, err = re.SetAgentRetiredEndpoints(r.Context(), retired); err != nil {
			// The endpoint list above is stored and pushed: that much happened and is recorded.
			if setLive {
				s.auditPlatform(r, "node.panel_endpoints", details)
			}
			s.writeError(w, r, err)
			return
		}
		details["retired"] = retired
	}
	s.auditPlatform(r, "node.panel_endpoints", details)
	v := panelEndpointsResponse(eps, s.d.PanelEndpoints.AgentEndpointStatus(), meshControlOf(s.d.PanelEndpoints))
	if v.Retired, err = s.retiredOf(r.Context()); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}
