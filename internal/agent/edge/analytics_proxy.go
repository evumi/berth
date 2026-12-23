package edge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/panel/outbound"
)

// The analytics script and its beacons are served first-party, under the page's own origin:
// a page CSP of 'self' (with nonces or a host allowlist for its own scripts) then admits them
// without the site listing the analytics provider.
const (
	analyticsScriptPath = "/_berth/a/script.js"
	analyticsEventPath  = "/_berth/a/event"
	// Generated pages share the first-party proxy with ordinary HTML.
	artifactAnalyticsScriptPath = "/_berth/a.js"
	artifactAnalyticsEventPath  = "/_berth/a/e"

	analyticsScriptTTL  = time.Hour
	analyticsRetryAfter = time.Minute // after a failed script fetch
	maxAnalyticsScript  = 1 << 20
	maxAnalyticsEvent   = 64 << 10
	maxAnalyticsEvents  = 64 // beacons forwarded at once, edge-wide
	// maxAnalyticsEventsPerHost is one hostname's share of them: a site whose beacons are slow
	// to forward, or flooded, leaves three quarters of the slots to the other sites.
	maxAnalyticsEventsPerHost = 16
	analyticsUpstreamTTL      = 10 * time.Second
)

// analyticsUpstream fetches the provider's script (cached per URL) and forwards beacons.
type analyticsUpstream struct {
	client *http.Client
	now    func() time.Time

	// Beacons being forwarded: at most maxAnalyticsEvents in all and maxAnalyticsEventsPerHost
	// per hostname. Guarded by emu.
	emu        sync.Mutex
	forwarding int
	perHost    map[string]int
	// Beacons refused for the hostname's limit and for the edge-wide one.
	refusedHost, refusedEdge atomic.Uint64
	warned                   atomic.Int64 // unix time of the last "busy" log line

	mu      sync.Mutex
	scripts map[string]*scriptEntry
}

// scriptEntry is one provider script. Fields are guarded by analyticsUpstream.mu.
type scriptEntry struct {
	body     []byte // nil until a fetch succeeded
	ctype    string
	next     time.Time // when to fetch again
	err      error     // of the last fetch, while there is no body
	fetching bool
	done     chan struct{} // closed when the running fetch ends
}

// newAnalyticsUpstream builds the provider client. Without a transport it refuses internal
// addresses after DNS (redirects included): the URLs come from the panel, but the fetched
// bytes are served publicly from the tenant's origin.
func newAnalyticsUpstream(now func() time.Time, tr http.RoundTripper) *analyticsUpstream {
	if tr == nil {
		dialer := &net.Dialer{Timeout: 5 * time.Second, Control: outbound.DenyPrivate}
		tr = &http.Transport{
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: 5 * time.Second,
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     90 * time.Second,
		}
	}
	return &analyticsUpstream{
		client:  &http.Client{Transport: tr, Timeout: analyticsUpstreamTTL},
		now:     now,
		perHost: map[string]int{},
		scripts: map[string]*scriptEntry{},
	}
}

// script returns the script at u. A cached copy is returned at once, even when it is due for a
// refresh (which then runs in the background); only the first request for a URL waits for the
// provider. A failed fetch is retried after analyticsRetryAfter, not on every request.
func (a *analyticsUpstream) script(ctx context.Context, u string) (body []byte, ctype string, err error) {
	a.mu.Lock()
	e := a.scripts[u]
	if e == nil {
		e = &scriptEntry{}
		a.scripts[u] = e
	}
	due := !a.now().Before(e.next)
	if due && !e.fetching {
		e.fetching, e.done = true, make(chan struct{})
		go a.refresh(u, e)
	}
	if e.body != nil || !e.fetching {
		body, ctype, err = e.body, e.ctype, e.err
		a.mu.Unlock()
		return body, ctype, err
	}
	done := e.done
	a.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return e.body, e.ctype, e.err
}

func (a *analyticsUpstream) refresh(u string, e *scriptEntry) {
	ctx, cancel := context.WithTimeout(context.Background(), analyticsUpstreamTTL)
	defer cancel()
	body, ctype, err := a.fetchScript(ctx, u)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err == nil {
		e.body, e.ctype, e.err = body, ctype, nil
		e.next = a.now().Add(analyticsScriptTTL)
	} else {
		if e.body == nil {
			e.err = err
		}
		e.next = a.now().Add(analyticsRetryAfter)
	}
	e.fetching = false
	close(e.done)
}

func (a *analyticsUpstream) fetchScript(ctx context.Context, u string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("analytics script: %s", resp.Status)
	}
	body, err := outbound.ReadLimited(resp.Body, maxAnalyticsScript)
	if err != nil {
		return nil, "", fmt.Errorf("analytics script: %w", err)
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/javascript"
	}
	return body, ct, nil
}

