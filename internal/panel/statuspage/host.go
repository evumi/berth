package statuspage

import (
	"context"
	"errors"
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

const hostCacheTTL = 15 * time.Second

type customHostSnap struct {
	domains map[string]struct{} // nil means unknown/uninitialized
	pages   map[string]*store.StatusPage
	exp     int64
}

type hostLookupCache struct {
	snap atomic.Pointer[customHostSnap]
	mu   sync.Mutex
}

func (c *hostLookupCache) invalidate() {
	c.snap.Store(nil)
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
	now := m.now().UnixNano()
	if s := m.hostCache.snap.Load(); s != nil && now < s.exp {
		if _, ok := s.domains[host]; !ok {
			return nil, core.ErrNotFound
		}
		if p, ok := s.pages[host]; ok {
			return p, nil
		}
	}
	m.hostCache.mu.Lock()
	if s := m.hostCache.snap.Load(); s != nil && now < s.exp {
		_, hasDomain := s.domains[host]
		p := s.pages[host]
		m.hostCache.mu.Unlock()
		if !hasDomain {
			return nil, core.ErrNotFound
		}
		if p != nil {
			return p, nil
		}
		// Known custom domain not yet hydrated in pages map.
		p, err := m.cfg.Store.System().StatusPageByCustomDomain(ctx, host)
		if err != nil {
			return nil, err
		}
		m.hostCache.mu.Lock()
		if cur := m.hostCache.snap.Load(); cur != nil && m.now().UnixNano() < cur.exp {
			nextPages := make(map[string]*store.StatusPage, len(cur.pages)+1)
			for k, v := range cur.pages {
				nextPages[k] = v
			}
			nextPages[host] = p
			m.hostCache.snap.Store(&customHostSnap{domains: cur.domains, pages: nextPages, exp: cur.exp})
		}
		m.hostCache.mu.Unlock()
		return p, nil
	}
	ds, err := m.cfg.Store.System().StatusPageCustomDomains(ctx)
	if err != nil {
		m.hostCache.mu.Unlock()
		return m.cfg.Store.System().StatusPageByCustomDomain(ctx, host)
	}
	domSet := make(map[string]struct{}, len(ds))
	for _, d := range ds {
		domSet[strings.ToLower(strings.TrimSuffix(strings.TrimSpace(d), "."))] = struct{}{}
	}
	snap := &customHostSnap{
		domains: domSet,
		pages:   map[string]*store.StatusPage{},
		exp:     m.now().Add(hostCacheTTL).UnixNano(),
	}
	m.hostCache.snap.Store(snap)
	_, ok := domSet[host]
	m.hostCache.mu.Unlock()
	if !ok {
		return nil, core.ErrNotFound
	}
	p, err := m.cfg.Store.System().StatusPageByCustomDomain(ctx, host)
	if err != nil {
		return nil, err
	}
	m.hostCache.mu.Lock()
	if cur := m.hostCache.snap.Load(); cur == snap {
		nextPages := map[string]*store.StatusPage{host: p}
		m.hostCache.snap.Store(&customHostSnap{domains: cur.domains, pages: nextPages, exp: cur.exp})
	}
	m.hostCache.mu.Unlock()
	return p, nil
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
