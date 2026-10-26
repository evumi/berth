package agent

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// The public IP is what users connect to from outside (database external access). Order:
//
//  1. --public-ip;
//  2. the default-route IPv4 address when it is public (VPS hosts with the public IP on eth0);
//  3. the external IP from the cloud's metadata service, a link-local endpoint (GCP, AWS,
//     Azure, DigitalOcean, Hetzner) – the usual NAT'd cloud VM, whose interface only has a
//     private address;
//  4. the default-route IPv6 address when it is public.
//
// Nothing else: no third-party "what is my IP" service is ever called. Unknown is "", and the
// panel falls back to an admin-set address or its own --public-ip.

// publicIPRefresh is how often the agent re-detects (cloud IPs change on stop/start).
const publicIPRefresh = 10 * time.Minute

// publicIPWatcher caches the detected address for Hello and Heartbeat.
type publicIPWatcher struct {
	explicit string
	route    func(network, target string) (netip.Addr, bool)
	// metadata returns the cloud's external IP or "" (nil: not consulted, e.g. tests).
	metadata func(ctx context.Context) string

	mu  sync.Mutex
	cur string
}

// publicIP is the current address ("" when unknown).
func (a *agent) publicIP() string {
	if a.cfg.PublicIP != "" {
		return a.cfg.PublicIP
	}
	if a.pubIP == nil {
		return detectPublicIP(defaultRouteAddr, nil)
	}
	return a.pubIP.get()
}

func (w *publicIPWatcher) get() string {
	if w.explicit != "" {
		return w.explicit
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cur
}

// refresh detects once, keeping the last known address when detection finds nothing (a
// metadata hiccup must not blank the host users see).
func (w *publicIPWatcher) refresh(ctx context.Context) string {
	if w.explicit != "" {
		return w.explicit
	}
	var md func() string
	if w.metadata != nil {
		md = func() string {
			mctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			return w.metadata(mctx)
		}
	}
	ip := detectPublicIP(w.route, md)
	w.mu.Lock()
	defer w.mu.Unlock()
	if ip != "" {
		w.cur = ip
	}
	return w.cur
}

// run re-detects every interval until ctx ends.
func (w *publicIPWatcher) run(ctx context.Context, every time.Duration) {
	if w.explicit != "" {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.refresh(ctx)
		}
	}
}

func detectPublicIP(route func(network, target string) (netip.Addr, bool), metadata func() string) string {
	if ip, ok := route("udp4", "192.0.2.1:9"); ok && isPublic(ip) {
		return ip.String()
	}
	if metadata != nil {
		if ip := metadata(); ip != "" {
			return ip
		}
	}
	if ip, ok := route("udp6", "[2001:db8::1]:9"); ok && isPublic(ip) {
		return ip.String()
	}
	return ""
}

// defaultRouteAddr is the local address the kernel picks to reach target. Connecting a UDP
// socket sends nothing; the documentation addresses only stand for "anywhere".
func defaultRouteAddr(network, target string) (netip.Addr, bool) {
	c, err := net.Dial(network, target)
	if err != nil {
		return netip.Addr{}, false
	}
	defer c.Close()
	ua, ok := c.LocalAddr().(*net.UDPAddr)
	if !ok {
		return netip.Addr{}, false
	}
	ip, ok := netip.AddrFromSlice(ua.IP)
	return ip.Unmap(), ok
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func isPublic(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !cgnat.Contains(ip) &&
		!netip.MustParsePrefix("2001:db8::/32").Contains(ip) && !netip.MustParsePrefix("192.0.2.0/24").Contains(ip)
}

// ---- cloud metadata ----

// metadataProvider asks one cloud's metadata service for the instance's external IPv4.
type metadataProvider struct {
	name string
	// token, when set, is fetched first (AWS IMDSv2) and sent as tokenHeader.
	tokenURL, tokenTTLHeader, tokenHeader string
	url                                   string
	header                                [2]string
}

// metadataHost is the link-local metadata address every supported cloud uses.
const metadataHost = "http://169.254.169.254"

func metadataProviders(base string) []metadataProvider {
	return []metadataProvider{
		{name: "gcp", url: base + "/computeMetadata/v1/instance/network-interfaces/0/access-configs/0/external-ip", header: [2]string{"Metadata-Flavor", "Google"}},
		{name: "aws", tokenURL: base + "/latest/api/token", tokenTTLHeader: "X-aws-ec2-metadata-token-ttl-seconds", tokenHeader: "X-aws-ec2-metadata-token",
			url: base + "/latest/meta-data/public-ipv4"},
		{name: "azure", url: base + "/metadata/instance/network/interface/0/ipv4/ipAddress/0/publicIpAddress?api-version=2021-02-01&format=text", header: [2]string{"Metadata", "true"}},
		{name: "digitalocean", url: base + "/metadata/v1/interfaces/public/0/ipv4/address"},
		{name: "hetzner", url: base + "/hetzner/v1/metadata/public-ipv4"},
	}
}

// metadataClient never uses a proxy (HTTP_PROXY must not see link-local requests) and never
// follows redirects.
var metadataClient = &http.Client{
	Transport: &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: time.Second}).DialContext, DisableKeepAlives: true,
		ResponseHeaderTimeout: 2 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// cloudMetadataIP asks every provider at base in parallel and returns the first public IPv4
// any of them reports, or "" (not a cloud, no external IP, or ctx ended). The clouds answer
// at most one of the paths; the others 404 quickly.
func cloudMetadataIP(ctx context.Context, c *http.Client, base string) string {
	ps := metadataProviders(base)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	res := make(chan string, len(ps))
	for _, p := range ps {
		go func() { res <- p.fetch(ctx, c) }()
	}
	for range ps {
		if ip := <-res; ip != "" {
			return ip
		}
	}
	return ""
}

func (p metadataProvider) fetch(ctx context.Context, c *http.Client) string {
	var token string
	if p.tokenURL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, p.tokenURL, nil)
		if err != nil {
			return ""
		}
		req.Header.Set(p.tokenTTLHeader, "60")
		t, ok := metadataGet(c, req)
		if !ok || t == "" {
			return ""
		}
		token = t
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url, nil)
	if err != nil {
		return ""
	}
	if p.header[0] != "" {
		req.Header.Set(p.header[0], p.header[1])
	}
	if token != "" {
		req.Header.Set(p.tokenHeader, token)
	}
	body, ok := metadataGet(c, req)
	if !ok {
		return ""
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(body))
	if err != nil || !ip.Is4() || !isPublic(ip) {
		return ""
	}
	return ip.String()
}

// metadataGet returns a 200 body of at most 256 bytes.
func metadataGet(c *http.Client, req *http.Request) (string, bool) {
	resp, err := c.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 257))
	if err != nil || len(b) > 256 {
		return "", false
	}
	return string(b), true
}
