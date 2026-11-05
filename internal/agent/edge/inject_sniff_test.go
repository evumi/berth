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
	cases := []struct {
		name   string
		policy []string
		want   bool
	}{
		{"no policy", nil, true},
		{"script-src self only", []string{"script-src 'self'"}, false},
		{"default-src self only", []string{"default-src 'self'"}, false},
		{"unrelated directive", []string{"img-src *"}, true},
		{"host with port", []string{"script-src https://cdn.evumi.test:443"}, true},
		{"host with other port", []string{"script-src https://cdn.evumi.test:8443"}, false},
		{"subdomain wildcard", []string{"script-src https://*.evumi.test"}, true},
		{"subdomain wildcard not bare", []string{"script-src https://*.other.test"}, false},
		{"http source admits https", []string{"script-src http://cdn.evumi.test"}, true},
		{"https source matches https script", []string{"script-src https://cdn.evumi.test"}, true},
		{"self is the page host only", []string{"script-src 'self'"}, false},
		{"data scheme only", []string{"script-src data:"}, false},
		{"unsafe-inline does not admit external", []string{"script-src 'unsafe-inline'"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := http.Header{}
			for _, p := range tc.policy {
				h.Add("Content-Security-Policy", p)
			}
			if got := cspAllows(h, testSnip, "app.example"); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCSPAllowsBadURL(t *testing.T) {
	bad := &analyticsSnippet{ScriptURL: "https://[::1", DataAPI: "https://api.evumi.test/e"}
	if cspAllows(http.Header{}, bad, "app.example") {
		t.Fatal("unparseable script URL allowed")
	}
}
