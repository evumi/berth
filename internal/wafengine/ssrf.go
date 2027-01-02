package wafengine

import (
	"encoding/hex"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/corazawaf/coraza/v3/experimental/plugins"
	"github.com/corazawaf/coraza/v3/experimental/plugins/plugintypes"
	"github.com/evumi/berth/internal/core"
	"golang.org/x/text/unicode/norm"
)

// SSRF rules (docs/WAF.md "URLs that point inside"). CRS looks for some of this with patterns
// (931100, 934110, 934120); these read a URL the way a client library does, so that another
// spelling of the same address is the same address. They only recognize: whether the application
// fetches the URL, where its DNS name leads and where a redirect goes is not in the request.

func init() {
	plugins.RegisterOperator("berthSSRF", func(o plugintypes.OperatorOptions) (plugintypes.Operator, error) {
		return ssrfOperator(o.Arguments), nil
	})
}

type ssrfOperator string

func (o ssrfOperator) Evaluate(_ plugintypes.TransactionState, value string) bool {
	return ssrfKind(value)&ssrfBits[string(o)] != 0
}

const (
	ssrfMetadata = 1 << iota
	ssrfPrivate
	ssrfEncoded
	ssrfScheme
	ssrfCallback
	ssrfInside // private, but not this computer's own address written plainly
)

var ssrfBits = map[string]int{"metadata": ssrfMetadata, "private": ssrfPrivate, "encoded": ssrfEncoded, "scheme": ssrfScheme, "callback": ssrfCallback, "inside": ssrfInside}

// oauthEndpoint are the paths an OAuth server reads a redirect address on (RFC 6749, 7591, 8414).
const oauthEndpoint = `(?i)^(?:/[a-z0-9._~-]+)*/(?:authorize|authorization|oauth2?/(?:auth|token|register|revoke|par)|connect/(?:token|register)|token|register)/?$`

// oauthRedirects names exactly the fields these requests carry the address in.
const oauthRedirects = `ARGS:/^(?:json\.)?redirect_uri(?:s\.[0-9]+)?$/`

// ssrfDirectives are the rules, as they record or as they refuse. One thing is let through: a
// command line tool signs in with http://localhost as its redirect address (RFC 8252), which the
// visitor's own browser opens and no server does. Only there: on an OAuth endpoint, by GET or
// POST, in the field for it, and only this computer's own address in its plain form. Another
// service inside, or the same field on another path, is recorded like any URL.
func ssrfDirectives(mode string) string {
	action := "pass"
	switch mode {
	case core.WAFSSRFOff:
		return ""
	case core.WAFSSRFBlock:
		action = "deny,status:403"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "SecRule %s \"@berthSSRF inside\" \"id:10905,phase:2,t:none,pass,nolog,setvar:tx.redirect_inside=1\"\n", oauthRedirects)
	fmt.Fprintf(&b, "SecRule REQUEST_METHOD \"@rx ^(?:GET|POST)$\" \"id:10906,phase:2,t:none,pass,nolog,chain\"\nSecRule REQUEST_FILENAME \"@rx %s\" \"t:none,chain\"\nSecRule &TX:redirect_inside \"@eq 0\" \"t:none,ctl:ruleRemoveTargetById=%d;%s\"\n",
		oauthEndpoint, core.WAFRuleSSRFPrivate, oauthRedirects)
	for _, r := range []struct {
		id   int
		kind string
	}{{core.WAFRuleSSRFMetadata, "metadata"}, {core.WAFRuleSSRFPrivate, "private"}, {core.WAFRuleSSRFEncoded, "encoded"}, {core.WAFRuleSSRFScheme, "scheme"}, {core.WAFRuleSSRFCallback, "callback"}} {
		fmt.Fprintf(&b, "SecRule ARGS \"@berthSSRF %s\" \"id:%d,phase:2,t:none,%s,nolog,tag:'attack-ssrf'\"\n", r.kind, r.id, action)
	}
	return b.String()
}

