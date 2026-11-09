package certs

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/evumi/berth/internal/panel/outbound"
)

// verifyProxyRoute proves an identified proxy forwards HTTP-01 to this panel. It uses
// a short-lived in-memory token, not an ACME order or a persisted certificate request.
func (m *Manager) verifyProxyRoute(ctx context.Context, host string, ips []string) bool {
	select {
	case m.proxyProbeSem <- struct{}{}:
		defer func() { <-m.proxyProbeSem }()
	default:
		return false
	}
	if len(ips) == 0 || len(ips) > 32 || !hostRE.MatchString(host) {
		return false
	}
	for _, raw := range ips {
		ip, err := netip.ParseAddr(raw)
		if err != nil || outbound.NonPublic(ip) || m.cfg.ProxyAddress == nil || !m.cfg.ProxyAddress(ip) {
			return false
		}
	}
	token, proof := rand.Text(), rand.Text()
	m.http.mu.Lock()
	m.http.mem[token] = proof
	m.http.mu.Unlock()
	defer func() { m.http.mu.Lock(); delete(m.http.mem, token); m.http.mu.Unlock() }()
	client, tr := proxyProofClient(host, ips)
	defer tr.CloseIdleConnections()
	return readProxyProof(ctx, client, host, token, proof)
}

func proxyProofClient(host string, ips []string) (*http.Client, *http.Transport) {
	guard := outbound.PublicGuard{LocalPorts: []int{80, 443}}
	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true, MaxResponseHeaderBytes: 16 << 10, TLSHandshakeTimeout: 3 * time.Second}
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		target, port, err := net.SplitHostPort(address)
		if err != nil || !strings.EqualFold(target, host) || (port != "80" && port != "443") {
			return nil, errors.New("proxy proof target refused")
		}
		// Pin to the already classified public answers. No second DNS resolution and no
		// environment proxy can redirect this request into the mesh or metadata services.
		for _, ip := range ips {
			conn, err := (&net.Dialer{Timeout: time.Second, Control: guard.Control}).DialContext(ctx, network, net.JoinHostPort(ip, port))
			if err == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				break
			}
		}
		return nil, errors.New("proxy proof connection failed")
	}
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 2 || req.URL.User != nil || !strings.EqualFold(req.URL.Hostname(), host) || req.URL.Port() != "" || (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.Path != via[0].URL.Path || req.URL.RawQuery != "" {
			return errors.New("proxy proof redirect refused")
		}
		return nil
	}}
	return client, tr
}

func readProxyProof(ctx context.Context, client *http.Client, host, token, proof string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+ChallengePath+token, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Cache-Control", "no-cache")
	res, err := client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 256))
	return err == nil && res.StatusCode == http.StatusOK && string(body) == proof
}
