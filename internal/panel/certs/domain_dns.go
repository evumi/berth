package certs

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/dnscheck"
)

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// DNSNodes lists the nodes whose public addresses are ingress targets.
type DNSNodes interface {
	ListNodes(context.Context) ([]core.Node, error)
}

// DomainDNSChecker decides whether a custom hostname reaches Berth before a first HTTP-01
// order. It is at least as permissive as the CA: anything that would let the CA fetch the
// challenge from this panel passes (any ingress address in any state and family, a CNAME to
// the Berth target, extra NAT/LB addresses, or an HTTP proof through whatever answers).
type DomainDNSChecker struct {
	Nodes    DNSNodes
	Resolver DNSResolver
	// Prober proves the HTTP-01 path when answers are not known ingress addresses. Nil: no
	// proof possible, such answers are invalid.
	Prober Prober
	// ProxyAddress recognizes proxy networks (Cloudflare) to report "proxied" with guidance.
	// Recognition alone never passes a check; the probe has to succeed.
	ProxyAddress func(netip.Addr) bool
	// ExtraAddresses are IPs or hostnames that reach an ingress (NAT, load balancer, the
	// panel's --public-ip) and are shown as expected A/AAAA values.
	ExtraAddresses []string
	// CNAMETarget is the hostname subdomains may CNAME to ("" offers no CNAME record).
	CNAMETarget string
	// Timeout bounds the DNS lookups of one check (default 6 s); probes have their own.
	Timeout time.Duration
}

// Targets lists the A/AAAA values that reach an ingress: every ingress node regardless of its
// connection (an ingress that dropped off is still in DNS and comes back), all of its
// addresses, and the extra addresses. A node an admin took out of service is not one: once
// its offline move is done no route uses it, and automatic DNS would otherwise write its
// address back into every domain until the machine is shut down. Bringing it online makes it
// a target again.
func (c DomainDNSChecker) Targets(ctx context.Context) ([]core.DomainDNSRecord, error) {
	var nodes []core.Node
	if c.Nodes != nil {
		var err error
		if nodes, err = c.Nodes.ListNodes(ctx); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	out := []core.DomainDNSRecord{}
	seen := map[string]bool{}
	// A public address that is a DNS name counts as what it resolves to.
	lookup := func(host string) (ips []netip.Addr) {
		if c.Resolver == nil || !hostRE.MatchString(strings.ToLower(host)) {
			return nil
		}
		for _, fam := range []string{"A", "AAAA"} {
			if ans, err := c.Resolver.Resolve(ctx, host, fam); err == nil {
				ips = append(ips, ans.Addrs...)
			}
		}
		return ips
	}
	add := func(host, node string) {
		for _, ip := range dnscheck.Resolve([]string{host}, lookup) {
			// CGNAT is the node mesh (Headscale) and other carrier NAT: never what the CA reaches.
			if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || cgnat.Contains(ip) {
				continue
			}
			if seen[ip.String()] {
				continue
			}
			seen[ip.String()] = true
			typ := "AAAA"
			if ip.Is4() {
				typ = "A"
			}
			out = append(out, core.DomainDNSRecord{Type: typ, Value: ip.String(), Node: node})
		}
	}
	for _, n := range nodes {
		if !n.Ingress || n.OfflineState == core.NodeOfflineDone {
			continue
		}
		for _, h := range dnscheck.NodeHosts(n) {
			add(h, n.Name)
		}
	}
	for _, a := range c.ExtraAddresses {
		add(a, "")
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		return out[i].Value < out[j].Value
	})
	return out, nil
}

func (c DomainDNSChecker) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return 6 * time.Second
}

// recordName is the record name as a DNS provider's UI asks for it: "@" at the registrable
// domain, else the labels left of it.
func recordName(host string) (name string, apex bool) {
	etld1, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil || etld1 == host {
		return "@", true
	}
	return strings.TrimSuffix(host, "."+etld1), false
}

