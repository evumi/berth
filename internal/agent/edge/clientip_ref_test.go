package edge

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// refResolveClientIP and refClientIP are the implementations from before the trusted CIDRs
// were parsed once and the chain was scanned instead of split. They stay here as the reference
// the new code must match byte for byte.
func refResolveClientIP(r *http.Request, c core.WAFClientIP) (string, bool) {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remote = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(remote)
	if err != nil {
		return "", false
	}
	peer = peer.Unmap()
	if !peer.IsLoopback() {
		return peer.String(), false
	}
	chain := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	if len(chain) > 0 {
		if a, e := netip.ParseAddr(strings.TrimSpace(chain[len(chain)-1])); e == nil {
			peer = a.Unmap()
		} else {
			return peer.String(), false
		}
	}
	trusted := func(a netip.Addr) bool {
		for _, s := range c.TrustedCIDRs {
			p, e := netip.ParsePrefix(s)
			if e == nil && p.Contains(a) {
				return true
			}
		}
		return false
	}
	if c.Mode == "direct" || !trusted(peer) {
		return peer.String(), false
	}
	header := c.Header
	if c.Mode == "cloudflare" {
		header = "CF-Connecting-IP"
	}
	value := r.Header.Get(header)
	if header == "X-Forwarded-For" {
		for _, c := range slices.Backward(chain) {
			a, e := netip.ParseAddr(strings.TrimSpace(c))
			if e != nil {
				return peer.String(), false
			}
			a = a.Unmap()
			if !trusted(a) {
				return a.String(), false
			}
		}
		return peer.String(), false
	}
	if len(r.Header.Values(header)) != 1 {
		return peer.String(), false
	}
	if a, e := netip.ParseAddr(strings.TrimSpace(value)); e == nil {
		return a.Unmap().String(), c.Mode == "cloudflare"
	}
	return peer.String(), false
}

// refClientIP is Server.clientIP as it was, with the policy chosen from raw configuration.
func refClientIP(r *http.Request, platform, waf, geo *core.WAFClientIP) (client netip.Addr, cloudflare, ok bool) {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(peer)
	if err != nil || (addr.IsLoopback() && r.Header.Get("X-Forwarded-For") == "") {
		return netip.Addr{}, false, false
	}
	policy := core.WAFClientIP{Mode: "direct"}
	if platform != nil {
		policy = *platform
	} else if waf != nil {
		policy = *waf
	} else if geo != nil {
		policy = *geo
	}
	ranges := cloudflareClientIP
	if policy.Mode == "cloudflare" && len(policy.TrustedCIDRs) > 0 {
		ranges = policy
	}
	ip, cloudflare := refResolveClientIP(r, ranges)
	if !cloudflare {
		if policy.Mode == "cloudflare" {
			policy = core.WAFClientIP{Mode: "direct"}
		}
		ip, _ = refResolveClientIP(r, policy)
	}
	client, err = netip.ParseAddr(ip)
	if err != nil || (addr.IsLoopback() && client.IsLoopback()) {
		return netip.Addr{}, false, false
	}
	return client, cloudflare, true
}

var refPolicies = []core.WAFClientIP{
	{Mode: "direct"},
	{Mode: "direct", TrustedCIDRs: []string{"192.0.2.0/24"}},
	{Mode: "cloudflare"},
	{Mode: "cloudflare", TrustedCIDRs: []string{}},
	{Mode: "cloudflare", TrustedCIDRs: []string{"192.0.2.0/24", "2001:db8::/32"}},
	{Mode: "cloudflare", TrustedCIDRs: []string{"not-a-prefix", "192.0.2.0/24"}},
	{Mode: "cloudflare", TrustedCIDRs: []string{"not-a-prefix"}}, // listed, none parse
	{Mode: "cloudflare", TrustedCIDRs: []string{"173.245.48.0/20"}},
	{Mode: "cloudflare", Header: "X-Real-IP", TrustedCIDRs: []string{"192.0.2.0/24"}},
	{Mode: "custom", Header: "X-Real-IP", TrustedCIDRs: []string{"192.0.2.0/24", "2001:db8::/32"}},
	{Mode: "custom", Header: "True-Client-IP", TrustedCIDRs: []string{"192.0.2.0/24", "::1/128", "10.0.0.0/8"}},
	{Mode: "custom", Header: "Fastly-Client-IP", TrustedCIDRs: []string{"192.0.2.0/24", "garbage", "198.51.100.0/24"}},
	{Mode: "custom", Header: "X-Forwarded-For", TrustedCIDRs: []string{"192.0.2.0/24", "2001:db8::/32"}},
	{Mode: "custom", Header: "X-Forwarded-For", TrustedCIDRs: []string{"192.0.2.0/24", "198.51.100.0/24", "127.0.0.0/8"}},
	{Mode: "custom", Header: "X-Forwarded-For"},                                         // no CIDRs: nothing trusted
	{Mode: "custom", Header: "x-forwarded-for", TrustedCIDRs: []string{"192.0.2.0/24"}}, // invalid, not canonical
	{Mode: "custom", Header: "x-real-ip", TrustedCIDRs: []string{"192.0.2.0/24"}},       // invalid, not canonical
	{Mode: "custom", Header: "", TrustedCIDRs: []string{"192.0.2.0/24"}},                // invalid
	{Mode: "", Header: "X-Real-IP", TrustedCIDRs: []string{"192.0.2.0/24"}},             // invalid
	{Mode: "bogus", Header: "X-Forwarded-For", TrustedCIDRs: []string{"192.0.2.0/24"}},  // invalid
}

