package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"sort"
	"sync"
	"time"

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
	port int
	stop context.CancelFunc
	done chan struct{}

	mu   sync.Mutex
	srv  *edge.Server       // nil: not running (off, or the address cannot be bound yet)
	why  string             // why srv is nil: the latest listen error, not the first one
	onUp func(*edge.Server) // tells the dispatcher about a listener that came up after startup
}

// server is the edge proxy once its listener is bound; nil before that and when it is off.
func (r *edgeRunner) server() *edge.Server {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.srv
}

// attach hands the edge to the dispatcher: now when it is already listening, else as soon as a
// retry binds the address.
func (r *edgeRunner) attach(up func(*edge.Server)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.onUp = up
	srv := r.srv
	r.mu.Unlock()
	if srv != nil {
		up(srv)
	}
}

// status is EdgeStatus for Hello and Heartbeat; nil on nodes that are not ingress nodes.
func (r *edgeRunner) status() *agentpb.EdgeStatus {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	srv, why := r.srv, r.why
	r.mu.Unlock()
	if srv == nil {
		return &agentpb.EdgeStatus{Port: int32(r.port), Error: why}
	}
	ok, why := srv.Running()
	svcMetrics, winSec, atUnix, bounds := srv.LatencySnapshot()
	ps := srv.PoWMetrics()
	return &agentpb.EdgeStatus{
		BackendHealth:         true,
		BackendOutages:        backendOutages(srv.BackendOutages(time.Now())),
		Running:               ok,
		Port:                  int32(r.port),
		Error:                 why,
		Cache:                 srv.CacheStatus(),
		Analytics:             analyticsHosts(srv.AnalyticsCounts()),
		ServiceMetrics:        svcMetrics,
		MetricsWindowSeconds:  winSec,
		MetricsAtUnix:         atUnix,
		LatencyBucketBoundsMs: bounds,
		Pow: &agentpb.EdgePoWStatus{
			Issued:            ps.Issued,
			Passed:            ps.Passed,
			Failed:            ps.Failed,
			BlockedNonBrowser: ps.BlockedNonBrowser,
			AutoTriggered:     ps.AutoTriggered,
		},
	}
}

func (r *edgeRunner) drainTrafficDeltas() []*agentpb.EdgeTrafficDelta {
	if r == nil {
		return nil
	}
	if srv := r.server(); srv != nil {
		return srv.DrainTrafficDeltas()
	}
	return nil
}

func (r *edgeRunner) drainCheckDeltas() []*agentpb.EdgeCheckDelta {
	if r == nil {
		return nil
	}
	if srv := r.server(); srv != nil {
		return srv.DrainCheckDeltas()
	}
	return nil
}

func (r *edgeRunner) requeueCheckDeltas(deltas []*agentpb.EdgeCheckDelta) {
	if r == nil || len(deltas) == 0 {
		return
	}
	if srv := r.server(); srv != nil {
		srv.RequeueCheckDeltas(deltas)
	}
}

func (r *edgeRunner) requeueTrafficDeltas(deltas []*agentpb.EdgeTrafficDelta) {
	if r == nil || len(deltas) == 0 {
		return
	}
	if srv := r.server(); srv != nil {
		srv.RequeueTrafficDeltas(deltas)
	}
}

func analyticsHosts(counts map[string]map[string]uint64) []*agentpb.EdgeAnalyticsHost {
	out := make([]*agentpb.EdgeAnalyticsHost, 0, len(counts))
	for host, c := range counts {
		out = append(out, &agentpb.EdgeAnalyticsHost{Host: host, Outcomes: c})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Host < out[b].Host })
	return out
}

// edgeListenRetry is the wait between attempts to bind the edge address: short at first (a
// loopback that is configured late in boot is there within seconds), then every max.
type edgeListenRetry struct{ min, max time.Duration }

var defaultEdgeListenRetry = edgeListenRetry{min: time.Second, max: 15 * time.Second}

// startEdge runs the edge proxy on ingress nodes and points the Traefik writer at it. The port
// is bound before Traefik is told about it: an edge that cannot listen (port busy, loopback not
// configured yet) leaves EdgeURL empty, so nothing is routed to a dead or foreign listener, and
// Hello reports it so the panel sends the node no hostname that needs the edge (protected ones
// fail closed). The bind is retried until it succeeds; the next Heartbeat then reports the edge
// as running and the panel pushes the routes again.
func startEdge(ctx context.Context, cfg Config, nodeID string, ingress bool, routes *traefik.Writer) *edgeRunner {
	return startEdgeWith(ctx, cfg, nodeID, ingress, routes, nil, defaultEdgeListenRetry)
}