// Expected is what the user should create for host: a CNAME to the Berth target for a
// subdomain when one is configured, else (and always at the apex, where CNAME is not
// allowed) A/AAAA records.
func (c DomainDNSChecker) Expected(ctx context.Context, host string) ([]core.DomainDNSRecord, bool, error) {
	targets, err := c.Targets(ctx)
	if err != nil {
		_, apex := recordName(host)
		return nil, apex, err
	}
	out, apex := c.expectedFrom(host, targets)
	return out, apex, nil
}

// expectedFrom is Expected over targets already listed (one listing serves many hosts).
func (c DomainDNSChecker) expectedFrom(host string, targets []core.DomainDNSRecord) ([]core.DomainDNSRecord, bool) {
	name, apex := recordName(host)
	out := []core.DomainDNSRecord{}
	if t := c.cnameTarget(); t != "" && !apex {
		out = append(out, core.DomainDNSRecord{Type: "CNAME", Name: name, Value: t})
	}
	for _, t := range targets {
		t.Name = name
		out = append(out, t)
	}
	return out, apex
}

func (c DomainDNSChecker) cnameTarget() string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(c.CNAMETarget)), ".")
}

// Check resolves host through the configured resolvers and classifies it. It never places an
// ACME order. Errors are reported in the result (status "error"), not returned.
func (c DomainDNSChecker) Check(ctx context.Context, host string) core.DomainDNS {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	expected, apex, err := c.Expected(ctx, host)
	res := core.DomainDNS{Expected: expected, Apex: apex, Found: []core.DomainDNSRecord{}}
	if err != nil {
		res.Status, res.Reason, res.Message = core.DomainDNSError, "lookup_failed", "Could not list the ingress addresses; the check is retried automatically."
		return res
	}
	if res.Expected == nil {
		res.Expected = []core.DomainDNSRecord{}
	}
	name, _ := recordName(host)
	var want []netip.Addr
	for _, t := range expected {
		if ip, err := netip.ParseAddr(t.Value); err == nil {
			want = append(want, ip)
		}
	}
	known := map[netip.Addr]bool{}
	for _, ip := range want {
		known[ip] = true
	}

	type family struct {
		name string
		ans  DNSAnswer
		err  error
	}
	fams := []*family{{name: "A"}, {name: "AAAA"}}
	// Both families in parallel, each with the whole budget: one after the other, a slow A
	// lookup left AAAA (and its system-resolver fallback) no time at all.
	var wg sync.WaitGroup
	for _, f := range fams {
		if c.Resolver == nil {
			f.err = fmt.Errorf("no resolver")
			continue
		}
		wg.Go(func() {
			lookupCtx, cancel := context.WithTimeout(ctx, c.timeout())
			defer cancel()
			f.ans, f.err = c.Resolver.Resolve(lookupCtx, host, f.name)
		})
	}
	wg.Wait()
	var chain []string
	var addrs []netip.Addr
	nx := true
	fallback := false
	for _, f := range fams {
		if f.err != nil {
			nx = false
			continue
		}
		fallback = fallback || f.ans.Fallback
		nx = nx && f.ans.NXDomain
		if len(f.ans.CNAMEs) > len(chain) {
			chain = f.ans.CNAMEs
		}
		addrs = append(addrs, f.ans.Addrs...)
	}
	prev := name
	for _, cn := range chain {
		res.Found = append(res.Found, core.DomainDNSRecord{Type: "CNAME", Name: prev, Value: cn})
		prev = cn
	}
	addrs = uniqueAddrs(addrs)
	for _, ip := range addrs {
		typ := "AAAA"
		if ip.Is4() {
			typ = "A"
		}
		res.Found = append(res.Found, core.DomainDNSRecord{Type: typ, Name: name, Value: ip.String()})
	}
	if fallback {
		res.Warnings = append(res.Warnings, core.DomainDNSWarning{Code: "system_resolver", Message: "Public DNS resolvers were unreachable; the panel host's resolver answered and may differ from what the certificate authority sees."})
	}

	failedFamilies := []string{}
	for _, f := range fams {
		if f.err != nil {
			failedFamilies = append(failedFamilies, f.name)
		}
	}
	if len(failedFamilies) == len(fams) {
		res.Status, res.Reason, res.Message = core.DomainDNSError, "lookup_failed", "DNS lookups for this hostname failed (timeout or server failure). Berth retries automatically; check the domain's nameservers if this persists."
		return res
	}
	if len(addrs) == 0 {
		res.Status = core.DomainDNSNotFound
		switch {
		case len(failedFamilies) > 0:
			// One family failed and the other has nothing: not provably absent.
			res.Status, res.Reason, res.Message = core.DomainDNSError, "lookup_failed", "The "+failedFamilies[0]+" lookup failed and no other address was found. Berth retries automatically."
		case len(chain) > 0:
			res.Reason, res.Message = "cname_dangling", "The CNAME chain ends at "+chain[len(chain)-1]+", which has no A or AAAA record."
		case nx:
			res.Reason, res.Message = "nxdomain", "The hostname does not exist in DNS yet. Create the records below; new records can take a few minutes to appear."
		default:
			res.Reason, res.Message = "no_records", "The hostname has no A, AAAA or CNAME record yet. Create the records below."
		}
		return res
	}
	for _, fam := range failedFamilies {
		res.Warnings = append(res.Warnings, core.DomainDNSWarning{Code: strings.ToLower(fam) + "_lookup_failed", Message: "The " + fam + " lookup failed; the other family points to Berth, so verification continues."})
	}

	viaTarget := false
	if t := c.cnameTarget(); t != "" {
		for _, cn := range chain {
			viaTarget = viaTarget || cn == t
		}
	}
	// The shared comparison: which answers are ingress addresses, and whether the rest are all
	// a recognized proxy's.
	match := dnscheck.Compare(addrs, want, c.ProxyAddress)
	unknown := match.Unknown
	switch {
	case len(unknown) == 0:
		res.Status, res.Verification, res.Message = core.DomainDNSValid, "direct", "DNS points to Berth's ingress."
		if viaTarget {
			res.Verification = "cname"
		}
		return res
	case viaTarget:
		// The target is ours; its own addresses are the operator's business.
		res.Status, res.Verification, res.Message = core.DomainDNSValid, "cname", "The hostname is a CNAME to "+c.cnameTarget()+"."
		return res
	}

	proxy := match.Proxy
	// IPv4 is already proven when every A answer is a known ingress address (only AAAA has
	// unknown addresses); an IPv6 family the panel cannot reach is then a warning, as when a
	// probe proves IPv4.
	v4Known := false
	for _, ip := range addrs {
		if ip.Is4() {
			if !known[ip] {
				v4Known = false
				break
			}
			v4Known = true
		}
	}
	probe := c.probeFamilies(ctx, host, unknown, v4Known)
	if probe.OK {
		if v4Known && !probe.proved {
			// Only unreachable IPv6 answers are unknown: IPv4 points to the ingress.
			res.Status, res.Verification, res.Message = core.DomainDNSValid, "direct", "DNS points to Berth's ingress over IPv4."
			res.Warnings = append(res.Warnings, probe.warnings...)
			return res
		}
		if proxy {
			res.Status, res.Verification = core.DomainDNSProxied, "proxy"
			res.Message = "DNS points to Cloudflare, and a fresh challenge reached Berth through it. Keep /.well-known/acme-challenge/ reachable over HTTP (no WAF block or forced HTTPS for that path), or certificate renewals will fail."
		} else {
			res.Status, res.Verification = core.DomainDNSValid, "http_probe"
			res.Message = "DNS points to addresses outside Berth's known ingress list, but a fresh challenge reached Berth through them (NAT, load balancer or proxy)."
		}
		res.Warnings = append(res.Warnings, probe.warnings...)
		return res
	}
	res.Reason = probe.Reason
	if proxy {
		res.Status = core.DomainDNSProxyBlocked
		res.Message = proxyMessage(probe.Reason)
		return res
	}
	res.Status = core.DomainDNSInvalid
	// Only addresses count: a configured CNAME target alone does not give the user an ingress
	// address to point at.
	if len(known) == 0 {
		res.Reason = "no_ingress"
		res.Message = "No ingress node has a known public address, and a test request to the addresses in DNS did not reach Berth. A platform admin can set a node's public address or --ingress-addresses."
		return res
	}
	if res.Reason == probeUnreachable || res.Reason == probeWrongResponse {
		res.Reason = "mismatch"
	}
	res.Message = "DNS points to " + joinAddrs(unknown) + ", which is not a Berth ingress, and a test request there did not reach Berth. Replace the records with the ones below."
	return res
}

