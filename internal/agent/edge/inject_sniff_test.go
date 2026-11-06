package edge

import (
	"net/http"
	"strings"
	"testing"
)

func TestTrackerSniff(t *testing.T) {
	cases := []struct {
		in    string
		found int64 // offset of the tracker's '<', -1 none
	}{
		{`<script data-domain="x"></script>`, 0},
		{`<p><script src=a data-domain=b></script>`, 3},
		{"<SCRIPT\tDATA-DOMAIN>", 0},
		{`<meta name="evumi-site" content="x">`, 0},
		{`<head><meta name="description" content="x"><meta name='evumi-site'></head>`, 43},
		{`<meta name="other">`, -1},
		{`<script src="a.js"></script>`, -1},
		{`<scripts data-domain="x"></scripts>`, -1},
		{`<script data-domain`, -1},
		{`<script` + strings.Repeat(" a", 3000) + ` data-domain>`, -1},
	}
	for _, tc := range cases {
		for _, chunk := range []int{1, 2, 3, 5, 64, 1 << 12} {
			sn := newTrackerSniff()
			for rest := tc.in; rest != ""; {
				k := min(chunk, len(rest))
				sn.write([]byte(rest[:k]))
				rest = rest[k:]
			}
			if sn.found != tc.found {
				t.Fatalf("%.40q in chunks of %d: found %d, want %d", tc.in, chunk, sn.found, tc.found)
			}
		}
	}
}

func TestTrackerSniffBefore(t *testing.T) {
	sn := newTrackerSniff()
	sn.write([]byte(`<p></p><script data-domain="x"></script>`))
	if !sn.before(9) || sn.before(3) {
		t.Fatalf("before: found %d", sn.found)
	}
	if none := newTrackerSniff(); none.before(1 << 40) {
		t.Fatal("no tracker reported before")
	}
}

func TestCSPAllows(t *testing.T) {
	// The policy of a real site: its own scripts by nonce and an allowlist of third parties.
	strict := "default-src 'self'; script-src 'self' 'nonce-abc' https://*.stripe.com; connect-src 'self' https:; frame-ancestors 'none'"
	cases := []struct {
		name   string
		scheme string
		policy []string
		want   bool
	}{
		{"no policy", "https", nil, true},
		{"script-src self", "https", []string{"script-src 'self'"}, true},
		{"default-src self", "https", []string{"default-src 'self'"}, true},
		{"nonce and allowlist with self", "https", []string{strict}, true},
		{"unrelated directive", "https", []string{"img-src *"}, true},
		{"page host source", "https", []string{"script-src https://app.example"}, true},
		{"page host over http admits https", "https", []string{"script-src http://app.example"}, true},
		{"https source refuses an http page", "http", []string{"script-src https://app.example"}, false},
		{"page host on another port", "https", []string{"script-src https://app.example:8443"}, false},
		{"subdomain wildcard", "https", []string{"script-src https://*.example"}, true},
		{"other host only", "https", []string{"script-src https://cdn.evumi.test"}, false},
		{"nonce only", "https", []string{"script-src 'nonce-abc' 'strict-dynamic'"}, false},
		{"connect-src none", "https", []string{"connect-src 'none'"}, false},
		{"second policy refuses", "https", []string{"script-src 'self'", "default-src 'none'"}, false},
		{"unsafe-inline does not admit a file", "https", []string{"script-src 'unsafe-inline'"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for _, p := range tc.policy {
				h.Add("Content-Security-Policy", p)
			}
			if got := cspAllowsFirstParty(h, tc.scheme, "app.example"); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