var refRemotes = []string{
	"127.0.0.1:50000", "127.0.0.1", "[::1]:50000", "::1", "[::ffff:127.0.0.1]:1", "127.8.9.10:2",
	"198.51.100.1:5", "192.0.2.7:9", "173.245.48.1:5", "[2606:4700::1]:5", "[2001:db8::7]:5",
	"[::ffff:192.0.2.7]:5", "[fe80::1%eth0]:5", "garbage", "", "999.1.1.1:80", ":80",
}

var refXFF = [][]string{
	nil, {""}, {"203.0.113.4"}, {"::1"}, {"127.0.0.1"}, {"192.0.2.1"}, {"192.0.2.1, 192.0.2.2"},
	{"203.0.113.4, 192.0.2.2, 192.0.2.1"}, {"203.0.113.4, 198.51.100.1, 192.0.2.1"},
	{"198.51.100.1, 203.0.113.4"}, {"bad, 192.0.2.1"}, {"192.0.2.1, bad"}, {"192.0.2.1,,192.0.2.2"},
	{"192.0.2.1, 203.0.113.4, bad, 192.0.2.2"}, {"  192.0.2.1  ,\t192.0.2.2 "}, {","}, {" "},
	{"::ffff:192.0.2.1"}, {"203.0.113.4, ::ffff:192.0.2.1"}, {"::ffff:203.0.113.4, 192.0.2.1"},
	{"2001:db8::5"}, {"2606:4700::1"}, {"173.245.48.1"}, {"203.0.113.4, 173.245.48.1"},
	{"2001:db8::1, 2001:db8::2"}, {"fe80::1%eth0"}, {"192.0.2.1", "203.0.113.4"}, // two header lines
	{"10.0.0.1, 192.0.2.1"}, {"127.0.0.1, 192.0.2.1"}, {"192.0.2.1, 127.0.0.1"},
}

var refSingle = [][]string{nil, {""}, {"203.0.113.4"}, {"::ffff:203.0.113.4"}, {"2001:db8::9"}, {"bad"}, {" 203.0.113.4 "}, {"203.0.113.4", "198.51.100.9"}, {"192.0.2.1"}}

func refRequests() []*http.Request {
	var out []*http.Request
	for _, remote := range refRemotes {
		for _, xff := range refXFF {
			for _, cf := range refSingle {
				for _, other := range [][]string{nil, {"203.0.113.77"}, {"bad"}} {
					r := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
					r.RemoteAddr = remote
					for _, v := range xff {
						r.Header.Add("X-Forwarded-For", v)
					}
					for _, v := range cf {
						r.Header.Add("CF-Connecting-IP", v)
					}
					for _, name := range []string{"X-Real-IP", "True-Client-IP", "Fastly-Client-IP"} {
						for _, v := range other {
							r.Header.Add(name, v)
						}
					}
					out = append(out, r)
				}
			}
		}
	}
	return out
}

