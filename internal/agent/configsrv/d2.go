package configsrv

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

var d2Transport = &http.Transport{
	Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	MaxIdleConns: 64, MaxIdleConnsPerHost: 8, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: 30 * time.Second,
}

func validateD2(d *agentpb.EnvD2) error {
	if d == nil {
		return nil
	}
	if !envIDRE.MatchString(d.GetResourceEnvironmentId()) {
		return fmt.Errorf("config: invalid D2 resource scope")
	}
	if d.GetBackend() == "" {
		return nil
	}
	ap, err := netip.ParseAddrPort(d.GetBackend())
	if err != nil || ap.Port() == 0 || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() || d.GetNodeId() == "" {
		return fmt.Errorf("config: invalid D2 backend")
	}
	return nil
}

// serveD2 accepts only libSQL's stateless HTTP client protocol. It never forwards admin,
// replication, arbitrary paths or arbitrary hosts. libSQL validates the scope's JWT itself.
func (s *Server) serveD2(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1/d2")
	switch path {
	case "/v2/pipeline", "/v3/pipeline", "/v2/cursor", "/v3/cursor", "/v1/execute", "/v1/batch", "/v1/describe":
	default:
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost || r.URL.RawPath != "" || r.URL.RawQuery != "" {
		http.Error(w, "unsupported D2 request", http.StatusBadRequest)
		return
	}
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.mu.RLock()
	var route *agentpb.EnvD2
	if addr, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok {
		if ip, ok := netip.AddrFromSlice(addr.IP); ok {
			if listener := s.listeners[ip.Unmap().String()]; listener != nil {
				if e := s.envs[s.byNet[listener.network]]; e != nil {
					route = e.d2
				}
			}
		}
	}
	s.mu.RUnlock()
	if route.GetBackend() == "" {
		http.Error(w, "D2 unavailable", http.StatusServiceUnavailable)
		return
	}
	ap, err := netip.ParseAddrPort(route.GetBackend())
	if err != nil || ap.Addr().IsLoopback() && route.GetNodeId() != s.cfg.NodeID {
		http.Error(w, "D2 backend is not reachable from this node", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
	proxy := &httputil.ReverseProxy{Transport: d2Transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.URL = &url.URL{Scheme: "http", Host: ap.String(), Path: path}
			p.Out.Host = ap.String()
			// Only protocol headers cross the bridge; cookies and forwarding hints never do.
			p.Out.Header = http.Header{"Authorization": []string{p.In.Header.Get("Authorization")}, "Content-Type": []string{p.In.Header.Get("Content-Type")}}
		},
		ModifyResponse: func(res *http.Response) error {
			// Backend routing hints must not let a client bypass the scoped gateway.
			if res.StatusCode >= 300 && res.StatusCode < 400 {
				io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
				res.Body.Close()
				return fmt.Errorf("D2 redirect refused")
			}
			res.Header.Del("Set-Cookie")
			res.Header.Set("Cache-Control", "no-store")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "D2 request failed", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}
