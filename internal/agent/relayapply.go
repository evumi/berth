package agent

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/panelrelay"
	"github.com/evumi/berth/internal/agent/traefik"
	"github.com/evumi/berth/internal/agentpb"
)

// PanelRelayApplier installs the backend list before its Traefik document is written.
type PanelRelayApplier interface {
	Apply(*agentpb.PanelRelay) error
}

type relayRunner struct {
	srv     *panelrelay.Relay
	stopped atomic.Bool
	stop    context.CancelFunc
	done    chan struct{}
}

func (r *relayRunner) available() bool {
	return r != nil && r.srv != nil && !r.stopped.Load()
}

func (r *relayRunner) close() {
	if r != nil && r.stop != nil {
		r.stop()
		<-r.done
	}
}

func (r *edgeRunner) flushAndStopRawIngest() {
	if r == nil {
		return
	}
	if srv := r.server(); srv != nil {
		fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.FlushRawEvents(fctx)
		cancel()
		srv.StopRawIngest()
	}
}

func (r *edgeRunner) close() {
	if r != nil && r.stop != nil {
		r.stop()
		<-r.done
		r.flushAndStopRawIngest()
	}
}

// startRelay restores its backend list before accepting inherited or new connections.
func startRelay(ctx context.Context, cfg Config, ingress bool, routes *traefik.Writer) *relayRunner {
	if !ingress || cfg.PanelRelayAddr == "" {
		return nil
	}
	r := &relayRunner{}
	_, port, err := net.SplitHostPort(cfg.PanelRelayAddr)
	if err == nil {
		if n, err := strconv.Atoi(port); err == nil && n > 0 && n <= 65535 {
			docker.ReserveHostPorts(n)
		}
	}
	s := panelrelay.New(panelrelay.Config{
		Addr:      cfg.PanelRelayAddr,
		StateFile: filepath.Join(cfg.DataDir, "panel-relay.json"),
		Log:       cfg.Logger.With("component", "panel-relay"),
	})
	ln, err := s.Listen()
	if err != nil {
		cfg.Logger.Error("panel relay not running", "addr", cfg.PanelRelayAddr, "err", err)
		return r
	}
	r.srv = s
	routes.PanelRelayURL = s.URL()
	ctx, r.stop = context.WithCancel(ctx)
	r.done = make(chan struct{})
	go func() {
		defer close(r.done)
		defer r.stopped.Store(true)
		if err := s.Serve(ctx, ln); err != nil {
			cfg.Logger.Error("panel relay stopped", "err", err)
		}
	}()
	return r
}

func (d *dispatcher) applyRelay(req *agentpb.ApplyRoutes) error {
	if d.routes == nil || d.routes.Stale(req.GetVersion()) || req.GetPanelRelay() == nil {
		return nil
	}
	if d.relay == nil {
		// The Traefik writer fails relay tokens closed and returns a warning.
		return nil
	}
	if err := d.relay.Apply(req.GetPanelRelay()); err != nil {
		return fmt.Errorf("panel relay: %w", err)
	}
	return nil
}
