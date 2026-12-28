// Package storageproxy serves anonymous object downloads on public bucket domains.
package storageproxy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	bucketCacheTTL      = 5 * time.Second
	bucketCacheMaxStale = 10 * time.Second
	routeCacheTTL       = 3 * time.Second
	routeCacheMaxSize   = 4096
)

type Config struct {
	Store store.Store
	Next  http.Handler
	// PanelHosts optionally returns hostnames reserved for the panel itself so panel API/UI
	// requests skip bucket lookup immediately.
	PanelHosts func() []string
	// BucketPublic must check the project's current storage configuration, including
	// whether storage and the bucket's environment are still enabled.
	BucketPublic func(context.Context, string, string, string) (bool, error)
}

type bucketSnapshot struct {
	hosts      map[string]core.Domain
	duplicates map[string]bool
	at         time.Time
	ver        uint64
}

type cachedRoute struct {
	backendAddr string
	bucket      string
	domainID    string
	ver         uint64
	validUntil  time.Time
}

type routeTable struct {
	ver    uint64
	routes map[string]cachedRoute
}

type proxyTarget struct {
	address string
	bucket  string
}

type proxyTargetKey struct{}

type proxyBufPool struct {
	p sync.Pool
}

func (b *proxyBufPool) Get() []byte {
	if v := b.p.Get(); v != nil {
		return *v.(*[]byte)
	}
	buf := make([]byte, 32<<10)
	return buf
}

func (b *proxyBufPool) Put(buf []byte) {
	if cap(buf) == 32<<10 {
		s := buf[:32<<10]
		b.p.Put(&s)
	}
}

type Handler struct {
	cfg       Config
	transport *http.Transport
	proxy     *httputil.ReverseProxy
	now       func() time.Time

	cache      atomic.Pointer[bucketSnapshot]
	routes     atomic.Pointer[routeTable]
	routeMu    sync.Mutex
	version    atomic.Uint64
	refreshing atomic.Bool
	coldMu     sync.Mutex
}

func New(cfg Config) *Handler {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			// Targets come exclusively from validated node records. Never resolve DNS
			// or honor an environment proxy when connecting to the storage service.
			ap, err := netip.ParseAddrPort(address)
			if err != nil || ap.Port() == 0 {
				return nil, errors.New("invalid storage address")
			}
			return dialer.DialContext(ctx, network, ap.String())
		},
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
	}
	rp := &httputil.ReverseProxy{
		Transport:  tr,
		BufferPool: &proxyBufPool{},
		Rewrite: func(p *httputil.ProxyRequest) {
			target := p.In.Context().Value(proxyTargetKey{}).(proxyTarget)
			p.Out.URL = &url.URL{
				Scheme:   "http",
				Host:     target.address,
				Path:     "/" + target.bucket + p.In.URL.Path,
				RawPath:  "/" + target.bucket + p.In.URL.EscapedPath(),
				RawQuery: p.In.URL.RawQuery,
			}
			p.Out.Host = target.address
			// An allowlist also removes backend-specific replication/proxy credentials
			// and browser cookies, not just AWS Authorization headers.
			p.Out.Header = make(http.Header, len(requestHeaders))
			for _, name := range requestHeaders {
				if values := p.In.Header.Values(name); len(values) != 0 {
					p.Out.Header[name] = append([]string(nil), values...)
				}
			}
			p.Out.Body = nil
			p.Out.ContentLength = 0
			p.Out.TransferEncoding = nil
			p.Out.Trailer = nil
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Set-Cookie")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "Storage unavailable", http.StatusServiceUnavailable)
		},
	}
	return &Handler{cfg: cfg, transport: tr, proxy: rp}
}

func (h *Handler) next(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Next == nil {
		http.NotFound(w, r)
		return
	}
	h.cfg.Next.ServeHTTP(w, r)
}

// Invalidate marks the cached bucket-domain and route tables stale so the next lookup refreshes them.
func (h *Handler) Invalidate() {
	h.version.Add(1)
	h.routes.Store(nil)
}

func (h *Handler) isPanelHost(host string) bool {
	if h.cfg.PanelHosts == nil || host == "" {
		return false
	}
	for _, ph := range h.cfg.PanelHosts() {
		if hostname(ph) == host {
			return true
		}
	}
	return false
}

func (h *Handler) currentTime() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

func (h *Handler) loadSnapshot(ctx context.Context, ver uint64) (*bucketSnapshot, error) {
	domains, err := h.cfg.Store.System().AllDomains(ctx)
	if err != nil {
		return nil, err
	}
	var hosts map[string]core.Domain
	var duplicates map[string]bool
	for i := range domains {
		d := &domains[i]
		if d.StorageBucket == "" {
			continue
		}
		hn := hostname(d.Hostname)
		if hn == "" {
			continue
		}
		if hosts == nil {
			hosts = map[string]core.Domain{}
		}
		if _, exists := hosts[hn]; exists {
			if duplicates == nil {
				duplicates = map[string]bool{}
			}
			duplicates[hn] = true
			continue
		}
		hosts[hn] = *d
	}
	return &bucketSnapshot{hosts: hosts, duplicates: duplicates, at: h.currentTime(), ver: ver}, nil
}

