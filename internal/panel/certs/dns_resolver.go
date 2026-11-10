package certs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/miekg/dns"
)

// DNSAnswer is one A or AAAA lookup: the CNAME chain followed from the queried name, the
// addresses at its end, and whether the name does not exist.
type DNSAnswer struct {
	CNAMEs   []string
	Addrs    []netip.Addr
	NXDomain bool
	// Fallback: the public resolvers were unreachable and the system resolver answered.
	Fallback bool
}

// DNSResolver resolves one family ("A" or "AAAA") of a hostname. A nil error with no
// addresses is a negative answer (NXDOMAIN or no records); an error is a failed lookup
// (SERVFAIL, timeout), which a domain check must not treat as "no record".
type DNSResolver interface {
	Resolve(ctx context.Context, host, family string) (DNSAnswer, error)
}

// DefaultDNSServers are queried instead of the panel host's resolver: a split-horizon
// /etc/resolv.conf or a cache that just stored NXDOMAIN must not decide what the CA sees.
//
// Several operators, in several networks: one of them may be unreachable from where the panel
// runs (a filtered egress, a region where one is blocked) or still serve a stale answer.
// Cloudflare, Google, Quad9, OpenDNS, AliDNS and DNSPod, asked at the same time.
var DefaultDNSServers = []string{"1.1.1.1:53", "8.8.8.8:53", "9.9.9.9:53", "208.67.222.222:53", "223.5.5.5:53", "119.29.29.29:53", "1.0.0.1:53", "8.8.4.4:53"}

// ResolverFromSpec builds the resolver of --dns-check-resolvers: "" for DefaultDNSServers,
// "system" for the host resolver, else comma-separated host[:port] servers. Public servers
// fall back to the system resolver when none of them answers (egress to port 53 blocked).
func ResolverFromSpec(spec string) (DNSResolver, error) {
	spec = strings.TrimSpace(spec)
	if strings.EqualFold(spec, "system") {
		return SystemResolver{}, nil
	}
	servers := DefaultDNSServers
	if spec != "" {
		servers = nil
		for _, s := range strings.Split(spec, ",") {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			if _, _, err := net.SplitHostPort(s); err != nil {
				s = net.JoinHostPort(strings.Trim(s, "[]"), "53")
			}
			host, _, _ := net.SplitHostPort(s)
			if _, err := netip.ParseAddr(host); err != nil {
				return nil, fmt.Errorf("DNS check resolver %q: must be an IP address", s)
			}
			servers = append(servers, s)
		}
		if len(servers) == 0 {
			return nil, errors.New("DNS check resolvers: empty list")
		}
	}
	return FallbackResolver{Primary: PublicResolver{Servers: servers}, Fallback: SystemResolver{}}, nil
}

// ErrDNSAnswered marks a lookup that public resolvers answered with an error code (SERVFAIL,
// REFUSED, ...): they were reachable, so the host's own resolver must not decide instead
// (broken DNSSEC or a lame delegation fail the CA's lookup the same way).
var ErrDNSAnswered = errors.New("DNS resolvers answered with an error")

type rcodeError struct{ server, rcode string }

func (e rcodeError) Error() string { return "query " + e.server + ": " + e.rcode }
func (e rcodeError) Unwrap() error { return ErrDNSAnswered }

// PublicResolver queries recursive resolvers directly with short timeouts.
type PublicResolver struct {
	Servers []string
	Timeout time.Duration // per query, default 2 s
}

// Resolve asks every server at the same time. A positive answer from any server wins, as soon
// as it arrives: right after a record is added one resolver may still serve a cached NXDOMAIN
// while another already sees it. Without one, a negative answer (the first server's that gave
// one) stands; an error only when no server answered the question.
func (r PublicResolver) Resolve(ctx context.Context, host, family string) (DNSAnswer, error) {
	results := r.ask(ctx, host, family)
	var got []dnsResult
	for range r.Servers {
		res := <-results
		if res.err == nil && len(res.ans.Addrs) > 0 {
			return res.ans, nil
		}
		got = append(got, res)
	}
	return settle(ctx, got, false)
}

