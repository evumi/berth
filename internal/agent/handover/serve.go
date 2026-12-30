package handover

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// drainFor is how long a server that is told to stop goes on serving while its client
	// (Traefik) lets go of the kept-alive connections. The kernel resets a request written to a
	// connection in the moment it closes, and Traefik cannot send that one again.
	drainFor = 300 * time.Millisecond
	// shutdownFor bounds the requests still running after that.
	shutdownFor = 5 * time.Second
)

// Serve serves hs on ln until ctx ends, then drains and shuts down. It returns once the last
// request ended, nil unless serving failed.
func Serve(ctx context.Context, hs *http.Server, ln net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var draining atomic.Bool
	var open atomic.Int64
	next := hs.Handler
	hs.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Not on an upgrade: its answer has a Connection header of its own.
		if draining.Load() && r.ProtoMajor == 1 && !strings.EqualFold(r.Header.Get("Connection"), "upgrade") {
			w.Header().Set("Connection", "close")
		}
		next.ServeHTTP(w, r)
	})
	hs.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		draining.Store(true)
		for end := time.Now().Add(drainFor); open.Load() > 0 && time.Now().Before(end); {
			time.Sleep(5 * time.Millisecond)
		}
		sc, cancel := context.WithTimeout(context.Background(), shutdownFor)
		defer cancel()
		if err := hs.Shutdown(sc); err != nil {
			_ = hs.Close()
		}
	}()
	err := hs.Serve(ln)
	cancel()
	<-stopped
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
