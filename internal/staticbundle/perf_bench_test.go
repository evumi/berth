package staticbundle

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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

func BenchmarkStaticBundlePackDirAndPatch(b *testing.B) {
	srcDir := b.TempDir()
	var totalBytes int64
	for i := range 64 {
		p := filepath.Join(srcDir, fmt.Sprintf("assets/chunk-%02d.a1b2c3d4.js", i))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			b.Fatal(err)
		}
		body := bytes.Repeat([]byte(fmt.Sprintf("export const chunk_%d = { value: %d, text: 'hello static site payload' };\n", i, i)), 200)
		if err := os.WriteFile(p, body, 0o644); err != nil {
			b.Fatal(err)
		}
		totalBytes += int64(len(body))
	}
	idxBody := bytes.Repeat([]byte("<!doctype html><html><body><h1>Benchmark Static Site</h1></body></html>\n"), 50)
	if err := os.WriteFile(filepath.Join(srcDir, "index.html"), idxBody, 0o644); err != nil {
		b.Fatal(err)
	}
	totalBytes += int64(len(idxBody))

	outDir := b.TempDir()
	seedBundle := filepath.Join(outDir, "seed.site")
	if _, err := PackDir(srcDir, seedBundle, PackOptions{}); err != nil {
		b.Fatal(err)
	}

	b.Run("PackDir65Files", func(b *testing.B) {
		dest := filepath.Join(outDir, "pack.site")
		b.SetBytes(totalBytes)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if _, err := PackDir(srcDir, dest, PackOptions{}); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Patch1Of65Files", func(b *testing.B) {
		src, err := Open(seedBundle)
		if err != nil {
			b.Fatal(err)
		}
		defer src.Close()
		dest := filepath.Join(outDir, "patch.site")
		updated := []MemoryFile{{Path: "index.html", Data: append(idxBody, []byte("<!-- patched -->")...)}}
		b.SetBytes(totalBytes)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if _, err := src.Patch(dest, updated, nil, PackOptions{}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
