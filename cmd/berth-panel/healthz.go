package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/disaster"
	"github.com/evumi/berth/internal/panel/panelmove"
	"github.com/evumi/berth/internal/panel/updates"
)

// healthzPath is what agents' panel relays probe to pick a panel backend.
const healthzPath = "/api/v1/healthz"

// shutdownDrain is how long the panel answers healthz 503 before closing its HTTP server: long
// enough for every relay (probing each second) to stop sending it new requests, so a planned
// stop moves traffic to a standby, or holds it, instead of cutting requests off.
const shutdownDrain = 2 * time.Second

// standbyBody is every non-probe answer of a --standby panel (runStandby): the API's error
// shape, so clients show it as a message.
const standbyBody = `{"code":"standby","message":"this panel is a standby and takes no requests; promote it by restarting without --standby once the active panel is stopped"}` + "\n"

// healthz answers the relay probe ahead of every other handler: no redirects, wake pages or
// store reads, so a busy or misconfigured panel still reports the state that matters.
type healthz struct {
	draining atomic.Bool
	// standby never reports ready and answers every other request 503, so no relay, Traefik
	// health check or client ever gets a write into a panel that must not take one.
	standby bool
	// retired is a data directory whose panel moved away (disaster.Retired): as a standby, for
	// good. It answers instead of exiting so systemd's restart of the old unit changes nothing.
	retired bool
	// move serves a panel move's snapshots to the target (panelmove.Handler), ahead of the
	// redirects and of the standby and retired refusals: the retired old panel serves its
	// final snapshot and nothing else.
	move http.Handler
	next http.Handler
}

// retiredBody is every non-probe answer of a retired panel.
const retiredBody = `{"code":"retired","message":"this panel was retired: the control plane moved to another machine. Its data directory is kept and takes no requests"}` + "\n"

func (h *healthz) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.move != nil && strings.HasPrefix(r.URL.Path, panelmove.PathPrefix) {
		h.move.ServeHTTP(w, r)
		return
	}
	if r.URL.Path != healthzPath || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		if h.standby || h.retired {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/json")
			body := standbyBody
			if h.retired {
				body = retiredBody
			} else {
				w.Header().Set("Retry-After", "30")
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(body))
			return
		}
		h.next.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if h.retired {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("retired\n"))
		return
	}
	if h.standby {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("standby\n"))
		return
	}
	if h.draining.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("draining\n"))
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}

// runStandby is --standby: the restored panel on the machine a planned move goes to, started
// while the active panel still runs. It has opened its database (a bad restore fails here,
// not at promotion) and now binds --http to answer readiness "standby" and everything else
// 503. It binds no gRPC port (agents' dials move on to the active panel), joins no mesh and
// runs no orchestrator, certificate, cron, update or backup loop, so it cannot become a
// second SQLite writer. Promotion is a restart without the flag, after the active panel is
// stopped (docs/RECOVERY.md).
func runStandby(stopCtx context.Context, c config, log *slog.Logger, guard *updates.Guard) error {
	return runIdle(stopCtx, c, log, guard, &healthz{standby: true},
		"berth-panel standby ready: taking no requests and no agents until restarted without --standby")
}

// runRetired serves a data directory whose panel moved away: the same refusals as a standby,
// with no way to promote it. The directory stays as it was when the panel left.
func runRetired(stopCtx context.Context, c config, log *slog.Logger, guard *updates.Guard, r *disaster.Retirement) error {
	log.Error("this panel data directory was retired and takes no requests and no agents; the control plane moved to another machine",
		"data_dir", c.dataDir, "retired_at", r.At, "reason", r.Reason,
		"undo", "only if the new panel was never promoted: berth-panel retire --undo --data-dir "+c.dataDir)
	// Retired by a move: take the final snapshot of what the writing process left, and serve
	// it to the target. Nothing else of this directory is ever served again.
	go func() {
		moved, err := panelmove.FinalizeRetired(stopCtx, c.dataDir, version)
		switch {
		case err != nil:
			log.Error("panel move: the final snapshot could not be taken; restart this panel to retry", "err", err)
		case moved:
			log.Info("panel move: the final snapshot is ready for the target")
		}
	}()
	go serveMoveOnMesh(stopCtx, c.dataDir, c.httpAddr, panelmove.Handler(c.dataDir, nil), log)
	return runIdle(stopCtx, c, log, guard, &healthz{retired: true, move: panelmove.Handler(c.dataDir, nil)}, "berth-panel retired: taking no requests and no agents")
}

// runIdle binds --http for a panel that must not write and answers its refusals.
func runIdle(stopCtx context.Context, c config, log *slog.Logger, guard *updates.Guard, h *healthz, ready string) error {
	ln, err := net.Listen("tcp", c.httpAddr)
	if err != nil {
		return fmt.Errorf("http listen: %w", err)
	}
	hs := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() {
		if err := hs.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	if guard != nil && guard.Trial() {
		// The update trial asks whether the new binary serves; a standby serves its 503s.
		guard.Healthy()
	}
	log.Info(ready, "version", version, "http", c.httpAddr)
	select {
	case <-stopCtx.Done():
	case err := <-errc:
		return err
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return hs.Shutdown(shutdown)
}

// relayCaps tells routing which ingress agents serve the panel relay.
type relayCaps struct{ reg *agentsrv.Registry }

func (c relayCaps) PanelRelay(nodeID string) bool { return c.reg.Capabilities(nodeID).PanelRelay }
func (c relayCaps) SupportsContainerFiles(nodeID string) bool {
	return c.reg.Capabilities(nodeID).ContainerFiles
}

func (c relayCaps) WAF(nodeID string) bool { return c.reg.Capabilities(nodeID).WAF }
func (c relayCaps) WAFRules(nodeID string) bool {
	return c.reg.Capabilities(nodeID).WAFRules
}

func (c relayCaps) WAFAPIRoutes(nodeID string) bool {
	return c.reg.Capabilities(nodeID).WAFAPIRoutes
}

func (c relayCaps) WAFRateLimit(nodeID string) bool {
	return c.reg.Capabilities(nodeID).WAFRateLimit
}

func (c relayCaps) EdgeStorage(nodeID string) bool   { return c.reg.Capabilities(nodeID).EdgeStorage }
func (c relayCaps) StaticWaiting(nodeID string) bool { return c.reg.Capabilities(nodeID).StaticWaiting }
func (c relayCaps) StaticEdge(nodeID string) bool    { return c.reg.Capabilities(nodeID).StaticEdge }

func (c relayCaps) Moe(nodeID string) bool { return c.reg.Capabilities(nodeID).Moe }

// watchRetirement calls retired once the data directory is marked retired while the panel runs
// ("backup --final", "retire"): the panel stops writing and its restart comes back retired.
func watchRetirement(ctx context.Context, dataDir string, every time.Duration, retired func(*disaster.Retirement)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if r, _ := disaster.Retired(dataDir); r != nil {
				retired(r)
				return
			}
		}
	}
}
