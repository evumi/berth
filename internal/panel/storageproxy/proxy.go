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
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type Config struct {
	Store store.Store
	Next  http.Handler
	// BucketPublic must check the project's current storage configuration, including
	// whether storage and the bucket's environment are still enabled.
	BucketPublic func(context.Context, string, string, string) (bool, error)
}

type Handler struct {
	cfg       Config
	transport *http.Transport
}

func New(cfg Config) *Handler {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &Handler{cfg: cfg, transport: &http.Transport{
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
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   4,
	}}
}

func (h *Handler) next(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Next == nil {
		http.NotFound(w, r)
		return
	}
	h.cfg.Next.ServeHTTP(w, r)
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
	domains, err := h.cfg.Store.System().AllDomains(r.Context())
	if err != nil {
		http.Error(w, "Storage unavailable", http.StatusInternalServerError)
		return
	}
	var domain *core.Domain
	for i := range domains {
		d := &domains[i]
		if d.StorageBucket != "" && hostname(d.Hostname) == hostname(r.Host) && hostname(r.Host) != "" {
			// A duplicate mapping is corrupt configuration, never a reason to pick a tenant.
			if domain != nil {
				http.Error(w, "Storage unavailable", http.StatusInternalServerError)
				return
			}
			domain = d
		}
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
	address, status := h.backend(r.Context(), *domain)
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
	proxy := &httputil.ReverseProxy{
		Transport: h.transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL = &url.URL{
				Scheme:   "http",
				Host:     address,
				Path:     "/" + domain.StorageBucket + r.URL.Path,
				RawPath:  "/" + domain.StorageBucket + r.URL.EscapedPath(),
				RawQuery: r.URL.RawQuery,
			}
			p.Out.Host = address
			// An allowlist also removes backend-specific replication/proxy credentials
			// and browser cookies, not just AWS Authorization headers.
			p.Out.Header = make(http.Header)
			for _, name := range requestHeaders {
				if values := r.Header.Values(name); len(values) != 0 {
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
	proxy.ServeHTTP(w, r)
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