func (h *Handler) lookupBucket(ctx context.Context, host string) (*core.Domain, bool, error) {
	if host == "" {
		return nil, false, nil
	}
	ver := h.version.Load()
	now := h.currentTime()
	snap := h.cache.Load()
	if snap == nil || snap.ver != ver || now.Sub(snap.at) > bucketCacheMaxStale {
		// Synchronous serialized reload on cold start, explicit invalidation, or past hard max-stale.
		// Fail closed on DB error rather than serving an invalidated or arbitrarily stale snapshot.
		h.coldMu.Lock()
		ver = h.version.Load()
		now = h.currentTime()
		snap = h.cache.Load()
		if snap == nil || snap.ver != ver || now.Sub(snap.at) > bucketCacheMaxStale {
			next, err := h.loadSnapshot(ctx, ver)
			if err != nil {
				h.coldMu.Unlock()
				return nil, false, err
			}
			h.cache.Store(next)
			snap = next
		}
		h.coldMu.Unlock()
	} else if now.Sub(snap.at) > bucketCacheTTL {
		// Stale-while-revalidate inside (TTL, MaxStale]: serve readers lock-free while one goroutine refreshes.
		if h.refreshing.CompareAndSwap(false, true) {
			go func() {
				defer h.refreshing.Store(false)
				rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				h.coldMu.Lock()
				defer h.coldMu.Unlock()
				ver := h.version.Load()
				if cur := h.cache.Load(); cur != nil && cur.ver == ver && h.currentTime().Sub(cur.at) <= bucketCacheTTL {
					return
				}
				if next, err := h.loadSnapshot(rctx, ver); err == nil {
					h.cache.Store(next)
				}
			}()
		}
	}
	if snap.duplicates[host] {
		return nil, true, nil
	}
	if d, ok := snap.hosts[host]; ok {
		return &d, false, nil
	}
	return nil, false, nil
}

func (h *Handler) resolveRoute(ctx context.Context, host string, d core.Domain) (string, int) {
	ver := h.version.Load()
	now := h.currentTime()
	if rt := h.routes.Load(); rt != nil && rt.ver == ver {
		if entry, ok := rt.routes[host]; ok &&
			entry.ver == ver &&
			entry.domainID == d.ID &&
			entry.bucket == d.StorageBucket &&
			now.Before(entry.validUntil) {
			return entry.backendAddr, 0
		}
	}
	address, status := h.backend(ctx, d)
	if status != 0 || address == "" {
		return address, status
	}
	// Cache only positive, org-verified resolutions for a short TTL (3s).
	h.routeMu.Lock()
	curVer := h.version.Load()
	if curVer == ver {
		cur := h.routes.Load()
		nextMap := make(map[string]cachedRoute, 8)
		if cur != nil && cur.ver == ver {
			if len(cur.routes) < routeCacheMaxSize {
				for k, v := range cur.routes {
					if now.Before(v.validUntil) {
						nextMap[k] = v
					}
				}
			}
		}
		nextMap[host] = cachedRoute{
			backendAddr: address,
			bucket:      d.StorageBucket,
			domainID:    d.ID,
			ver:         ver,
			validUntil:  now.Add(routeCacheTTL),
		}
		h.routes.Store(&routeTable{ver: ver, routes: nextMap})
	}
	h.routeMu.Unlock()
	return address, 0
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
		h.next(w, r)
		return
	}
	if h.cfg.Store == nil {
		http.Error(w, "Storage unavailable", http.StatusServiceUnavailable)
		return
	}
	reqHost := hostname(r.Host)
	if h.isPanelHost(reqHost) {
		h.next(w, r)
		return
	}
	domain, dup, err := h.lookupBucket(r.Context(), reqHost)
	if err != nil || dup {
		http.Error(w, "Storage unavailable", http.StatusInternalServerError)
		return
	}
	if domain == nil {
		h.next(w, r)
		return
	}
	verdict := checkRequest(r)
	if verdict == requestRejected || !validBucket(domain.StorageBucket) {
		http.NotFound(w, r)
		return
	}
	address, status := h.resolveRoute(r.Context(), reqHost, *domain)
	if status != 0 {
		http.Error(w, http.StatusText(status), status)
		return
	}
	if verdict == requestOverride {
		// VaultS3 5.0.11+ answers anonymous requests with response-* parameters 400, and
		// dropping them would serve the object with another Content-Type or Content-Disposition
		// than the link asked for (a text/plain override that keeps HTML from rendering, say).
		http.Error(w, "response-* query parameters are not supported on a public bucket domain", http.StatusBadRequest)
		return
	}
	ctx := context.WithValue(r.Context(), proxyTargetKey{}, proxyTarget{
		address: address,
		bucket:  domain.StorageBucket,
	})
	h.proxy.ServeHTTP(w, r.WithContext(ctx))
}