type familyProbe struct {
	OK bool
	// proved: some probe reached Berth (OK without it: only an unreachable IPv6 family next
	// to IPv4 answers that are all known ingress addresses).
	proved   bool
	Reason   string
	warnings []core.DomainDNSWarning
}

// probeFamilies proves each address family separately (the CA prefers IPv6 and does not fall
// back on a wrong answer). An IPv6 family the panel cannot reach is a warning when IPv4
// passes: many panels have no IPv6 egress.
func (c DomainDNSChecker) probeFamilies(ctx context.Context, host string, unknown []netip.Addr, v4Known bool) familyProbe {
	if c.Prober == nil {
		return familyProbe{Reason: probeUnreachable}
	}
	var v4, v6 []netip.Addr
	for _, ip := range unknown {
		if ip.Is4() {
			v4 = append(v4, ip)
		} else {
			v6 = append(v6, ip)
		}
	}
	out := familyProbe{OK: true}
	var r4, r6 *ProbeResult
	if len(v4) > 0 {
		r := c.Prober.Probe(ctx, host, v4)
		r4 = &r
	}
	if len(v6) > 0 {
		r := c.Prober.Probe(ctx, host, v6)
		r6 = &r
	}
	for _, r := range []*ProbeResult{r4, r6} {
		out.proved = out.proved || r != nil && r.OK
	}
	for _, r := range []*ProbeResult{r4, r6} {
		if r != nil && r.OK && r.Redirected {
			out.warnings = append(out.warnings, core.DomainDNSWarning{Code: "https_redirect", Message: "The challenge path redirects to HTTPS. Certificate authorities follow that, but the redirect must stay on the same hostname."})
			break
		}
	}
	switch {
	case r4 != nil && !r4.OK:
		return familyProbe{Reason: r4.Reason}
	case r6 != nil && !r6.OK && r6.Reason == probeUnreachable && (r4 != nil || v4Known):
		out.warnings = append(out.warnings, core.DomainDNSWarning{Code: "ipv6_unverified", Message: "The panel could not reach the IPv6 addresses to verify them; IPv4 reaches Berth. The certificate authority prefers IPv6, so make sure it reaches Berth too."})
	case r6 != nil && !r6.OK:
		return familyProbe{Reason: r6.Reason}
	}
	return out
}

