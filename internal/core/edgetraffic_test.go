package core

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"testing"
)

func TestHLLAccuracyAndUnion(t *testing.T) {
	hash := func(i int) uint64 {
		sum := sha256.Sum256([]byte(fmt.Sprintf("visitor-%d", i)))
		return binary.BigEndian.Uint64(sum[:8])
	}
	var a, b []byte
	for i := 0; i < 800; i++ {
		a = AddHLL(a, hash(i))
	}
	for i := 400; i < 1200; i++ {
		b = AddHLL(b, hash(i))
	}
	merged := MergeHLL(append([]byte(nil), a...), b)
	est := EstimateHLL(merged)
	relErr := math.Abs(float64(est-1200)) / 1200.0
	if relErr > 0.12 {
		t.Fatalf("merged HLL estimate %d too far from 1200 (relErr=%.3f)", est, relErr)
	}
	if EstimateHLL(nil) != 0 {
		t.Fatalf("empty HLL must estimate 0, got %d", EstimateHLL(nil))
	}
}

func TestNormalizeVisitorIP(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"203.0.113.10", "203.0.113.10"},
		{"::ffff:203.0.113.10", "203.0.113.10"},
		{"2001:db8:abcd:0012:1111:2222:3333:4444", "2001:db8:abcd:12::"},
		{"2001:db8:abcd:0012:aaaa:bbbb:cccc:dddd", "2001:db8:abcd:12::"},
		{"2001:db8:abcd:0013::1", "2001:db8:abcd:13::"},
		{"", ""},
	}
	for _, tc := range tests {
		if got := NormalizeVisitorIP(tc.in); got != tc.want {
			t.Errorf("NormalizeVisitorIP(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeTrafficRoute(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"/", "/"},
		{"/pricing", "/pricing"},
		{"/docs/getting-started", "/docs/getting-started"},
		{"/docs/v1..v2", "/docs/v1..v2"},
		{"/users/42", "/users/:id"},
		{"/users/123456/profile", "/users/:id/profile"},
		{"/orders/550e8400-e29b-41d4-a716-446655440000", "/orders/:id"},
		{"/commits/deadbeef1234", "/commits/:id"},
		{"/posts/this-is-a-very-long-opaque-slug-token-exceeding-24-bytes", "/posts/:id"},
		{"/invoices/inv12345", "/invoices/:id"},
		{"/releases/v20261208", "/releases/:id"},
		{"/blog/deadbeef", "/blog/deadbeef"}, // no digits -> not hex ID
		{"/docs/v2", "/docs/v2"},
	}
	for _, tc := range tests {
		if got := NormalizeTrafficRoute(tc.in); got != tc.want {
			t.Errorf("NormalizeTrafficRoute(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMergeEdgeTrafficCountsWithOtherConservation(t *testing.T) {
	var a, b []EdgeTrafficCount
	for i := 0; i < 8; i++ {
		a = append(a, EdgeTrafficCount{Key: fmt.Sprintf("/p%d", i), Count: int64(10 - i)})
	}
	for i := 4; i < 12; i++ {
		b = append(b, EdgeTrafficCount{Key: fmt.Sprintf("/p%d", i), Count: 3})
	}
	merged, other := MergeEdgeTrafficCountsWithOther(a, b, 5, 7, 5)
	if len(merged) != 5 {
		t.Fatalf("expected 5 entries, got %d", len(merged))
	}
	wantTotal := int64(5 + 7)
	for _, it := range a {
		wantTotal += it.Count
	}
	for _, it := range b {
		wantTotal += it.Count
	}
	gotTotal := other
	for _, it := range merged {
		gotTotal += it.Count
	}
	if gotTotal != wantTotal {
		t.Fatalf("conservation violated: sum(top)+other=%d, want %d", gotTotal, wantTotal)
	}
}

func TestNormalizeEdgeRedirect(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		target  string
		code    int
		wantSrc string
		wantDst string
		wantCod int
		wantErr bool
	}{
		{name: "default 301 normalized path", src: "/old-pricing/", target: "/pricing", code: 0, wantSrc: "/old-pricing", wantDst: "/pricing", wantCod: 301},
		{name: "collapse double slash", src: "//blog//old/", target: "/blog/new?utm=1", code: 302, wantSrc: "/blog/old", wantDst: "/blog/new?utm=1", wantCod: 302},
		{name: "external https url", src: "/docs", target: "https://docs.example.com/start", code: 308, wantSrc: "/docs", wantDst: "https://docs.example.com/start", wantCod: 308},
		{name: "root redirect", src: "/", target: "/app", code: 307, wantSrc: "/", wantDst: "/app", wantCod: 307},
		{name: "missing leading slash", src: "old", target: "/new", code: 301, wantErr: true},
		{name: "query in source", src: "/old?a=1", target: "/new", code: 301, wantErr: true},
		{name: "internal berth prefix", src: "/_berth/login", target: "/login", code: 301, wantErr: true},
		{name: "protocol relative target", src: "/old", target: "//evil.example/phish", code: 301, wantErr: true},
		{name: "javascript scheme", src: "/old", target: "javascript:alert(1)", code: 301, wantErr: true},
		{name: "self loop", src: "/same/", target: "/same", code: 301, wantErr: true},
		{name: "invalid status code", src: "/old", target: "/new", code: 200, wantErr: true},
		{name: "header injection crlf", src: "/old", target: "/new\r\nX-Injected: 1", code: 301, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			src, dst, code, err := NormalizeEdgeRedirect(tc.src, tc.target, tc.code)
			if tc.wantErr {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("expected ErrInvalid, got err=%v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if src != tc.wantSrc || dst != tc.wantDst || code != tc.wantCod {
				t.Fatalf("got (%q, %q, %d), want (%q, %q, %d)", src, dst, code, tc.wantSrc, tc.wantDst, tc.wantCod)
			}
		})
	}
}

func TestCheckEdgeRedirectLoop(t *testing.T) {
	existing := []EdgeRedirect{
		{SourcePath: "/a", TargetURL: "/b"},
		{SourcePath: "/b", TargetURL: "/c"},
	}
	if err := CheckEdgeRedirectLoop(existing, "/c", "/a"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected loop error for /c -> /a, got %v", err)
	}
	if err := CheckEdgeRedirectLoop(existing, "/c", "/d"); err != nil {
		t.Fatalf("unexpected error for acyclic chain: %v", err)
	}
	if err := CheckEdgeRedirectLoop(existing, "/c", "https://example.com/a"); err != nil {
		t.Fatalf("external target should not be flagged as local loop: %v", err)
	}

	// Forward-order chain insertion must not bypass EdgeRedirectMaxHops.
	var chain []EdgeRedirect
	for i := 1; i <= EdgeRedirectMaxHops; i++ {
		src := fmt.Sprintf("/p%d", i)
		dst := fmt.Sprintf("/p%d", i+1)
		if err := CheckEdgeRedirectLoop(chain, src, dst); err != nil {
			t.Fatalf("hop %d should be allowed, got %v", i, err)
		}
		chain = append(chain, EdgeRedirect{SourcePath: src, TargetURL: dst})
	}
	if err := CheckEdgeRedirectLoop(chain, fmt.Sprintf("/p%d", EdgeRedirectMaxHops+1), fmt.Sprintf("/p%d", EdgeRedirectMaxHops+2)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected max-hops error on hop %d, got %v", EdgeRedirectMaxHops+1, err)
	}

	// Standalone NormalizeEdgeRedirect rejects /\evil.com and self-redirects with query/fragment.
	for _, bad := range []struct{ src, dst string }{
		{"/a", `/\evil.com`},
		{"/a", "/a?x=1"},
		{"/a", "/a#top"},
	} {
		if _, _, _, err := NormalizeEdgeRedirect(bad.src, bad.dst, 301); !errors.Is(err, ErrInvalid) {
			t.Fatalf("NormalizeEdgeRedirect(%q, %q) = %v, want ErrInvalid", bad.src, bad.dst, err)
		}
	}

	// SatAddInt64 prevents signed overflow wraparound.
	if got := SatAddInt64(math.MaxInt64-5, 100); got != math.MaxInt64 {
		t.Fatalf("SatAddInt64 overflow = %d, want MaxInt64", got)
	}
}

func TestCanonicalTrafficHostAndExtractReferrerHost(t *testing.T) {
	canonCases := []struct {
		in   string
		want string
	}{
		{"fluxaipro.art", "fluxaipro.art"},
		{"WWW.FluxAIPro.art.:443", "fluxaipro.art"},
		{"fluxaipro.art..", "fluxaipro.art"},
		{"www.google.com", "google.com"},
		{"www.bing.com:8443", "bing.com"},
		{"preview.fluxaipro.art", "preview.fluxaipro.art"},
		{"weixin110.qq.com", "weixin110.qq.com"},
		{"www.com", "www.com"},
		{"www.com..", "www.com"},
		{"www.co.uk", "www.co.uk"},
		{"www.com.cn", "www.com.cn"},
		{"www.github.io", "www.github.io"},
		{"www.sub.co.uk", "sub.co.uk"},
		{"münchen.de", "xn--mnchen-3ya.de"},
		{"www.münchen.de", "xn--mnchen-3ya.de"},
		{"[::1]:443", "::1"},
		{"[::1]", "::1"},
		{"2001:DB8::1", "2001:db8::1"},
		{"", ""},
		{"   ", ""},
		{"..", ""},
		{"foo:bar", ""},
		{"a'b(c);d=e", ""},
		{"-bad.example.com", ""},
		{"bad..example.com", ""},
		{"bad\xffhost.example", ""},
		{"evil\nhost.example", ""},
	}
	for _, tc := range canonCases {
		if got := CanonicalTrafficHost(tc.in); got != tc.want {
			t.Errorf("CanonicalTrafficHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	selfHosts := map[string]struct{}{
		"fluxaipro.art":         {},
		"preview.fluxaipro.art": {},
		"xn--mnchen-3ya.de":     {},
	}
	refCases := []struct {
		name        string
		referer     string
		currentHost string
		want        string
	}{
		{"empty", "", "fluxaipro.art", "(direct)"},
		{"non-http scheme", "android-app://com.tencent.mm/", "fluxaipro.art", "(direct)"},
		{"same host", "https://fluxaipro.art/pricing", "fluxaipro.art", "(direct)"},
		{"www to apex self-referrer", "https://www.fluxaipro.art/pricing", "fluxaipro.art", "(direct)"},
		{"apex to www self-referrer", "https://fluxaipro.art/pricing", "www.fluxaipro.art", "(direct)"},
		{"uppercase and port self-referrer", "HTTPS://WWW.FLUXAIPRO.ART:8443/home?x=1", "fluxaipro.art:443", "(direct)"},
		{"multi trailing dot self-referrer", "https://fluxaipro.art../home", "fluxaipro.art", "(direct)"},
		{"idn unicode self-referrer matches punycode", "https://münchen.de/about", "fluxaipro.art", "(direct)"},
		{"preview sibling domain self-referrer", "https://preview.fluxaipro.art/draft", "fluxaipro.art", "(direct)"},
		{"external www normalized", "https://www.bing.com/search?q=flux", "fluxaipro.art", "bing.com"},
		{"external google www normalized", "https://WWW.GOOGLE.COM:443/", "fluxaipro.art", "google.com"},
		{"external multi-part public suffix preserved", "https://www.co.uk/news", "fluxaipro.art", "www.co.uk"},
		{"external wechat preserved", "https://weixin110.qq.com/cgi-bin/mmspamsupport-bin/newredirectconfirmcgi", "fluxaipro.art", "weixin110.qq.com"},
		{"external duckduckgo preserved", "https://duckduckgo.com/", "fluxaipro.art", "duckduckgo.com"},
		{"userinfo stripped cleanly", "https://user:pass@www.example.org/page", "fluxaipro.art", "example.org"},
		{"junk dotdot host rejected", "https://../", "fluxaipro.art", "(direct)"},
		{"junk sub-delim host rejected", "https://a'b(c);d=e/", "fluxaipro.art", "(direct)"},
		{"invalid utf8", "https://bad\xff.example/", "fluxaipro.art", "(direct)"},
	}
	for _, tc := range refCases {
		if got := ExtractReferrerHost(tc.referer, tc.currentHost, selfHosts); got != tc.want {
			t.Errorf("%s: ExtractReferrerHost(%q, %q) = %q, want %q", tc.name, tc.referer, tc.currentHost, got, tc.want)
		}
	}
}

func TestEdgeTrafficHotPathAllocsAndEdgeCases(t *testing.T) {
	// Edge cases for NormalizeTrafficRoute (trailing slash, leading non-slash, multiple dynamic segments)
	for _, tc := range []struct{ in, want string }{
		{"", "/"},
		{"/", "/"},
		{"no-slash", "no-slash"},
		{"/42", "/:id"},
		{"/users/42/", "/users/:id/"},
		{"/a/123/b/456/c", "/a/:id/b/:id/c"},
		{"/static//empty", "/static//empty"},
	} {
		if got := NormalizeTrafficRoute(tc.in); got != tc.want {
			t.Errorf("NormalizeTrafficRoute(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if allocs := testing.AllocsPerRun(100, func() {
		_ = NormalizeTrafficRoute("/docs/getting-started/overview")
		_ = CanonicalTrafficHost("fluxaipro.art")
	}); allocs != 0 {
		t.Fatalf("expected 0 allocs for static NormalizeTrafficRoute and canonical host, got %.1f", allocs)
	}
}