// The schemes a URL fetcher must not be talked into.
var ssrfSchemes = map[string]bool{"file": true, "gopher": true, "dict": true, "ldap": true, "ldaps": true, "tftp": true, "jar": true, "netdoc": true, "phar": true, "expect": true, "php": true, "glob": true}

var ssrfMetadataHosts = map[string]bool{"metadata": true, "metadata.google.internal": true, "metadata.goog": true, "instance-data": true, "instance-data.ec2.internal": true,
	"metadata.azure.com": true, "metadata.azure.internal": true, "metadata.tencentyun.com": true, "metadata.platformequinix.com": true}

// Services that exist to tell an attacker that a server called back.
var ssrfCallbackHosts = []string{"oast.pro", "oast.live", "oast.site", "oast.online", "oast.fun", "oast.me", "interact.sh", "burpcollaborator.net", "oastify.com", "dnslog.cn", "ceye.io", "bxss.me"}

// Names whose address is written in the name, or is the loopback address.
var ssrfWildcardDNS = []string{"nip.io", "sslip.io", "xip.io"}
var ssrfLoopbackDNS = []string{"localhost", "localtest.me", "lvh.me", "vcap.me", "lacolhost.com"}

func prefixes(ss ...string) (out []netip.Prefix) {
	for _, s := range ss {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

var (
	ssrfMetadataNets = prefixes("169.254.0.0/16", "fe80::/10", "168.63.129.16/32", "100.100.100.200/32", "192.0.0.192/32", "fd00:ec2::/32", "fd20:ce::254/128")
	ssrfPrivateNets  = prefixes("0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "172.16.0.0/12", "192.0.0.0/24", "192.168.0.0/16", "198.18.0.0/15",
		"224.0.0.0/4", "240.0.0.0/4", "::/127", "fc00::/7", "fec0::/10", "ff00::/8")
	nat64 = netip.MustParsePrefix("64:ff9b::/96")
)

func within(a netip.Addr, ps []netip.Prefix) bool {
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

func underDomain(host string, domains []string) bool {
	for _, d := range domains {
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

// ssrfKind says what a parameter's value is, when the whole value is a URL: text that merely
// mentions one (a prompt, a post) is not.
func ssrfKind(v string) int {
	kind := readSSRF(v)
	if kind&ssrfPrivate != 0 && (kind&ssrfEncoded != 0 || !plainLoopback.MatchString(v)) {
		kind |= ssrfInside
	}
	return kind
}

var plainLoopback = regexp.MustCompile(`^https?://(?:localhost|127\.0\.0\.1|\[::1\])(?::[0-9]{1,5})?(?:[/?][^\\]*)?$`)

func readSSRF(v string) int {
	if len(v) < 5 {
		return 0
	}
	// The host is at the start; what follows may be as long as the attacker likes.
	full := v
	v = strings.ToValidUTF8(v[:min(len(v), ssrfRead)], "")
	kind := urlKind(v)
	if kind == 0 && len(full) > ssrfRead && hostUnread(v) {
		return ssrfEncoded // http://aaaa…@10.0.0.1/: no honest URL has a host this far in
	}
	if kind == 0 {
		// http://x\@host: a browser's parser reads x, curl and others host.
		if scheme, rest, ok := strings.Cut(v, "://"); ok {
			if i := strings.IndexAny(rest, "/?#"); i >= 0 {
				rest = rest[:i]
			}
			if at := strings.LastIndexByte(rest, '@'); at >= 0 && strings.Contains(rest[:at], "\\") {
				kind = urlKind(scheme + "://" + rest[at+1:])
			}
		}
	}
	return kind
}

const ssrfRead = 4096 // how much of a value is read

// hostUnread reports that v, the start of a longer value, is a URL whose host has not ended yet.
func hostUnread(v string) bool {
	for range 2 {
		if d, err := url.PathUnescape(v[:strings.LastIndexByte(v+"%", '%')]); err == nil && strings.Contains(v, "%") {
			v = d
		}
	}
	scheme, rest, ok := strings.Cut(strings.TrimLeft(v, " \t\r\n"), ":")
	scheme = strings.ToLower(strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(scheme))
	if !ok && !strings.HasPrefix(v, "//") || ok && scheme != "http" && scheme != "https" && scheme != "ftp" && scheme != "ws" && scheme != "wss" && scheme != "url" {
		return false
	}
	if !ok {
		rest = v
	}
	rest = strings.TrimLeft(rest, "/\\")
	return !strings.ContainsAny(rest, "/\\?# ")
}

func urlKind(v string) int {
	scheme, host, ok := splitURL(v)
	for range 2 { // still encoded: once by the form, once or twice by the attacker
		if ok || !strings.Contains(v, "%") {
			break
		}
		d, err := url.PathUnescape(v)
		if err != nil {
			break
		}
		v = d
		scheme, host, ok = splitURL(v)
	}
	if !ok {
		return 0
	}
	if ssrfSchemes[scheme] {
		return ssrfScheme
	}
	if host == "" {
		return 0
	}
	a, plain, isAddr := readAddr(host)
	if isAddr && !plain && !strings.Contains(v, "://") && strings.Trim(host, "0123456789") == "" && len(host) < 9 {
		return 0 // //2024/01/02 is a path and "http:8080" a port
	}
	if !isAddr {
		switch {
		case ssrfMetadataHosts[host]:
			return ssrfMetadata
		case underDomain(host, ssrfCallbackHosts):
			return ssrfCallback
		case underDomain(host, ssrfLoopbackDNS):
			return ssrfPrivate
		}
		for _, d := range ssrfWildcardDNS {
			if rest, under := strings.CutSuffix(host, "."+d); under {
				if a, isAddr = addrInName(rest); isAddr {
					return addrKind(a)
				}
			}
		}
		return 0
	}
	kind := addrKind(a)
	if kind != 0 && !plain {
		// Nobody writes 10.0.0.1 as 167772161 by accident.
		kind |= ssrfEncoded
	}
	return kind
}

func addrKind(a netip.Addr) int {
	switch {
	case within(a, ssrfMetadataNets):
		return ssrfMetadata
	case within(a, ssrfPrivateNets):
		return ssrfPrivate
	}
	return 0
}

// splitURL reads the scheme and the host as lenient clients do: backslashes for slashes, one or
// three slashes, tabs and newlines inside, user names before an @.
func splitURL(v string) (scheme, host string, ok bool) {
	v = strings.TrimFunc(v, func(r rune) bool { return r <= ' ' || strings.ContainsRune("\"'<>", r) })
	if strings.ContainsAny(v, "\t\r\n") {
		v = strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(v)
	}
	i := strings.IndexAny(v, ":/\\ ")
	if i < 0 {
		return "", "", false
	}
	if v[i] == ':' {
		scheme, v = strings.ToLower(v[:i]), v[i+1:]
		// curl's url: prefix, and a URL inside another: jar:http://…
		if scheme == "url" || scheme == "view-source" {
			return splitURL(v)
		}
		if scheme == "jar" { // always another URL; "Jar: 2 kg of jam" is a shopping list
			inner, _, ok := splitURL(v)
			return scheme, "", ok && inner != ""
		}
		if ssrfSchemes[scheme] && (strings.HasPrefix(v, "/") || strings.HasPrefix(v, "\\")) {
			return scheme, "", true
		}
		if scheme != "http" && scheme != "https" && scheme != "ftp" && scheme != "ws" && scheme != "wss" {
			return "", "", false
		}
	} else if i != 0 || len(v) < 2 || v[1] != '/' && v[1] != '\\' {
		return "", "", false // "//host/path" has no scheme of its own; a path has one slash
	}
	v = strings.TrimLeft(v, "/\\")
	if i := strings.IndexAny(v, "/\\?#"); i >= 0 {
		v = v[:i]
	}
	if i := strings.LastIndexByte(v, '@'); i >= 0 {
		v = v[i+1:]
	}
	if strings.ContainsAny(v, " ") {
		return "", "", false
	}
	if strings.Contains(v, "%") {
		if d, err := url.PathUnescape(v); err == nil {
			v = d
		}
	}
	if strings.HasPrefix(v, "[") {
		end := strings.IndexByte(v, ']')
		if end < 0 {
			return "", "", false
		}
		return scheme, strings.ToLower(v[1:end]), true
	}
	if h, port, found := strings.Cut(v, ":"); found {
		if _, err := strconv.ParseUint(port, 10, 32); err != nil && port != "" {
			return "", "", false
		}
		v = h
	}
	return scheme, strings.TrimSuffix(strings.ToLower(narrow(v)), "."), true
}

// narrow folds the look-alikes that IDNA turns into ASCII: full-width, circled, raised and
// mathematical characters, and the ideographic full stops.
func narrow(s string) string {
	ascii := true
	for i := 0; i < len(s) && ascii; i++ {
		ascii = s[i] < 0x80
	}
	if ascii {
		return s
	}
	return strings.Map(func(r rune) rune {
		switch r {
		case 0x3002, 0xff61:
			return '.'
		case 0x00ad, 0x200b, 0x2060, 0xfeff:
			return -1
		}
		return r
	}, norm.NFKC.String(s))
}

// readAddr reads a host that is an address in any form inet_aton or an IPv6 parser takes. plain:
// it is written the usual way.
func readAddr(h string) (a netip.Addr, plain, ok bool) {
	if p, err := netip.ParseAddr(h); err == nil {
		p = p.WithZone("")
		if u := p.Unmap(); u != p {
			return u, false, true
		}
		if p.Is6() && (nat64.Contains(p) || p.As16()[0] == 0 && p.As16()[1] == 0 && !p.IsLoopback() && !p.IsUnspecified()) {
			b := p.As16() // NAT64, or the old IPv4-compatible form
			return netip.AddrFrom4([4]byte(b[12:])), false, true
		}
		if b := p.As16(); p.Is6() && b[0] == 0x20 && b[1] == 0x02 { // 6to4
			if v4 := netip.AddrFrom4([4]byte(b[2:6])); addrKind(v4) != 0 {
				return v4, false, true
			}
		}
		return p, true, true
	}
	parts := strings.Split(h, ".")
	if len(parts) > 4 {
		return netip.Addr{}, false, false
	}
	var n uint64
	for i, p := range parts {
		x, err := strconv.ParseUint(atonDigits(p), 0, 64)
		last := i == len(parts)-1
		switch {
		case p == "" || err != nil || strings.ContainsAny(p, "_+"):
			return netip.Addr{}, false, false
		case !last && x > 255:
			return netip.Addr{}, false, false
		case last:
			rest := uint(8 * (4 - i))
			if x >= 1<<rest {
				return netip.Addr{}, false, false
			}
			n = n<<rest | x
		default:
			n = n<<8 | x
		}
	}
	return netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}), false, true
}

// atonDigits keeps strconv's 0b and 0o prefixes out: 0x is hex, a leading 0 octal, as in C.
func atonDigits(p string) string {
	if len(p) > 1 && p[0] == '0' && (p[1] == 'b' || p[1] == 'o') {
		return ""
	}
	return p
}

// addrInName reads the address of a wildcard DNS name: app.10.0.0.1, 10-0-0-1, 0a000001.
func addrInName(s string) (netip.Addr, bool) {
	labels := strings.Split(s, ".")
	if n := len(labels); n >= 4 {
		if a, err := netip.ParseAddr(strings.Join(labels[n-4:], ".")); err == nil {
			return a, true
		}
	}
	last := labels[len(labels)-1]
	if f := strings.Split(last, "-"); len(f) >= 4 {
		if a, err := netip.ParseAddr(strings.Join(f[len(f)-4:], ".")); err == nil {
			return a, true
		}
	}
	if b, err := hex.DecodeString(last); err == nil && len(b) == 4 {
		return netip.AddrFrom4([4]byte(b)), true
	}
	return netip.Addr{}, false
}
