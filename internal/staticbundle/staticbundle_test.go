package staticbundle

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/evumi/berth/internal/core"
)

func TestPackDirAndOpen(t *testing.T) {
	src := t.TempDir()
	mustWrite(t, filepath.Join(src, "index.html"), strings.Repeat("<html><body><h1>Hello Berth Static</h1></body></html>\n", 40))
	mustWrite(t, filepath.Join(src, "assets/app.a1b2c3d4.js"), strings.Repeat("console.log('hello static site world');\n", 40))
	mustWrite(t, filepath.Join(src, "tiny.txt"), "hi")
	mustWrite(t, filepath.Join(src, "_redirects"), "/old /new 301\n/blog/:slug /posts/:slug 302\n/docs/* /v2/:splat 200\n")
	mustWrite(t, filepath.Join(src, "_headers"), "/assets/*\n  Cache-Control: public, max-age=86400\n  X-Frame-Options: DENY\n")

	dest := filepath.Join(t.TempDir(), "dep_1.site")
	res, err := PackDir(src, dest, PackOptions{
		Redirects: []core.StaticRedirect{
			{From: "/old", To: "/override", Status: 308, Force: true},
		},
		Headers: []core.StaticHeader{
			{Path: "/assets/*", Headers: map[string]string{"X-Frame-Options": "SAMEORIGIN"}},
		},
	})
	if err != nil {
		t.Fatalf("PackDir: %v", err)
	}
	if res.FileCount != 3 {
		t.Fatalf("FileCount = %d, want 3 (_redirects and _headers excluded)", res.FileCount)
	}
	if res.SHA256 == "" || res.SizeBytes <= 0 {
		t.Fatalf("invalid result: %+v", res)
	}
	if _, _, err := VerifyFileSHA256(dest, res.SHA256); err != nil {
		t.Fatalf("VerifyFileSHA256: %v", err)
	}

	// Verify store-mode ZIP entries directly.
	zr, err := zip.OpenReader(dest)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		if f.Method != zip.Store {
			t.Errorf("entry %q used method %d, want Store (%d)", f.Name, f.Method, zip.Store)
		}
	}
	zr.Close()

	b, err := Open(dest)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer b.Close()

	// _redirects and _headers are not served as public files.
	if _, ok := b.Lookup("_redirects"); ok {
		t.Fatal("_redirects should not be in public file index")
	}
	if _, ok := b.Lookup("_headers"); ok {
		t.Fatal("_headers should not be in public file index")
	}

	// Pre-compressed br and gz exist for compressible HTML/JS, and decompress identically.
	idx, ok := b.Lookup("index.html")
	if !ok {
		t.Fatal("missing index.html")
	}
	if idx.Meta.Immutable {
		t.Fatal("index.html must not be immutable")
	}
	if !idx.HasBrotli() || !idx.HasGzip() {
		t.Fatalf("index.html should have pre-compressed br and gz: %+v", idx.Meta)
	}
	raw, _ := io.ReadAll(idx.RawReader())
	brOut, err := io.ReadAll(brotli.NewReader(idx.BrotliReader()))
	if err != nil || !bytes.Equal(raw, brOut) {
		t.Fatalf("brotli roundtrip mismatch: err=%v", err)
	}
	gzr, err := gzip.NewReader(idx.GzipReader())
	if err != nil {
		t.Fatal(err)
	}
	gzOut, err := io.ReadAll(gzr)
	gzr.Close()
	if err != nil || !bytes.Equal(raw, gzOut) {
		t.Fatalf("gzip roundtrip mismatch: err=%v", err)
	}

	// Fingerprinted JS asset marked immutable.
	js, ok := b.Lookup("assets/app.a1b2c3d4.js")
	if !ok || !js.Meta.Immutable {
		t.Fatalf("expected fingerprinted JS to be immutable: %+v", js)
	}

	// Tiny text file is not pre-compressed (compressed > 90% raw).
	tiny, ok := b.Lookup("tiny.txt")
	if !ok {
		t.Fatal("missing tiny.txt")
	}
	if tiny.HasBrotli() || tiny.HasGzip() {
		t.Fatalf("tiny.txt should not store ineffective compressed variants: %+v", tiny.Meta)
	}

	// Declarative redirects take precedence over _redirects.
	rule, target, matched := EvaluateRedirects(b.Manifest().Redirects, "/old", false)
	if !matched || rule.Status != 308 || target != "/override" {
		t.Fatalf("declarative precedence failed: matched=%v rule=%+v target=%q", matched, rule, target)
	}
	// :param and * -> :splat work.
	rule, target, matched = EvaluateRedirects(b.Manifest().Redirects, "/blog/hello", false)
	if !matched || rule.Status != 302 || target != "/posts/hello" {
		t.Fatalf("param redirect failed: matched=%v rule=%+v target=%q", matched, rule, target)
	}
	rule, target, matched = EvaluateRedirects(b.Manifest().Redirects, "/docs/a/b", false)
	if !matched || rule.Status != 200 || target != "/v2/a/b" {
		t.Fatalf("splat rewrite failed: matched=%v rule=%+v target=%q", matched, rule, target)
	}

	// Declarative headers take precedence over _headers.
	hdrs := http.Header{}
	ApplyHeaders(b.Manifest().Headers, "/assets/app.a1b2c3d4.js", hdrs)
	if got := hdrs.Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Fatalf("X-Frame-Options = %q, want SAMEORIGIN", got)
	}
	if got := hdrs.Get("Cache-Control"); got != "public, max-age=86400" {
		t.Fatalf("Cache-Control = %q, want public, max-age=86400", got)
	}
}