// ResolveEvery asks every server and joins what they say: the addresses any of them answers
// with. It is for the question "where may a client still be sent": a record that was changed
// is still the old one at some resolvers until their caches expire, and one of them saying so
// is enough. CNAMEs are those of the first server that gave addresses.
func (r PublicResolver) ResolveEvery(ctx context.Context, host, family string) (DNSAnswer, error) {
	results := r.ask(ctx, host, family)
	got := make([]dnsResult, 0, len(r.Servers))
	for range r.Servers {
		got = append(got, <-results)
	}
	return settle(ctx, got, true)
}

type dnsResult struct {
	index int
	ans   DNSAnswer
	err   error
}

func (r PublicResolver) ask(ctx context.Context, host, family string) <-chan dnsResult {
	qtype := dns.TypeA
	if family == "AAAA" {
		qtype = dns.TypeAAAA
	}
	results := make(chan dnsResult, len(r.Servers))
	for i, server := range r.Servers {
		go func() {
			ans, err := r.query(ctx, server, host, qtype)
			results <- dnsResult{index: i, ans: ans, err: err}
		}()
	}
	return results
}

// settle makes one answer of the servers' results, in server order whatever order they
// arrived in.
func settle(ctx context.Context, got []dnsResult, every bool) (DNSAnswer, error) {
	sort.Slice(got, func(i, j int) bool { return got[i].index < got[j].index })
	var positive, negative *DNSAnswer
	var lastErr, rcodeErr error
	seen := map[netip.Addr]bool{}
	for i := range got {
		res := &got[i]
		switch {
		case res.err != nil:
			lastErr = res.err
			if errors.Is(res.err, ErrDNSAnswered) {
				rcodeErr = res.err
			}
		case len(res.ans.Addrs) == 0:
			if negative == nil {
				negative = &res.ans
			}
		case !every:
			return res.ans, nil
		default:
			if positive == nil {
				ans := res.ans // the first server's CNAME chain
				ans.Addrs = nil
				positive = &ans
			}
			for _, ip := range res.ans.Addrs {
				if !seen[ip] {
					seen[ip] = true
					positive.Addrs = append(positive.Addrs, ip)
				}
			}
		}
	}
	switch {
	case positive != nil:
		return *positive, nil
	case negative != nil:
		return *negative, nil
	case rcodeErr != nil:
		return DNSAnswer{}, rcodeErr // a server answered: not an egress problem
	}
	if lastErr == nil {
		lastErr = errors.New("no DNS resolver answered")
		if ctx.Err() != nil {
			lastErr = ctx.Err()
		}
	}
	return DNSAnswer{}, lastErr
}

func (r PublicResolver) query(ctx context.Context, server, host string, qtype uint16) (DNSAnswer, error) {
	timeout := r.Timeout
	if timeout == 0 {
		timeout = 2 * time.Second
	}
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(host), qtype)
	m.RecursionDesired = true
	m.SetEdns0(1232, false)
	c := &dns.Client{Net: "udp", Timeout: timeout}
	in, _, err := c.ExchangeContext(ctx, m, server)
	if err == nil && in.Truncated {
		c.Net = "tcp"
		in, _, err = c.ExchangeContext(ctx, m, server)
	}
	if err != nil {
		return DNSAnswer{}, fmt.Errorf("query %s: %w", server, err)
	}
	switch in.Rcode {
	case dns.RcodeSuccess, dns.RcodeNameError:
	default:
		return DNSAnswer{}, rcodeError{server: server, rcode: dns.RcodeToString[in.Rcode]}
	}
	ans := DNSAnswer{NXDomain: in.Rcode == dns.RcodeNameError}
	name := dns.Fqdn(strings.ToLower(host))
	// Follow the chain from the queried name only, so unrelated records in the answer
	// section never count.
	for range 16 {
		next := ""
		for _, rr := range in.Answer {
			if c, ok := rr.(*dns.CNAME); ok && strings.EqualFold(c.Hdr.Name, name) {
				next = strings.ToLower(c.Target)
				break
			}
		}
		if next == "" {
			break
		}
		ans.CNAMEs = append(ans.CNAMEs, strings.TrimSuffix(next, "."))
		name = next
	}
	for _, rr := range in.Answer {
		if !strings.EqualFold(rr.Header().Name, name) {
			continue
		}
		var ip net.IP
		switch v := rr.(type) {
		case *dns.A:
			ip = v.A
		case *dns.AAAA:
			ip = v.AAAA
		}
		if a, ok := netip.AddrFromSlice(ip); ok {
			ans.Addrs = append(ans.Addrs, a.Unmap())
		}
	}
	return ans, nil
}

