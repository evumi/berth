package staticbundle

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func BenchmarkStaticBundleRuleMatch(b *testing.B) {
	var redLines []string
	for i := 0; i < 40; i++ {
		redLines = append(redLines, fmt.Sprintf("/legacy/v%d/page /v2/page-%d 301", i, i))
	}
	for i := 0; i < 40; i++ {
		redLines = append(redLines, fmt.Sprintf("/blog/%d/:year/:slug /posts/%d/:year/:slug 302", i, i))
	}
	for i := 0; i < 30; i++ {
		redLines = append(redLines, fmt.Sprintf("/docs/v%d/* /guides/v%d/:splat 308", i, i))
	}
	redLines = append(redLines, "/app/* /index.html 200")
	redirects, err := ParseRedirects([]byte(strings.Join(redLines, "\n")))
	if err != nil {
		b.Fatal(err)
	}

	var hdrLines []string
	for i := 0; i < 33; i++ {
		hdrLines = append(hdrLines, fmt.Sprintf("/section-%d/*\n  X-Section: s%d\n  Cache-Control: public, max-age=600", i, i))
	}
	for i := 0; i < 33; i++ {
		hdrLines = append(hdrLines, fmt.Sprintf("/api/v%d/:resource/item\n  X-Resource-Ver: v%d", i, i))
	}
	for i := 0; i < 33; i++ {
		hdrLines = append(hdrLines, fmt.Sprintf("/assets/bundle-%d/*.js\n  Cache-Control: public, max-age=31536000, immutable", i))
	}
	hdrLines = append(hdrLines, "/assets/*.js\n  X-Content-Type-Options: nosniff\n  Cache-Control: public, max-age=31536000, immutable")
	headers, err := ParseHeaders([]byte(strings.Join(hdrLines, "\n")))
	if err != nil {
		b.Fatal(err)
	}

	hdr := make(http.Header, 8)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, target, matched := EvaluateRedirects(redirects, "/app/dashboard/settings", false)
		if !matched || target != "/index.html" {
			b.Fatalf("unexpected redirect match: matched=%v target=%q", matched, target)
		}
		clear(hdr)
		ApplyHeaders(headers, "/assets/chunk-main.js", hdr)
		if hdr.Get("X-Content-Type-Options") != "nosniff" {
			b.Fatalf("missing expected header: %v", hdr)
		}
	}
}