func proxyMessage(reason string) string {
	switch reason {
	case probeBlocked:
		return "DNS points to Cloudflare, which blocked a test request to /.well-known/acme-challenge/ (firewall, Bot Fight Mode or a challenge page). Allow that path, or issue the certificate with DNS-01."
	case probeHTTPSRedirect:
		return "DNS points to Cloudflare, which redirects /.well-known/acme-challenge/ to HTTPS and that request did not reach Berth. Exempt the path from Always Use HTTPS, set SSL to Full, or issue the certificate with DNS-01."
	case probeUnreachable:
		return "DNS points to Cloudflare, but a test request through it timed out. Check the proxy origin, or issue the certificate with DNS-01."
	default:
		return "DNS points to Cloudflare, but a test request through it reached a different server. Point the proxied record's origin at Berth's ingress, or issue the certificate with DNS-01."
	}
}

func uniqueAddrs(in []netip.Addr) []netip.Addr {
	seen := map[netip.Addr]bool{}
	out := []netip.Addr{}
	for _, ip := range in {
		ip = ip.Unmap()
		if !seen[ip] {
			seen[ip] = true
			out = append(out, ip)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Less(out[j]) })
	return out
}

func joinAddrs(ips []netip.Addr) string {
	s := make([]string, len(ips))
	for i, ip := range ips {
		s[i] = ip.String()
	}
	if len(s) > 4 {
		s = append(s[:4], "…")
	}
	return strings.Join(s, ", ")
}