// admit takes a forwarding slot for host, or says which limit refused it ("host", "edge").
// Nothing waits: a beacon is refused at once, so a slow provider never holds visitors'
// connections beyond the slots it already has. The caller runs release exactly once.
func (a *analyticsUpstream) admit(host string) (release func(), limit string) {
	a.emu.Lock()
	defer a.emu.Unlock()
	if a.perHost[host] >= maxAnalyticsEventsPerHost {
		a.refusedHost.Add(1)
		return nil, "host"
	}
	if a.forwarding >= maxAnalyticsEvents {
		a.refusedEdge.Add(1)
		return nil, "edge"
	}
	a.forwarding++
	a.perHost[host]++
	return func() {
		a.emu.Lock()
		defer a.emu.Unlock()
		a.forwarding--
		if a.perHost[host]--; a.perHost[host] <= 0 {
			delete(a.perHost, host) // hostnames that left the table do not accumulate
		}
	}, ""
}

// AnalyticsRefused counts the beacons refused because their hostname (Host) or the whole edge
// (Edge) was already forwarding as many as it may. Totals since the process started.
type AnalyticsRefused struct{ Host, Edge uint64 }

// AnalyticsEventsRefused returns the refused-beacon counters (also on /_berth/metrics).
func (s *Server) AnalyticsEventsRefused() AnalyticsRefused {
	return AnalyticsRefused{Host: s.analyticsUp.refusedHost.Load(), Edge: s.analyticsUp.refusedEdge.Load()}
}

// retain drops the scripts of URLs no host uses any more.
func (a *analyticsUpstream) retain(urls map[string]bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for u := range a.scripts {
		if !urls[u] {
			delete(a.scripts, u)
		}
	}
}

// serveAnalytics answers the first-party script and event paths of a host with analytics.
func (s *Server) serveAnalytics(w http.ResponseWriter, r *http.Request, e *hostEntry) {
	if e.analytics == nil {
		http.NotFound(w, r)
		return
	}
	switch r.URL.Path {
	case analyticsScriptPath, artifactAnalyticsScriptPath:
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, ctype, err := s.analyticsUp.script(r.Context(), e.analytics.ScriptURL)
		if err != nil {
			s.log.Warn("edge: analytics script unavailable", "host", hostKey(r), "err", err)
			http.Error(w, "analytics script unavailable", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	case analyticsEventPath, artifactAnalyticsEventPath:
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		// Receive the bounded body before taking a shared forwarding slot so slow clients on
		// one tenant cannot tie up slots needed by other sites on the node.
		body, err := receiveBody(w, r, maxAnalyticsEvent)
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if len(body) > maxAnalyticsEvent {
			http.Error(w, "event too large", http.StatusRequestEntityTooLarge)
			return
		}
		// The routing key (no port, no trailing dot, lower case): "example.com." is the same
		// site as "example.com" and shares its slots.
		release, limit := s.analyticsUp.admit(hostOnly(r.Host))
		if release == nil {
			// At most one line a minute: this path is the one a flood takes.
			if now, last := time.Now().Unix(), s.analyticsUp.warned.Load(); now-last >= 60 && s.analyticsUp.warned.CompareAndSwap(last, now) {
				s.log.Warn("edge: analytics events refused, forwarding is at its limit", "host", hostKey(r), "limit", limit)
			}
			http.Error(w, "analytics busy", http.StatusServiceUnavailable)
			return
		}
		defer release()
		s.forwardEvent(w, r, e, body)
	}
}

// forwardEvent posts the beacon to the provider with the visitor's address and user agent
// (the provider derives unique visitors and countries from them). Cookies stay here. The
// upstream call outlives the visitor's connection: beacons are often sent while a page unloads.
func (s *Server) forwardEvent(w http.ResponseWriter, r *http.Request, e *hostEntry, body []byte) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), analyticsUpstreamTTL)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.analytics.DataAPI, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "analytics unavailable", http.StatusBadGateway)
		return
	}
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "text/plain"
	}
	req.Header.Set("Content-Type", ct)
	if ua := r.Header.Get("User-Agent"); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if ip, _, ok := s.clientIP(r, e); ok {
		// X-Plausible-IP wins over CF-Connecting-IP at the provider: behind Cloudflare that header
		// names this edge, so every visitor would be one data-center address.
		req.Header.Set("X-Plausible-IP", ip.String())
		req.Header.Set("X-Forwarded-For", ip.String())
	}
	resp, err := s.analyticsUp.client.Do(req)
	if err != nil {
		s.log.Warn("edge: analytics event not forwarded", "host", hostKey(r), "err", err)
		http.Error(w, "analytics unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	// A dropped event is still a 202; the header is the only sign of it in the browser.
	for _, h := range []string{"Content-Type", "X-Plausible-Dropped"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 4<<10))
}
