package certs

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

// DNSResolver is injectable for deterministic DNS validation.
type DNSResolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}
type DNSNodes interface {
	ListNodes(context.Context) ([]core.Node, error)
}
type DNSTarget struct {
	Type  string `json:"type"`
	Value string `json:"value"`
	Node  string `json:"node"`
}
type DomainDNSResult struct {
	Status       string      `json:"status"`
	Verification string      `json:"verification,omitempty"`
	Resolved     []string    `json:"resolved"`
	Expected     []DNSTarget `json:"expected"`
	Message      string      `json:"message"`
}
type DomainDNSChecker struct {
	Nodes        DNSNodes
	Resolver     DNSResolver
	ProxyAddress func(netip.Addr) bool
	VerifyProxy  func(context.Context, string, []string) bool
}

// Targets includes every online ingress, not just the node running the application.
func (c DomainDNSChecker) Targets(ctx context.Context) ([]DNSTarget, error) {
	nodes, err := c.Nodes.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	resolver := c.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out := []DNSTarget{}
	seen := map[string]bool{}
	for _, n := range nodes {
		if !n.Ingress || n.Status != core.NodeOnline {
			continue
		}
		for _, host := range []string{n.PublicAddress, n.PublicIP} {
			if host == "" {
				continue
			}
			ips := []netip.Addr{}
			if ip, err := netip.ParseAddr(host); err == nil {
				ips = append(ips, ip)
			} else {
				ips, _ = resolver.LookupNetIP(ctx, "ip", host)
			}
			for _, ip := range ips {
				ip = ip.Unmap()
				if !ip.IsValid() || ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsMulticast() {
					continue
				}
				value := ip.String()
				if seen[value] {
					continue
				}
				seen[value] = true
				typ := "AAAA"
				if ip.Is4() {
					typ = "A"
				}
				out = append(out, DNSTarget{Type: typ, Value: value, Node: n.Name})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Value < out[j].Value })
	return out, nil
}

func (c DomainDNSChecker) Check(ctx context.Context, host string) (*DomainDNSResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	expected, err := c.Targets(ctx)
	if err != nil {
		return nil, err
	}
	result := &DomainDNSResult{Expected: expected, Resolved: []string{}}
	resolver := c.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	// Check both families: a correct A must not mask a stale AAAA or a failed lookup.
	seen := map[string]bool{}
	lookupFailed := false
	for _, family := range []string{"ip4", "ip6"} {
		ips, err := resolver.LookupNetIP(ctx, family, host)
		var dnsErr *net.DNSError
		if err != nil && !(errors.As(err, &dnsErr) && dnsErr.IsNotFound) {
			lookupFailed = true
		}
		for _, ip := range ips {
			value := ip.Unmap().String()
			if !seen[value] {
				result.Resolved = append(result.Resolved, value)
				seen[value] = true
			}
		}
	}
	sort.Strings(result.Resolved)
	switch {
	case lookupFailed:
		result.Status, result.Message = "error", "DNS lookup failed. Check DNS and try again; no certificate request was submitted."
	case len(result.Resolved) == 0:
		result.Status, result.Message = "not_found", "No A or AAAA record exists yet. Configure DNS before requesting a certificate."
	case len(expected) == 0:
		result.Status, result.Message = "no_ingress", "No online ingress has a known public address."
	default:
		want := map[string]bool{}
		for _, t := range expected {
			want[t.Value] = true
		}
		proxy := []string{}
		for _, ip := range result.Resolved {
			if want[ip] {
				continue
			}
			addr, err := netip.ParseAddr(ip)
			if err != nil || c.ProxyAddress == nil || !c.ProxyAddress(addr) {
				result.Status, result.Message = "mismatch", "Some DNS addresses do not point to an online ingress or a supported proxy. Correct DNS and recheck."
				return result, nil
			}
			proxy = append(proxy, ip)
		}
		if len(proxy) > 0 {
			if c.VerifyProxy == nil || !c.VerifyProxy(ctx, host, proxy) {
				result.Status, result.Message = "mismatch", "DNS points to Cloudflare, but its route to this Berth panel could not be verified. Check the proxy origin and recheck."
				return result, nil
			}
			result.Status, result.Verification, result.Message = "ok", "cloudflare_proxy", "Cloudflare forwarding to this Berth panel was verified using a fresh challenge."
		} else {
			result.Status, result.Verification, result.Message = "ok", "direct", "All resolved addresses point to online ingress nodes."
		}
	}
	return result, nil
}

// RecheckDomainDNS re-resolves before allowing an explicit retry. It never places an ACME
// order itself; the serialized sync checks DNS again and retains hourly order limits.
func (m *Manager) RecheckDomainDNS(ctx context.Context, d core.Domain) (*DomainDNSResult, error) {
	if m.cfg.CheckDomainDNS == nil {
		return nil, errors.New("domain DNS checks unavailable")
	}
	result, err := m.cfg.CheckDomainDNS(ctx, d.Hostname)
	if err != nil {
		return nil, err
	}
	if result.Status == "ok" && d.CertStatus != "issued" && d.CertStatus != "issuing" && d.CertStatus != "deploying" {
		m.succeeded(CertID(strings.ToLower(d.Hostname)))
	}
	m.DomainsChanged()
	return result, nil
}

// DomainRetryAt exposes backoff/quotas without exposing keys or other domains.
func (m *Manager) DomainRetryAt(d core.Domain) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := CertID(strings.ToLower(d.Hostname))
	next := m.backoff[id].next
	if at := m.quotaWait[id]; at.After(next) {
		next = at
	}
	if !next.After(m.cfg.Now()) {
		return time.Time{}
	}
	return next
}
