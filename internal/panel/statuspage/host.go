package statuspage

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// hostCacheTTL is also how long another panel replica may keep a changed or removed custom
// domain: invalidation reaches only this process.
const hostCacheTTL = 5 * time.Second

type customHostSnap struct {
	domains map[string]struct{}
	pages   map[string]*store.StatusPage // filled as hosts are asked for
	exp     int64
}

type hostLookupCache struct {
	snap atomic.Pointer[customHostSnap]
	gen  atomic.Uint64 // counts invalidations
	mu   sync.Mutex
}

func (c *hostLookupCache) invalidate() {
	c.gen.Add(1)
	c.snap.Store(nil)
}

// store publishes s unless an invalidation since gen was read may have made it stale.
func (c *hostLookupCache) store(s *customHostSnap, gen uint64) {
	c.snap.Store(s)
	if c.gen.Load() != gen {
		c.snap.CompareAndSwap(s, nil)
	}
}

func isIPOrLocalhost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return true
	}
	return false
}

func (m *Manager) lookupCustomHost(ctx context.Context, host string) (*store.StatusPage, error) {
	c := &m.hostCache
	gen := c.gen.Load()
	s, err := m.customHosts(ctx)
	if err != nil {
		return m.cfg.Store.System().StatusPageByCustomDomain(ctx, host)
	}
	if _, ok := s.domains[host]; !ok {
		return nil, core.ErrNotFound
	}
	if p := s.pages[host]; p != nil {
		return p, nil
	}
	p, err := m.cfg.Store.System().StatusPageByCustomDomain(ctx, host)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur := c.snap.Load(); cur != nil && c.gen.Load() == gen {
		pages := maps.Clone(cur.pages)
		pages[host] = p
		c.store(&customHostSnap{domains: cur.domains, pages: pages, exp: cur.exp}, gen)
	}
	return p, nil
}

// customHosts returns the current snapshot, loading the domain list once it is due.
func (m *Manager) customHosts(ctx context.Context) (*customHostSnap, error) {
	c := &m.hostCache
	if s := c.snap.Load(); s != nil && m.now().UnixNano() < s.exp {
		return s, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := m.now()
	if s := c.snap.Load(); s != nil && now.UnixNano() < s.exp {
		return s, nil
	}
	gen := c.gen.Load()
	ds, err := m.cfg.Store.System().StatusPageCustomDomains(ctx)
	if err != nil {
		return nil, err
	}
	s := &customHostSnap{domains: make(map[string]struct{}, len(ds)), pages: map[string]*store.StatusPage{}, exp: now.Add(hostCacheTTL).UnixNano()}
	for _, d := range ds {
		s.domains[strings.ToLower(strings.TrimSuffix(strings.TrimSpace(d), "."))] = struct{}{}
	}
	c.store(s, gen)
	return s, nil
}

// HostHandler resolves custom_domain requests to the bound public status page and refuses
// every non-status path on that domain so the control plane is never exposed there.
func (m *Manager) HostHandler(next, apiHandler, webUI http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m == nil || m.cfg.Store == nil {
			next.ServeHTTP(w, r)
			return
		}
		// Always pass ACME HTTP-01 challenges through.
		if strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
			next.ServeHTTP(w, r)
			return
		}
		host := cleanHost(r.Host)
		if host == "" || isIPOrLocalhost(host) || m.isReservedHost(host) {
			next.ServeHTTP(w, r)
			return
		}
		p, err := m.lookupCustomHost(r.Context(), host)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				next.ServeHTTP(w, r)
				return
			}
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}

		// Custom status domains are strictly read-only.
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		pubPrefix := "/api/v1/public/status/" + p.Slug
		switch {
		case r.URL.Path == "/" || r.URL.Path == "":
			http.Redirect(w, r, "/status/"+p.Slug, http.StatusFound)
		case r.URL.Path == "/feed.atom":
			r2 := r.Clone(r.Context())
			r2.URL.Path = pubPrefix + "/feed.atom"
			r2.URL.RawPath = ""
			apiHandler.ServeHTTP(w, r2)
		case r.URL.Path == pubPrefix || r.URL.Path == pubPrefix+"/feed.atom":
			apiHandler.ServeHTTP(w, r)
		case r.URL.Path == "/status/"+p.Slug || strings.HasPrefix(r.URL.Path, "/assets/") || r.URL.Path == "/favicon.ico":
			webUI.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func cleanHost(host string) string {
	if strings.Contains(host, ":") {
		h, _, err := net.SplitHostPort(host)
		if err != nil {
			return ""
		}
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}
