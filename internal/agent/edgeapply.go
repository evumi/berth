package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/edge"
	"github.com/evumi/berth/internal/agent/traefik"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"google.golang.org/protobuf/proto"
)

// EdgeApplier takes the edge proxy's host table (*edge.Server).
type EdgeApplier interface {
	Apply(*agentpb.ApplyEdge) error
}

// edgeRunner is the node's edge proxy as Hello and Heartbeat report it.
type edgeRunner struct {
	srv  *edge.Server // nil: not running (off, or the port could not be bound)
	port int
	why  string // why srv is nil
	stop context.CancelFunc
	done chan struct{}
}

// status is EdgeStatus for Hello and Heartbeat; nil on nodes that are not ingress nodes.
func (r *edgeRunner) status() *agentpb.EdgeStatus {
	if r == nil {
		return nil
	}
	if r.srv == nil {
		return &agentpb.EdgeStatus{Port: int32(r.port), Error: r.why}
	}
	ok, why := r.srv.Running()
	return &agentpb.EdgeStatus{Running: ok, Port: int32(r.port), Error: why, Cache: r.srv.CacheStatus(), Analytics: analyticsHosts(r.srv.AnalyticsCounts())}
}

func analyticsHosts(counts map[string]map[string]uint64) []*agentpb.EdgeAnalyticsHost {
	out := make([]*agentpb.EdgeAnalyticsHost, 0, len(counts))
	for host, c := range counts {
		out = append(out, &agentpb.EdgeAnalyticsHost{Host: host, Outcomes: c})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Host < out[b].Host })
	return out
}

// startEdge runs the edge proxy on ingress nodes and points the Traefik writer at it. The port
// is bound before Traefik is told about it: an edge that cannot listen (port busy) leaves
// EdgeURL empty, so nothing is routed to a dead or foreign listener, and Hello reports it so
// the panel sends the node no hostname that needs the edge (protected ones fail closed).
func startEdge(ctx context.Context, cfg Config, nodeID string, ingress bool, routes *traefik.Writer) *edgeRunner {
	if !ingress {
		return nil
	}
	logger := cfg.Logger.With("component", "edge")
	if cfg.EdgeLogs != nil {
		logger = slog.New(cfg.EdgeLogs.Handler(logger.Handler()))
	}
	if cfg.EdgeAddr == "" {
		logger.Warn("edge proxy is off (--edge off): protected hostnames answer 503 on this node and toolbars are not injected")
		return &edgeRunner{why: "edge proxy is off (--edge off)"}
	}
	e := edge.New(edge.Config{Geo: cfg.Geo, WAF: cfg.WAF, Moe: cfg.Moe, Addr: cfg.EdgeAddr, StateFile: filepath.Join(cfg.DataDir, "edge-table.json"),
		CacheDir: filepath.Join(cfg.DataDir, "edge-cache"), Log: logger, NodeID: nodeID})
	r := &edgeRunner{port: e.Port()}
	// Never a database's external port, whether or not the edge got its port.
	docker.ReserveHostPorts(r.port)
	ln, err := e.Listen()
	if err != nil {
		logger.Error("EDGE PROXY NOT RUNNING: protected hostnames answer 503 on this node until the agent restarts with a free --edge address",
			"addr", cfg.EdgeAddr, "err", err)
		r.why = err.Error()
		return r
	}
	logger.Info("edge: listener started")
	r.srv = e
	routes.EdgeURL = e.URL()
	ctx, r.stop = context.WithCancel(ctx)
	r.done = make(chan struct{})
	go func() {
		defer close(r.done)
		defer logger.Info("edge: listener stopped")
		if err := e.Serve(ctx, ln); err != nil {
			logger.Error("edge proxy stopped; protected and toolbar hostnames answer 502", "err", err)
		}
	}()
	return r
}

// applyEdge installs the edge table that travels with a route document before the document is
// written, so Traefik never sends a hostname to an edge that does not know it yet. A stale
// document is left to the Traefik writer (which reports it) and changes nothing here. Without
// an edge the table is dropped and the document still applies: the Traefik writer points the
// edge routers at a closed port, so those hostnames fail closed while every other route (other
// tenants') goes on.
func (d *dispatcher) applyEdge(req *agentpb.ApplyRoutes) error {
	if d.routes == nil || d.routes.Stale(req.GetVersion()) {
		return nil
	}
	if d.edge == nil {
		if n := len(req.GetEdge().GetHosts()); n > 0 && d.log != nil {
			d.log.Warn("routes use the edge proxy, which is not running on this node; those hostnames fail closed", "hosts", n)
		}
		return nil
	}
	// The table is ordered by the route version it travels with (a re-push after a stale answer
	// carries a new ApplyRoutes version and the edge table of the old one).
	ae := &agentpb.ApplyEdge{}
	if req.GetEdge() != nil {
		ae = proto.Clone(req.GetEdge()).(*agentpb.ApplyEdge)
	}
	ae.Version = req.GetVersion()
	// Wake pages are the panel's: through the relay like every other panel route, so they wait
	// out a panel move instead of failing (closed, like Traefik's, without a relay).
	for _, h := range ae.GetHosts() {
		for _, b := range h.GetBackends() {
			if b.GetUrl() == traefik.PanelRelayURLToken {
				b.Url = d.routes.PanelRelayURL
				if b.Url == "" {
					b.Url = traefik.EdgeClosedURL
				}
			}
		}
	}
	var err error
	if applier, ok := d.edge.(interface {
		ApplyWithClientIP(*agentpb.ApplyEdge, *core.WAFClientIP) error
	}); ok && len(req.GetClientIpPolicy()) > 0 {
		policy := clientIPFromRoutes(req)
		err = applier.ApplyWithClientIP(ae, &policy)
	} else {
		err = d.edge.Apply(ae)
	}
	if err != nil && !errors.Is(err, edge.ErrStale) {
		return fmt.Errorf("edge: %w", err)
	}
	return nil
}
