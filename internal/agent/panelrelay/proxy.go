package panelrelay

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync/atomic"

	"github.com/evumi/berth/internal/errorpage"
)

// forwardedHeaders are Traefik's client-address headers. ReverseProxy strips the X-Forwarded-*
// family from a rewritten request, so they are copied back verbatim; the panel trusts them.
var forwardedHeaders = []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Port", "X-Real-Ip"}

func rewrite(pr *httputil.ProxyRequest) {
	pr.Out.Host = pr.In.Host
	for _, h := range forwardedHeaders {
		pr.Out.Header.Del(h)
		for _, v := range pr.In.Header.Values(h) {
			pr.Out.Header.Add(h, v)
		}
	}
}

func (r *Relay) handleError(w http.ResponseWriter, _ *http.Request, err error) {
	if errors.Is(err, errUnavailable) {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "panel unavailable, retry shortly", http.StatusServiceUnavailable)
		return
	}
	r.log.Warn("panel relay: request failed", "err", err)
	http.Error(w, "panel unreachable", http.StatusBadGateway)
}

// relayTransport sends a request to a healthy backend. A dial failure sent no byte, so the
// request is tried again: on the same backend while its consecutive failures stay under
// dialFailureThreshold, on the next one after that. Any other error is returned and never
// retried: the panel may already have received the request.
type relayTransport struct {
	r           *Relay
	base        http.RoundTripper // keep-alive pool for idempotent zero-body requests (GET/HEAD/OPTIONS)
	noKeepAlive http.RoundTripper // fresh-dial transport for non-idempotent / body-bearing requests
}

func (t *relayTransport) transportFor(req *http.Request) http.RoundTripper {
	if (req.Method == http.MethodGet || req.Method == http.MethodHead || req.Method == http.MethodOptions) &&
		(req.Body == nil || req.Body == http.NoBody) {
		return t.base
	}
	if t.noKeepAlive != nil {
		return t.noKeepAlive
	}
	return t.base
}

func (t *relayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var guard *bodyGuard
	if req.Body != nil && req.Body != http.NoBody {
		guard = &bodyGuard{ReadCloser: req.Body}
	}
	// Platform pages (Traefik's errors middleware for tenant 502/504s, unknown hosts) never wait:
	// held, a panel outage would stall every failing tenant request and fill the waiting slots
	// the panel's own requests need.
	wait := !strings.HasPrefix(req.URL.Path, errorpage.Prefix)
	waitCtx, cancel := context.WithTimeout(req.Context(), t.r.cfg.MaxWait)
	defer cancel()
	for {
		origin, err := t.r.pick(waitCtx, wait)
		if err != nil {
			if req.Context().Err() == nil && errors.Is(err, context.DeadlineExceeded) {
				err = errWaitTimeout
			}
			return nil, err
		}
		out := req.Clone(req.Context())
		scheme, host, _ := strings.Cut(origin, "://")
		out.URL.Scheme, out.URL.Host = scheme, host
		if guard != nil {
			out.Body = guard
		}
		resp, err := t.transportFor(req).RoundTrip(out)
		if err == nil {
			t.r.noteDialSuccess(origin)
			return resp, nil
		}
		if req.Context().Err() != nil {
			return nil, err
		}
		if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
			c.CloseIdleConnections()
		}
		if !isDialError(err) || (guard != nil && guard.read.Load()) {
			return nil, err
		}
		t.r.noteDialFailure(origin)
	}
}

// bodyGuard keeps the inbound body open for a retry. The transport closes the body it is given
// on every error; the inbound server closes the real one when the handler returns.
type bodyGuard struct {
	io.ReadCloser
	read atomic.Bool
}

func (b *bodyGuard) Read(p []byte) (int, error) {
	b.read.Store(true)
	return b.ReadCloser.Read(p)
}

func (b *bodyGuard) Close() error { return nil }

func isDialError(err error) bool {
	var oe *net.OpError
	return errors.As(err, &oe) && oe.Op == "dial"
}