func TestResolveClientIPMatchesReference(t *testing.T) {
	reqs := refRequests()
	n := 0
	for pi, c := range refPolicies {
		p := newClientPolicy(c)
		for _, r := range reqs {
			wantIP, wantCF := refResolveClientIP(r, c)
			gotIP, gotCF := resolveClientIP(r, &p)
			if gotIP != wantIP || gotCF != wantCF {
				t.Fatalf("policy %d %+v remote %q headers %v: got (%q,%v) want (%q,%v)", pi, c, r.RemoteAddr, r.Header, gotIP, gotCF, wantIP, wantCF)
			}
			if a, cf := resolveAddr(r, &p); (a.IsValid() && a.String() != wantIP) || (!a.IsValid() && wantIP != "") || cf != wantCF {
				t.Fatalf("policy %d resolveAddr (%v,%v) want (%q,%v)", pi, a, cf, wantIP, wantCF)
			}
			n++
		}
	}
	t.Logf("%d (policy, request) pairs compared", n)
}

func TestBuiltInCloudflareRangesMatchReference(t *testing.T) {
	p := newClientPolicy(cloudflareClientIP)
	for _, r := range refRequests() {
		wantIP, wantCF := refResolveClientIP(r, cloudflareClientIP)
		if gotIP, gotCF := resolveClientIP(r, &p); gotIP != wantIP || gotCF != wantCF {
			t.Fatalf("remote %q headers %v: got (%q,%v) want (%q,%v)", r.RemoteAddr, r.Header, gotIP, gotCF, wantIP, wantCF)
		}
	}
}

// Server.clientIP picks the platform policy, else the WAF's, else the geo profile's, else
// direct; every combination of those must give the reference's answer.
func TestServerClientIPMatchesReference(t *testing.T) {
	s := New(Config{})
	reqs := refRequests()
	// A coarser walk over the request set keeps the three-way policy product affordable.
	var sample []*http.Request
	for i, r := range reqs {
		if i%7 == 0 {
			sample = append(sample, r)
		}
	}
	opts := []*core.WAFClientIP{nil}
	for i := range refPolicies {
		opts = append(opts, &refPolicies[i])
	}
	cases := 0
	for _, platform := range opts {
		for _, waf := range opts {
			for _, geo := range opts {
				if (platform != nil && waf != nil && geo != nil) && cases%3 != 0 {
					continue
				}
				e := &hostEntry{}
				if platform != nil {
					v := newClientPolicy(*platform)
					e.clientIP = &v
				}
				if waf != nil {
					e.waf = &core.WAFProfile{ClientIP: *waf}
					e.wafIP = newClientPolicy(*waf)
				}
				if geo != nil {
					e.geo = &geoPolicy{clientIP: newClientPolicy(*geo)}
				}
				cases++
				for _, r := range sample {
					wc, wcf, wok := refClientIP(r, platform, waf, geo)
					gc, gcf, gok := s.clientIP(r, e)
					if gc != wc || gcf != wcf || gok != wok {
						t.Fatalf("platform %+v waf %+v geo %+v remote %q headers %v: got (%v,%v,%v) want (%v,%v,%v)", platform, waf, geo, r.RemoteAddr, r.Header, gc, gcf, gok, wc, wcf, wok)
					}
				}
			}
		}
	}
	t.Logf("%d policy combinations", cases)
}

// Trusted CIDRs that do not parse are skipped when the policy is built, as the per-request
// parse skipped them, and decodeGeo and the platform policy still reject them up front.
func TestClientPolicySkipsInvalidCIDRs(t *testing.T) {
	p := newClientPolicy(core.WAFClientIP{Mode: "custom", Header: "X-Real-IP", TrustedCIDRs: []string{"x", "192.0.2.0/24", "", "10.0.0.0/33"}})
	if len(p.trusted) != 1 || p.cidrs != 4 {
		t.Fatalf("%+v", p)
	}
	for _, c := range []core.WAFClientIP{{Mode: "custom", Header: "X-Real-IP", TrustedCIDRs: []string{"x"}}, {Mode: "direct", TrustedCIDRs: []string{"0.0.0.0/0"}}} {
		if c.Validate() == nil {
			t.Fatalf("%+v validates", c)
		}
	}
}

func BenchmarkResolveClientIP(b *testing.B) {
	r := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Set("X-Forwarded-For", "203.0.113.4, 192.0.2.2, 192.0.2.1")
	c := core.WAFClientIP{Mode: "custom", Header: "X-Forwarded-For", TrustedCIDRs: []string{"192.0.2.0/24"}}
	p := newClientPolicy(c)
	b.Run("reference", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			refResolveClientIP(r, c)
		}
	})
	b.Run("parsed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			resolveClientIP(r, &p)
		}
	})
}