func (h *Handler) backend(ctx context.Context, d core.Domain) (string, int) {
	if d.OrgID == "" || d.ServiceID == "" || d.EnvironmentID == "" || h.cfg.BucketPublic == nil {
		return "", http.StatusNotFound
	}
	os := h.cfg.Store.Org(d.OrgID)
	s, err := os.Service(ctx, d.ServiceID)
	if err != nil {
		return "", lookupStatus(err)
	}
	if s == nil || s.OrgID != d.OrgID || s.ID != d.ServiceID || s.Deleting {
		return "", http.StatusNotFound
	}
	e, err := os.Environment(ctx, d.EnvironmentID)
	if err != nil {
		return "", lookupStatus(err)
	}
	if e == nil || e.OrgID != d.OrgID || e.ID != d.EnvironmentID || e.ProjectID != s.ProjectID || e.Status.RemovesData() {
		return "", http.StatusNotFound
	}
	p, err := os.Project(ctx, s.ProjectID)
	if err != nil {
		return "", lookupStatus(err)
	}
	if p == nil || p.OrgID != d.OrgID || p.ID != s.ProjectID || p.Deleting {
		return "", http.StatusNotFound
	}
	public, err := h.cfg.BucketPublic(ctx, d.OrgID, p.ID, d.StorageBucket)
	if err != nil {
		return "", lookupStatus(err)
	}
	if !public {
		return "", http.StatusNotFound
	}
	instances, err := os.ServiceInstances(ctx, s.ID, e.ID)
	if err != nil {
		return "", lookupStatus(err)
	}
	for _, i := range instances {
		if i.OrgID != d.OrgID || i.ServiceID != s.ID || i.EnvironmentID != e.ID || i.State != core.InstanceHealthy || i.Weight <= 0 {
			continue
		}
		n, err := h.cfg.Store.System().Node(ctx, i.NodeID)
		if err != nil || n == nil || n.ID != i.NodeID || n.Status != core.NodeOnline {
			continue
		}
		ap, err := netip.ParseAddrPort(i.BackendAddr)
		if err != nil || ap.Port() == 0 || ap.Addr().Zone() != "" {
			continue
		}
		ip, err := netip.ParseAddr(n.BackendIP)
		if err != nil || !ip.IsValid() || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.Unmap() != ap.Addr().Unmap() {
			continue
		}
		return ap.String(), 0
	}
	return "", http.StatusServiceUnavailable
}

func lookupStatus(err error) int {
	if errors.Is(err, core.ErrNotFound) {
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

func hostname(host string) string {
	if strings.Contains(host, ":") {
		var err error
		host, _, err = net.SplitHostPort(host)
		if err != nil {
			return ""
		}
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

func validBucket(bucket string) bool {
	if len(bucket) < 3 || len(bucket) > 63 || bucket[0] == '.' || bucket[len(bucket)-1] == '.' || strings.Contains(bucket, "..") {
		return false
	}
	for _, c := range bucket {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

type requestVerdict int

const (
	requestRejected requestVerdict = iota
	requestAllowed
	// requestOverride is an otherwise valid request carrying a response-* parameter.
	requestOverride
)

func checkRequest(r *http.Request) requestVerdict {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		return requestRejected
	}
	if r.Method == http.MethodOptions {
		method := r.Header.Get("Access-Control-Request-Method")
		if method != "" && method != http.MethodGet && method != http.MethodHead {
			return requestRejected
		}
	}
	if r.URL.Opaque != "" || r.URL.User != nil || !strings.HasPrefix(r.URL.Path, "/") || strings.Trim(r.URL.Path, "/") == "" {
		return requestRejected
	}
	// Reject ambiguous escapes rather than letting net/url silently replace RawPath.
	if r.URL.RawPath != "" {
		decoded, err := url.PathUnescape(r.URL.RawPath)
		if err != nil || decoded != r.URL.Path || r.URL.EscapedPath() != r.URL.RawPath {
			return requestRejected
		}
	}
	for component := range strings.SplitSeq(r.URL.Path, "/") {
		if component == "." || component == ".." || strings.ContainsAny(component, "\\\x00") {
			return requestRejected
		}
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return requestRejected
	}
	verdict := requestAllowed
	for key := range query {
		switch key {
		case "response-content-type", "response-content-language", "response-expires", "response-cache-control", "response-content-disposition", "response-content-encoding":
			verdict = requestOverride
		default:
			return requestRejected
		}
	}
	return verdict
}

var requestHeaders = []string{
	"Accept", "Accept-Encoding", "User-Agent", "Origin", "Range", "If-Range",
	"If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since",
	"Access-Control-Request-Method", "Access-Control-Request-Headers",
}
