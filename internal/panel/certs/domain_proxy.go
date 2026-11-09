package certs

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/evumi/berth/internal/panel/outbound"
)

// Probe outcomes (core.DomainDNS.Reason when a probe decides the status).
const (
	probeOK             = ""
	probeUnreachable    = "unreachable"
	probeBlocked        = "challenge_blocked"
	probeHTTPSRedirect  = "https_redirect"
	probeWrongResponse  = "wrong_response"
	probeConcurrency    = 4
	probeTimeout        = 8 * time.Second
	probeMaxPinnedAddrs = 32
)

var errProbeDial = errors.New("proxy proof connection failed")

// ProbeResult is what an HTTP-01-path probe proved.
type ProbeResult struct {
	OK bool
	// Reason is one of the probe constants when !OK.
	Reason string
	// Redirected: the path answered through an http→https redirect (allowed by ACME, worth a
	// note because the proxy must keep it).
	Redirected bool
	// Status is the last HTTP status seen (0: no response).
	Status int
}

// Prober proves that a hostname's HTTP-01 path, dialed at the given addresses, reaches this
// panel. Injectable so checks are deterministic in tests.
type Prober interface {
	Probe(ctx context.Context, host string, ips []netip.Addr) ProbeResult
}

// httpProber serves a fresh random token from the panel's own challenge handler and fetches
// it through the given addresses, exactly like the CA's HTTP-01 validation would.
type httpProber struct {
	challenges *HTTPChallenges
	sem        chan struct{}
	// dial connects to ip:port; tests replace it. Production pins the classified answers and
	// refuses non-public addresses (no second DNS resolution, no environment proxy).
	dial    func(ctx context.Context, network string, ip netip.Addr, port string) (net.Conn, error)
	timeout time.Duration
}

func newHTTPProber(ch *HTTPChallenges) *httpProber {
	guard := outbound.PublicGuard{LocalPorts: []int{80, 443}}
	return &httpProber{
		challenges: ch,
		sem:        make(chan struct{}, probeConcurrency),
		timeout:    probeTimeout,
		dial: func(ctx context.Context, network string, ip netip.Addr, port string) (net.Conn, error) {
			if outbound.NonPublic(ip) {
				return nil, errors.New("probe address is not public")
			}
			return (&net.Dialer{Timeout: 3 * time.Second, Control: guard.Control}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		},
	}
}

// Probe waits for a slot (bounded concurrency queues, it never fails because others run)
// and then has its own deadline, independent of the DNS lookups before it.
func (p *httpProber) Probe(ctx context.Context, host string, ips []netip.Addr) ProbeResult {
	if len(ips) == 0 || len(ips) > probeMaxPinnedAddrs || !hostRE.MatchString(host) {
		return ProbeResult{Reason: probeUnreachable}
	}
	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		return ProbeResult{Reason: probeUnreachable}
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	token, proof := rand.Text(), rand.Text()
	p.challenges.mu.Lock()
	p.challenges.mem[token] = proof
	p.challenges.mu.Unlock()
	defer func() { p.challenges.mu.Lock(); delete(p.challenges.mem, token); p.challenges.mu.Unlock() }()
	client, tr, redirected := p.client(host, ips)
	defer tr.CloseIdleConnections()
	res := readProxyProof(ctx, client, host, token, proof)
	res.Redirected = *redirected
	if !res.OK && *redirected {
		// The http leg redirected to https and that leg did not answer with the token: the
		// CA follows the same redirect, so this is what blocks issuance.
		res.Reason = probeHTTPSRedirect
	}
	return res
}

func (p *httpProber) client(host string, ips []netip.Addr) (*http.Client, *http.Transport, *bool) {
	redirected := new(bool)
	tr := &http.Transport{
		Proxy: nil, DisableKeepAlives: true, MaxResponseHeaderBytes: 16 << 10, TLSHandshakeTimeout: 3 * time.Second,
		// The CA ignores certificate errors after an http→https redirect (there may be no
		// certificate yet); so does the probe. Only the random token is compared.
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: host}, //nolint:gosec // matches ACME HTTP-01
	}
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		target, port, err := net.SplitHostPort(address)
		if err != nil || !strings.EqualFold(target, host) || (port != "80" && port != "443") {
			return nil, errors.New("proxy proof target refused")
		}
		for _, ip := range ips {
			conn, err := p.dial(ctx, network, ip, port)
			if err == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				break
			}
		}
		return nil, errProbeDial
	}
	client := &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if err := proofRedirectAllowed(host, req, via); err != nil {
			return err
		}
		*redirected = *redirected || req.URL.Scheme == "https"
		return nil
	}}
	return client, tr, redirected
}

// proofRedirectAllowed keeps redirects on the same host, path and default ports.
func proofRedirectAllowed(host string, req *http.Request, via []*http.Request) error {
	if len(via) > 2 || req.URL.User != nil || !strings.EqualFold(req.URL.Hostname(), host) || req.URL.Port() != "" || (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.Path != via[0].URL.Path || req.URL.RawQuery != "" {
		return errors.New("proxy proof redirect refused")
	}
	return nil
}

func readProxyProof(ctx context.Context, client *http.Client, host, token, proof string) ProbeResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+ChallengePath+token, nil)
	if err != nil {
		return ProbeResult{Reason: probeUnreachable}
	}
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("User-Agent", "Berth-DNS-Check (HTTP-01 path probe)")
	res, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errProbeDial) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return ProbeResult{Reason: probeUnreachable}
		}
		return ProbeResult{Reason: probeWrongResponse}
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 256))
	switch {
	case err == nil && res.StatusCode == http.StatusOK && string(body) == proof:
		return ProbeResult{OK: true, Status: res.StatusCode}
	case res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusServiceUnavailable:
		// WAF, bot protection or a challenge page in front of the origin.
		return ProbeResult{Reason: probeBlocked, Status: res.StatusCode}
	default:
		return ProbeResult{Reason: probeWrongResponse, Status: res.StatusCode}
	}
}
