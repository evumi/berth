package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/panel/agentsrv"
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
	next    http.Handler
}

func (h *healthz) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != healthzPath || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		if h.standby {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(standbyBody))
			return
		}
		h.next.ServeHTTP(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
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
	ln, err := net.Listen("tcp", c.httpAddr)
	if err != nil {
		return fmt.Errorf("http listen: %w", err)
	}
	hs := &http.Server{Handler: &healthz{standby: true}, ReadHeaderTimeout: 10 * time.Second}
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
	log.Info("berth-panel standby ready: taking no requests and no agents until restarted without --standby", "version", version, "http", c.httpAddr)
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

func (c relayCaps) Moe(nodeID string) bool { return c.reg.Capabilities(nodeID).Moe }