// FallbackResolver uses Fallback only when Primary fails outright: no server answered at all
// (port 53 egress blocked). An error answer (ErrDNSAnswered) is final.
type FallbackResolver struct {
	Primary, Fallback DNSResolver
}

// primaryShare is the part of a lookup deadline the primary may use: when egress to port 53
// is silently dropped, the public servers time out one after another and would otherwise
// use the whole budget, so the fallback could never run.
const primaryShare = 2.0 / 3

func (r FallbackResolver) Resolve(ctx context.Context, host, family string) (DNSAnswer, error) {
	pctx := ctx
	if dl, ok := ctx.Deadline(); ok && r.Fallback != nil {
		var cancel context.CancelFunc
		pctx, cancel = context.WithDeadline(ctx, time.Now().Add(time.Duration(float64(time.Until(dl))*primaryShare)))
		defer cancel()
	}
	ans, err := r.Primary.Resolve(pctx, host, family)
	if err == nil || r.Fallback == nil || ctx.Err() != nil || errors.Is(err, ErrDNSAnswered) {
		return ans, err
	}
	ans, ferr := r.Fallback.Resolve(ctx, host, family)
	if ferr != nil {
		return ans, err
	}
	ans.Fallback = true
	return ans, nil
}

// EveryResolver joins the answers of all its servers (PublicResolver.ResolveEvery).
type EveryResolver interface {
	ResolveEvery(ctx context.Context, host, family string) (DNSAnswer, error)
}

// ResolveEvery is Resolve with the primary's servers joined, when it can join them.
func (r FallbackResolver) ResolveEvery(ctx context.Context, host, family string) (DNSAnswer, error) {
	if every, ok := r.Primary.(EveryResolver); ok {
		return FallbackResolver{Primary: everyOnly{every}, Fallback: r.Fallback}.Resolve(ctx, host, family)
	}
	return r.Resolve(ctx, host, family)
}

type everyOnly struct{ EveryResolver }

func (e everyOnly) Resolve(ctx context.Context, host, family string) (DNSAnswer, error) {
	return e.ResolveEvery(ctx, host, family)
}

// SystemResolver uses the host's resolver (--dns-check-resolvers=system, and the fallback).
type SystemResolver struct{ Resolver *net.Resolver }

func (r SystemResolver) Resolve(ctx context.Context, host, family string) (DNSAnswer, error) {
	res := r.Resolver
	if res == nil {
		res = net.DefaultResolver
	}
	network := "ip4"
	if family == "AAAA" {
		network = "ip6"
	}
	var ans DNSAnswer
	if cname, err := res.LookupCNAME(ctx, host); err == nil {
		if c := strings.TrimSuffix(strings.ToLower(cname), "."); c != "" && c != strings.ToLower(host) {
			ans.CNAMEs = []string{c}
		}
	}
	ips, err := res.LookupNetIP(ctx, network, host)
	var dnsErr *net.DNSError
	if err != nil {
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			// Go reports NXDOMAIN and "no such record" alike; both are negative answers.
			ans.NXDomain = len(ans.CNAMEs) == 0
			return ans, nil
		}
		return DNSAnswer{}, err
	}
	for _, ip := range ips {
		ans.Addrs = append(ans.Addrs, ip.Unmap())
	}
	return ans, nil
}