// startEdgeWith is startEdge with the listen call (nil: the edge's own) and the retry pace.
func startEdgeWith(ctx context.Context, cfg Config, nodeID string, ingress bool, routes *traefik.Writer,
	listen func(*edge.Server) (net.Listener, error), retry edgeListenRetry) *edgeRunner {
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
	if listen == nil {
		listen = (*edge.Server).Listen
	}
	if retry.min <= 0 || retry.max < retry.min {
		retry = defaultEdgeListenRetry
	}
	e := edge.New(edge.Config{Geo: cfg.Geo, WAF: cfg.WAF, Moe: cfg.Moe, OTel: cfg.OTel, Addr: cfg.EdgeAddr, StateFile: filepath.Join(cfg.DataDir, "edge-table.json"),
		CacheDir: filepath.Join(cfg.DataDir, "edge-cache"), SitesDir: filepath.Join(cfg.DataDir, "edge", "sites"),
		RawSpoolDir: filepath.Join(cfg.DataDir, "edge", "raw-spool"), RawBatchSink: cfg.RawParquetSink,
		FetchStatic: cfg.FetchStatic, ArtifactState: cfg.ArtifactState, Log: logger, NodeID: nodeID})
	r := &edgeRunner{port: e.Port()}
	// Never a database's external port, whether or not the edge got its port.
	docker.ReserveHostPorts(r.port)
	ln, err := listen(e)
	if err != nil {
		r.why = err.Error()
		// Only the operating system's answer can change: an address the edge refuses to use
		// (not loopback) stays refused until the agent is started with another one.
		var op *net.OpError
		if !errors.As(err, &op) {
			logger.Error("EDGE PROXY NOT RUNNING: protected hostnames answer 503 on this node until the agent restarts with a loopback --edge address",
				"addr", cfg.EdgeAddr, "err", err)
			return r
		}
		logger.Error("EDGE PROXY NOT RUNNING: protected hostnames answer 503 on this node until the edge address can be bound; retrying",
			"addr", cfg.EdgeAddr, "err", err)
	} else {
		r.srv = e
		routes.EdgeURL = e.URL()
	}
	ctx, r.stop = context.WithCancel(ctx)
	r.done = make(chan struct{})
	go func() {
		defer close(r.done)
		if ln == nil {
			if ln = r.listenAgain(ctx, e, listen, retry, logger); ln == nil {
				return
			}
		}
		logger.Info("edge: listener started")
		defer logger.Info("edge: listener stopped")
		if err := e.Serve(ctx, ln); err != nil {
			logger.Error("edge proxy stopped; protected and toolbar hostnames answer 502", "err", err)
		}
	}()
	return r
}

// listenAgain retries the bind until it succeeds or ctx ends (nil). Each failure replaces the
// reported reason, so a Heartbeat says why the edge is down now, not why it was at startup.
func (r *edgeRunner) listenAgain(ctx context.Context, e *edge.Server, listen func(*edge.Server) (net.Listener, error),
	retry edgeListenRetry, logger *slog.Logger) net.Listener {
	wait := retry.min
	for attempt := 2; ; attempt++ {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
		ln, err := listen(e)
		if err == nil {
			// Bound first, announced second, as at startup: requests Traefik sends before Serve
			// accepts wait in the kernel's queue.
			r.mu.Lock()
			r.srv, r.why = e, ""
			up := r.onUp
			r.mu.Unlock()
			if up != nil {
				up(e)
			}
			logger.Info("edge: address bound after retrying", "addr", e.URL(), "attempts", attempt)
			return ln
		}
		r.mu.Lock()
		changed := r.why != err.Error()
		r.why = err.Error()
		r.mu.Unlock()
		if changed {
			logger.Warn("edge proxy still not running; retrying", "err", err)
		}
		wait = min(wait*2, retry.max)
	}
}

// edgeStarted points route applies at an edge whose listener came up, at startup or after a
// retry. Under routeMu: a route document is applied against one edge state, never half of each.
func (d *dispatcher) edgeStarted(s *edge.Server) {
	d.routeMu.Lock()
	defer d.routeMu.Unlock()
	d.edge = s
	if d.routes != nil {
		d.routes.EdgeURL = s.URL()
	}
	if d.edgeIngestCfg != nil && s != nil {
		s.ConfigureEdgeIngest(*d.edgeIngestCfg)
	}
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

// backendOutages converts the edge's outages for the heartbeat; until_unix is 0 while ongoing.
func backendOutages(in []edge.BackendOutage) []*agentpb.EdgeBackendOutage {
	if len(in) == 0 {
		return nil
	}
	out := make([]*agentpb.EdgeBackendOutage, 0, len(in))
	for _, o := range in {
		m := &agentpb.EdgeBackendOutage{
			ServiceId: o.ServiceID, EnvironmentId: o.EnvironmentID, Host: o.Host,
			Backends: int32(o.Backends), SinceUnix: o.Since.Unix(),
			NoBackendResponses: o.NoBackendResponses, Reason: o.Reason,
		}
		if !o.Until.IsZero() {
			m.UntilUnix = o.Until.Unix()
		}
		out = append(out, m)
	}
	return out
}