func TestPackRejectsSymlinkHardlinkTraversalAndReserved(t *testing.T) {
	t.Run("symlink in dir", func(t *testing.T) {
		src := t.TempDir()
		mustWrite(t, filepath.Join(src, "a.txt"), "hello")
		if err := os.Symlink(filepath.Join(src, "a.txt"), filepath.Join(src, "link.txt")); err != nil {
			t.Skip(err)
		}
		if _, err := PackDir(src, filepath.Join(t.TempDir(), "out.site"), PackOptions{}); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("want symlink error, got %v", err)
		}
	})

	t.Run("hardlink in dir", func(t *testing.T) {
		src := t.TempDir()
		mustWrite(t, filepath.Join(src, "a.txt"), "hello")
		if err := os.Link(filepath.Join(src, "a.txt"), filepath.Join(src, "hard.txt")); err != nil {
			t.Skip(err)
		}
		if _, err := PackDir(src, filepath.Join(t.TempDir(), "out.site"), PackOptions{}); err == nil || !strings.Contains(err.Error(), "hardlink") {
			t.Fatalf("want hardlink error, got %v", err)
		}
	})

	t.Run("reserved .git and _berth", func(t *testing.T) {
		for _, bad := range []string{".git/config", "_berth/secret.js", "_berth_manifest.json", ".__berth_br/index.html"} {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			_ = tw.WriteHeader(&tar.Header{Name: bad, Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte("hi"))
			_ = tw.Close()
			if _, err := PackTar(&buf, filepath.Join(t.TempDir(), "out.site"), PackOptions{}); err == nil {
				t.Errorf("expected error for reserved path %q", bad)
			}
		}
	})

	t.Run("tar traversal and special entries", func(t *testing.T) {
		cases := []tar.Header{
			{Name: "../escape.txt", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg},
			{Name: "a/../../escape.txt", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg},
			{Name: "sym", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
			{Name: "hard", Mode: 0o644, Typeflag: tar.TypeLink, Linkname: "index.html"},
			{Name: "pipe", Mode: 0o644, Typeflag: tar.TypeFifo},
		}
		for _, hdr := range cases {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			_ = tw.WriteHeader(&hdr)
			if hdr.Typeflag == tar.TypeReg {
				_, _ = tw.Write([]byte("hi"))
			}
			_ = tw.Close()
			if _, err := PackTar(&buf, filepath.Join(t.TempDir(), "out.site"), PackOptions{}); err == nil {
				t.Errorf("expected error for tar header %+v", hdr)
			}
		}
	})
}

func TestRedirectsSSRFAndCycles(t *testing.T) {
	// External URL proxy with status 200 must be rejected (SSRF protection).
	if _, err := ParseRedirects([]byte("/api/* https://169.254.169.254/:splat 200\n")); err == nil {
		t.Fatal("expected SSRF rejection for 200 rewrite to external URL")
	}
	if _, err := ParseRedirects([]byte("/api/* //evil.com/:splat 200\n")); err == nil {
		t.Fatal("expected rejection for protocol-relative 200 rewrite")
	}
	// External 301 redirect is allowed.
	if rules, err := ParseRedirects([]byte("/ext https://example.com/docs 301\n")); err != nil || len(rules) != 1 {
		t.Fatalf("external 301 should be allowed: %v %+v", err, rules)
	}
	// Self-loop and multi-hop cycles rejected.
	cycleCases := []string{
		"/a /a 301\n",
		"/a /b 301\n/b /a 302\n",
		"/docs/* /guides/:splat 301\n/guides/* /docs/:splat 301\n",
		"/x /y 200\n/y /x 200\n",
	}
	for _, raw := range cycleCases {
		rules, err := ParseRedirects([]byte(raw))
		if err != nil {
			t.Fatalf("ParseRedirects(%q): %v", raw, err)
		}
		if err := DetectRedirectCycles(rules); err == nil {
			t.Errorf("expected cycle error for:\n%s", raw)
		}
	}
	// Classic SPA fallback rule in _redirects is NOT a cycle.
	spaRules, err := ParseRedirects([]byte("/* /index.html 200\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := DetectRedirectCycles(spaRules); err != nil {
		t.Fatalf("SPA fallback falsely flagged as cycle: %v", err)
	}
}

func TestHeadersDenylistAndCaps(t *testing.T) {
	for _, bad := range []string{
		"X-Berth-Id: spoofed",
		"x_berth_user: evil@example.com",
		"Set-Cookie: a=b",
		"Host: evil.com",
		"Transfer-Encoding: chunked",
		"Content-Length: 42",
		"Content-Encoding: gzip",
		"Connection: close",
		"Strict-Transport-Security: max-age=0",
		"Location: https://evil.example",
		"Server: fake",
		"Server-Timing: app;dur=1",
	} {
		raw := "/*\n  " + bad + "\n"
		if _, err := ParseHeaders([]byte(raw)); err == nil {
			t.Errorf("expected denied header error for %q", bad)
		}
	}

	// Defense in depth in ApplyHeaders even if crafted directly.
	h := http.Header{}
	ApplyHeaders([]HeaderRule{{
		Path: "/*",
		Headers: map[string]string{
			"X-Berth-Fake":  "bad",
			"Set-Cookie":    "bad=1",
			"Cache-Control": "public, max-age=60",
		},
	}}, "/index.html", h)
	if h.Get("X-Berth-Fake") != "" || h.Get("Set-Cookie") != "" {
		t.Fatalf("denied headers leaked: %v", h)
	}
	if h.Get("Cache-Control") != "public, max-age=60" {
		t.Fatalf("allowed header missing: %v", h)
	}
}

func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestEvaluateRedirectsRejectsOpenRedirectAndControlChars(t *testing.T) {
	rules := []RedirectRule{
		{From: "/go/*", To: "/:splat", Status: 302},
	}
	for _, bad := range []string{
		"/go//evil.example/pwn",
		"/go/foo\\bar",
		"/go/foo\r\nX-Injected: 1",
		"/go/foo\x00bar",
	} {
		if _, target, ok := EvaluateRedirects(rules, bad, false); ok {
			t.Errorf("expected redirect rejection for %q, got target %q", bad, target)
		}
	}
	if _, target, ok := EvaluateRedirects(rules, "/go/docs/intro", false); !ok || target != "/docs/intro" {
		t.Fatalf("valid redirect failed: ok=%v target=%q", ok, target)
	}
}

func TestPackTarRejectsEntryFloodAndStreamOverflow(t *testing.T) {
	// Entry flood with > MaxTarEntries directory headers.
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		for i := 0; i <= MaxTarEntries+5; i++ {
			if err := tw.WriteHeader(&tar.Header{
				Name:     fmt.Sprintf("d%d/", i),
				Typeflag: tar.TypeDir,
				Mode:     0o755,
			}); err != nil {
				_ = pw.CloseWithError(err)
				return
			}
		}
		_ = tw.Close()
		_ = pw.Close()
	}()
	dest := filepath.Join(t.TempDir(), "flood.site")
	if _, err := PackTar(pr, dest, PackOptions{}); err == nil || !strings.Contains(err.Error(), "entry limit") {
		t.Fatalf("expected entry limit error, got %v", err)
	}
	_ = pr.Close()

	// Bounded stream reader rejects overflow past limit.
	br := &boundedReader{r: bytes.NewReader([]byte("abcdef")), rem: 4}
	out, err := io.ReadAll(br)
	if err == nil || !strings.Contains(err.Error(), "decompressed limit") {
		t.Fatalf("expected decompressed limit error, got out=%q err=%v", out, err)
	}
}

func TestOpenValidatesManifestBounds(t *testing.T) {
	writeRawSite := func(t *testing.T, m Manifest, entries map[string][]byte) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "crafted.site")
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		mb, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: ManifestName, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(mb)
		for name, body := range entries {
			ew, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
			if err != nil {
				t.Fatal(err)
			}
			_, _ = ew.Write(body)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("bad manifest path", func(t *testing.T) {
		p := writeRawSite(t, Manifest{
			Version: ManifestVersion,
			Files:   map[string]FileMeta{"../escape": {Size: 1}},
		}, map[string][]byte{"../escape": []byte("x")})
		if _, err := Open(p); err == nil {
			t.Fatal("expected invalid manifest path error")
		}
	})

	t.Run("too many redirects", func(t *testing.T) {
		reds := make([]RedirectRule, MaxRedirects+1)
		p := writeRawSite(t, Manifest{
			Version:   ManifestVersion,
			Files:     map[string]FileMeta{"index.html": {Size: 2}},
			Redirects: reds,
		}, map[string][]byte{"index.html": []byte("ok")})
		if _, err := Open(p); err == nil {
			t.Fatal("expected redirect count limit error")
		}
	})

	t.Run("too many header groups", func(t *testing.T) {
		hdrs := make([]HeaderRule, MaxHeaderGroups+1)
		p := writeRawSite(t, Manifest{
			Version: ManifestVersion,
			Files:   map[string]FileMeta{"index.html": {Size: 2}},
			Headers: hdrs,
		}, map[string][]byte{"index.html": []byte("ok")})
		if _, err := Open(p); err == nil {
			t.Fatal("expected header group count limit error")
		}
	})

	t.Run("negative brotli size", func(t *testing.T) {
		p := writeRawSite(t, Manifest{
			Version: ManifestVersion,
			Files:   map[string]FileMeta{"index.html": {Size: 2, BrotliSize: -1}},
		}, map[string][]byte{"index.html": []byte("ok")})
		if _, err := Open(p); err == nil {
			t.Fatal("expected invalid brotli size error")
		}
	})
}

func TestRulesDuplicateParamLastWinsAndMultiSplatFallback(t *testing.T) {
	// Duplicate :param name must be last-wins, matching MatchPattern + ExpandTarget.
	rules, err := CompileRedirects([]core.StaticRedirect{
		{From: "/a/:id/b/:id", To: "/out/:id", Status: http.StatusFound},
	})
	if err != nil {
		t.Fatal(err)
	}
	params, splat, ok := MatchPattern(rules[0].From, "/a/first/b/second", false)
	if !ok {
		t.Fatal("MatchPattern did not match duplicate param pattern")
	}
	wantTarget := ExpandTarget(rules[0].To, params, splat)
	_, gotTarget, matched := EvaluateRedirects(rules, "/a/first/b/second", false)
	if !matched || gotTarget != wantTarget || gotTarget != "/out/second" {
		t.Fatalf("EvaluateRedirects duplicate param = (%v, %q), want (true, %q)", matched, gotTarget, wantTarget)
	}

	// Raw RedirectRule struct literal with multiple '*' segments must not compile to
	// patKindPrefixSplat; it must fall back to patKindSegments and match MatchPattern.
	rawMultiSplat := []RedirectRule{
		{From: "/a/*/b/*", To: "/out/:splat", Status: http.StatusFound},
	}
	rawParams, rawSplat, rawOK := MatchPattern(rawMultiSplat[0].From, "/a/x/y", false)
	if !rawOK || rawSplat != "x/y" {
		t.Fatalf("MatchPattern multi-splat = (%v, %q, %v)", rawParams, rawSplat, rawOK)
	}
	wantMulti := ExpandTarget(rawMultiSplat[0].To, rawParams, rawSplat)
	_, gotMulti, matchedMulti := EvaluateRedirects(rawMultiSplat, "/a/x/y", false)
	if !matchedMulti || gotMulti != wantMulti || gotMulti != "/out/x/y" {
		t.Fatalf("EvaluateRedirects multi-splat = (%v, %q), want (true, %q)", matchedMulti, gotMulti, wantMulti)
	}
	if cp := compilePattern("/a/*/b/*", false); cp.kind != patKindSegments {
		t.Fatalf("compilePattern multi-splat kind = %d, want patKindSegments (%d)", cp.kind, patKindSegments)
	}
}
