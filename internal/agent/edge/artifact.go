package edge

import (
	"context"
	"encoding/json"
	"errors"
	"hash/maphash"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/gatetoken"
)

type artifactProxy struct {
	prefix           string
	strip, protected bool
	pool             *pool
}

func (sh *staticHost) compileProxies(h *agentpb.EdgeHost) error {
	if sh.waiting {
		return nil
	}
	routes := h.GetStatic().GetProxyRoutes()
	if len(routes) > 10 {
		return errors.New("too many artifact proxy routes")
	}
	seen := map[string]bool{}
	for _, route := range routes {
		prefix := route.GetPrefix()
		if !core.ValidStaticProxyPrefix(prefix) || seen[prefix] || route.GetServiceId() == h.GetServiceId() || !validBundleIDRe.MatchString(route.GetServiceId()) {
			return errors.New("invalid artifact proxy route")
		}
		seen[prefix] = true
		var backends []*backend
		for _, target := range route.GetBackends() {
			// Only the panel can supply numeric instance addresses. Never
			// resolve a domain or derive an upstream from the HTTP request.
			raw, ok := strings.CutPrefix(target.GetUrl(), "http://")
			addr, err := netip.ParseAddrPort(raw)
			ip := addr.Addr().Unmap()
			if !ok || err != nil || addr.Port() == 0 || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() {
				return errors.New("invalid artifact backend")
			}
			backends = append(backends, &backend{addr: addr.String(), weight: max(1, int(target.GetWeight())), node: target.GetNodeId(), region: target.GetRegion()})
		}
		sh.proxies = append(sh.proxies, artifactProxy{prefix: prefix, strip: route.GetStripPrefix(), protected: route.GetProtected(), pool: newPool(backends, "")})
	}
	// A more specific binding always wins, including an unavailable one.
	slices.SortFunc(sh.proxies, func(a, b artifactProxy) int { return len(b.prefix) - len(a.prefix) })
	return nil
}

func (s *Server) proxyArtifact(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, v *visitor, rid string) bool {
	for _, route := range e.static.proxies {
		if !strings.HasPrefix(r.URL.Path, route.prefix) {
			continue
		}
		if route.protected && !isGateMember(v) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return true
		}
		clean, ok := normalizeRequestPath(r.URL.Path)
		if !ok || clean != r.URL.Path || r.Method == http.MethodConnect {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return true
		}
		if route.strip {
			r = r.Clone(r.Context())
			r.URL.Path, r.URL.RawPath = clean[len(route.prefix)-1:], ""
		}
		// Keep the source host's gate/WAF and normal proxy header hygiene,
		// but never cache an API response or inject scripts into it.
		dst := *e
		dst.pool, dst.static, dst.cache = route.pool, nil, false
		dst.toolbar, dst.analytics = nil, nil
		s.proxy(w, r, t, &dst, v, rid)
		return true
	}
	return false
}

func isGateMember(v *visitor) bool {
	return v != nil && v.claims != nil && v.claims.Type == gatetoken.TypeGate
}

const (
	statePath            = "/_berth/state/"
	stateMaxValue        = 64 << 10
	stateReadsPerMinute  = 60
	stateWritesPerMinute = 20
)

func (s *Server) serveArtifactState(w http.ResponseWriter, r *http.Request, e *hostEntry, v *visitor, rid string) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
	maxRequests := stateReadsPerMinute
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut, http.MethodDelete:
		maxRequests = stateWritesPerMinute
		if !e.cfg.GetStatic().GetStatePublicWrite() && !isGateMember(v) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if (r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "") && !sameOrigin(r, isHTTPS(r)) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
	default:
		h.Set("Allow", "GET, PUT, DELETE")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, statePath)
	if !core.ValidArtifactStateKey(key) {
		http.Error(w, "Invalid state key", http.StatusBadRequest)
		return
	}
	ip, _, ok := s.clientIP(r, e)
	if !ok {
		ip, ok = remoteAddr(r)
	}
	if !ok || s.cfg.ArtifactState == nil || e.cfg.GetServiceId() == "" || e.cfg.GetEnvId() == "" || e.cfg.GetOrgId() == "" {
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}
	// Count across hostname aliases, key names and deployment changes.
	bucket := int(maphash.String(s.stateRate.seed, e.cfg.GetServiceId()))
	if limited, retry := s.stateRate.hit("", bucket, maxRequests, 60, ip); limited {
		h.Set("Retry-After", strconv.Itoa(retry))
		http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
		return
	}
	req := &agentpb.ArtifactStateRequest{
		OrgId: e.cfg.GetOrgId(), ServiceId: e.cfg.GetServiceId(), EnvId: e.cfg.GetEnvId(),
		Host: hostOnly(r.Host), Method: r.Method, Key: key, Member: isGateMember(v),
	}
	if r.Method == http.MethodPut {
		data, err := io.ReadAll(io.LimitReader(r.Body, stateMaxValue+1))
		if len(data) > stateMaxValue {
			http.Error(w, "Value too large", http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil || !utf8.Valid(data) || !json.Valid(data) {
			http.Error(w, "Expected JSON", http.StatusBadRequest)
			return
		}
		req.Value = data
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	result, err := s.cfg.ArtifactState(ctx, req)
	status := int(result.GetStatus())
	if err != nil || status < 200 || status >= 600 || (status >= 300 && status < 400) {
		status = http.StatusServiceUnavailable
	}
	if status >= 400 {
		http.Error(w, http.StatusText(status), status)
		return
	}
	value := result.GetValue()
	if len(value) > stateMaxValue || ((len(value) > 0 || r.Method == http.MethodGet) && (!utf8.Valid(value) || !json.Valid(value))) {
		http.Error(w, "Invalid stored JSON", http.StatusBadGateway)
		return
	}
	h.Set("Content-Type", "application/json; charset=utf-8")
	if !s.inspectStaticWAFResponse(w, r, e, rid, status, h) {
		return
	}
	w.WriteHeader(status)
	if len(value) != 0 && status != http.StatusNoContent {
		_, _ = w.Write(value)
	}
}
