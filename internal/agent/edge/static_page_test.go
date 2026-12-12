package edge

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func applyStaticSite(t *testing.T, s *Server, version string, site *agentpb.EdgeStatic) {
	t.Helper()
	if err := s.Apply(&agentpb.ApplyEdge{Version: version, Hosts: []*agentpb.EdgeHost{{Host: "demo.example.org", Static: site}}}); err != nil {
		t.Fatal(err)
	}
}

func requestStaticSite(s *Server, method, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(method, "https://demo.example.org"+target, nil))
	return rec
}

func checkStaticPage(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	csp := rec.Header().Get("Content-Security-Policy")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") ||
		rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'self'") ||
		!strings.Contains(csp, "base-uri 'none'") || strings.Contains(csp, "'unsafe-inline'") {
		t.Fatalf("generated page response %d %v", rec.Code, rec.Header())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "</html>") || strings.Contains(body, "#ZgotmplZ") || strings.Contains(body, "<script>alert") {
		t.Fatalf("unsafe or incomplete page: %s", body)
	}
}

func TestStaticWaitingToLive(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{SitesDir: dir})
	defer s.staticPool.close()
	applyStaticSite(t, s, "1", &agentpb.EdgeStatic{Waiting: true, ServiceName: "<script>alert(1)</script>"})
	waiting := requestStaticSite(s, "GET", "/")
	checkStaticPage(t, waiting)
	body := waiting.Body.String()
	nonce := regexp.MustCompile(`<script nonce="([^"]+)">`).FindStringSubmatch(body)
	if len(nonce) != 2 || !strings.Contains(waiting.Header().Get("Content-Security-Policy"), "script-src 'nonce-"+nonce[1]+"'") ||
		!strings.Contains(body, "&lt;script&gt;") || !strings.Contains(body, "/_berth/static-ready") || !strings.Contains(body, "window.location.reload()") {
		t.Fatalf("waiting page: %v %s", waiting.Header(), body)
	}
	if head := requestStaticSite(s, "HEAD", "/"); head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Security-Policy") == waiting.Header().Get("Content-Security-Policy") {
		t.Fatal("HEAD should be empty and nonces must be unique")
	}
	checkReady := func(ready bool) {
		t.Helper()
		rec := requestStaticSite(s, "GET", "/_berth/static-ready")
		if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != fmt.Sprintf(`{"ready":%t}`, ready) || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("ready=%t: %d %v %q", ready, rec.Code, rec.Header(), rec.Body.String())
		}
		if rec := requestStaticSite(s, "POST", "/_berth/static-ready"); rec.Code != 405 {
			t.Errorf("POST returned %d", rec.Code)
		}
	}
	checkReady(false)
	res := buildTestBundle(t, dir, "live", map[string]string{"index.html": "Hello"})
	applyStaticSite(t, s, "2", &agentpb.EdgeStatic{BundleId: "live", Sha256: res.SHA256, AutoViewer: true, DirectoryListing: true})
	checkReady(true)
	if rec := requestStaticSite(s, "GET", "/"); rec.Code != 200 || rec.Body.String() != "Hello" {
		t.Fatal("index.html should take precedence over the generated page")
	}
}

func TestStaticViewerTypesAndEscaping(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"report.pdf", "<iframe "},
		{"a&b #1?.png", `src="/a&amp;b%20%231%3F.png"`},
		{"audio.mp3", "<audio "},
		{"movie.mp4", "<video "},
		{"text.txt", "&lt;script&gt;alert(1)&lt;/script&gt;"},
		{"readme.md", "&lt;script&gt;alert(1)&lt;/script&gt;"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			dir := t.TempDir()
			s := New(Config{SitesDir: dir})
			defer s.staticPool.close()
			res := buildTestBundle(t, dir, "live", map[string]string{
				tc.file:    "<script>alert(1)</script>",
				"_headers": "/*\n  Content-Security-Policy: default-src *\n  X-Content-Type-Options: invalid\n",
			})
			site := &agentpb.EdgeStatic{BundleId: "live", Sha256: res.SHA256}
			if tc.file == "readme.md" {
				site.ArtifactKind = "site" // suppress automatic document detection
			}
			applyStaticSite(t, s, "1", site)
			if rec := requestStaticSite(s, "GET", "/"); rec.Code != 404 {
				t.Fatalf("viewer must be opt-in: %d", rec.Code)
			}
			applyStaticSite(t, s, "2", &agentpb.EdgeStatic{BundleId: "live", Sha256: res.SHA256, AutoViewer: true, DirectoryListing: true})
			rec := requestStaticSite(s, "GET", "/")
			checkStaticPage(t, rec)
			body := rec.Body.String()
			if !strings.Contains(body, tc.want) || !strings.Contains(body, " download>") || strings.Contains(body, "<script") || strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src") {
				t.Fatalf("expected %q on preview: %s", tc.want, body)
			}
			if tc.file == "report.pdf" {
				embedded := requestStaticSite(s, "GET", "/report.pdf?_berth_preview=pdf")
				h := embedded.Header()
				if !strings.Contains(body, "/report.pdf?_berth_preview=pdf") || embedded.Code != 200 ||
					h.Get("Content-Type") != "application/pdf" || h.Get("X-Content-Type-Options") != "nosniff" ||
					!strings.Contains(strings.Join(h.Values("Content-Security-Policy"), "; "), "default-src 'none'") {
					t.Errorf("PDF embed not isolated: %d %v", embedded.Code, h)
				}
			}
			if rec := requestStaticSite(s, "GET", "/missing"); rec.Code != 404 {
				t.Fatal("a missing path should not render the viewer")
			}
		})
	}
}

func TestStaticListingBeforeSPAFallback(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{SitesDir: dir})
	defer s.staticPool.close()
	res := buildTestBundle(t, dir, "live", map[string]string{
		"index.html":                   "SPA",
		"gallery/a file.txt":           "small",
		"gallery/b file.png":           "tiny",
		"gallery/<script>alert(1).txt": "longest",
		"gallery/dir/image.png":        "hidden inside dir",
		"other/another":                "not related",
		"private/index.html":           "nested index",
	})
	applyStaticSite(t, s, "1", &agentpb.EdgeStatic{BundleId: "live", Sha256: res.SHA256, SpaFallback: true, DirectoryListing: true})
	rec := requestStaticSite(s, "GET", "/gallery/?sort=size")
	checkStaticPage(t, rec)
	body := rec.Body.String()
	for _, want := range []string{"&lt;script&gt;alert(1).txt", `href="/gallery/%3Cscript%3Ealert%281%29.txt"`, `href="/gallery/dir/"`, `src="/gallery/b%20file.png"`, `aria-sort="ascending"`} {
		if !strings.Contains(body, want) {
			t.Errorf("listing missing %s: %s", want, body)
		}
	}
	if strings.Index(body, "b file.png") >= strings.Index(body, "a file.txt") || strings.Contains(body, "another") || strings.Contains(body, "image.png") {
		t.Errorf("unexpected listing order or contents: %s", body)
	}
	if rec := requestStaticSite(s, "GET", "/missing"); rec.Body.String() != "SPA" {
		t.Fatal("missing directory should fall back to SPA")
	}
	if rec := requestStaticSite(s, "GET", "/private/"); rec.Body.String() != "nested index" {
		t.Fatal("index.html must win over directory listing")
	}
}

func TestStaticPageProtected(t *testing.T) {
	s := New(Config{})
	defer s.staticPool.close()
	if err := s.Apply(&agentpb.ApplyEdge{Version: "1", Hosts: []*agentpb.EdgeHost{{Host: "demo.example.org", Protected: true, Static: &agentpb.EdgeStatic{Waiting: true, ServiceName: "private-service"}}}}); err != nil {
		t.Fatal(err)
	}
	if rec := requestStaticSite(s, http.MethodGet, "/"); rec.Code == 200 || strings.Contains(rec.Body.String(), "private-service") {
		t.Fatal("waiting page bypassed the gate")
	}
}

func TestStaticDirectoryPaginationAndLanguage(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{SitesDir: dir})
	defer s.staticPool.close()
	files := map[string]string{}
	for n := range 103 {
		files[fmt.Sprintf("assets/file-%03d.bin", n)] = "x"
	}
	res := buildTestBundle(t, dir, "listing", files)
	applyStaticSite(t, s, "1", &agentpb.EdgeStatic{BundleId: "listing", Sha256: res.SHA256, DirectoryListing: true})
	req := httptest.NewRequest("GET", "https://demo.example.org/assets/?sort=name&desc=1&page=2", nil)
	req.Header.Set("Accept-Language", "zh-CN, en;q=0.5")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	checkStaticPage(t, rec)
	body := rec.Body.String()
	if strings.Count(body, "<tr>") != 4 || !strings.Contains(body, "file-002.bin") || strings.Contains(body, "file-003.bin") ||
		!strings.Contains(body, "上一页") || !strings.Contains(body, "上级目录") || strings.Contains(body, "下一页") {
		t.Errorf("incorrect page: %s", body)
	}
}

func TestArtifactAutoViewers(t *testing.T) {
	for _, tc := range []struct {
		name, source, mediaType string
		want                    []string
	}{
		{"guide.md", "# **Guide**\n\n## Setup\n\n**Hello** [docs](https://example.com) [bad](javascript:alert(1)) ![photo](https://bad.invalid/tracker.png)\n\n~~~html\n<script>alert(1)</script>\n~~~\n\n<script>alert(1)</script>\n\n<img onerror='bad()' src='x'>", "text/markdown",
			[]string{`href="#section-1">Guide`, `<h2 id="section-2">Setup</h2>`, "<strong>Hello</strong>", `href="https://example.com"`, "<pre><code", "&lt;script&gt;", "&lt;img"}},
		{"table.csv", "\ufeffName,Value\r\n\"a,b\",\"<script>alert(1)</script>\"\r\n", "text/csv",
			[]string{`<th scope="col">Name</th>`, "<td>a,b</td>", "<td>&lt;script&gt;alert(1)&lt;/script&gt;</td>"}},
		{"table.tsv", "Name\tValue\nA\t<svg/onload=alert(1)>", "text/tab-separated-values",
			[]string{"<td>A</td>", "<td>&lt;svg/onload=alert(1)&gt;</td>"}},
		{"data.json", `[{"z":false,"a":"<img src=x>","n":9007199254740993},{"a":"B","n":null}]`, "application/json",
			[]string{`<th scope="col">a</th><th scope="col">n</th><th scope="col">z</th>`, "<td>&lt;img src=x&gt;</td>", "<td>9007199254740993</td>", "<td>B</td><td>null</td><td></td>"}},
		{"data.json", `{"table":{"name":"<script>alert(1)</script>"}}`, "application/json", []string{"<td>table</td>", "&#34;name&#34;"}},
		{"bad.json", `[{"key":"<script>alert(1)</script>"}`, "application/json", []string{`<pre class="preview"`, "&lt;script&gt;"}},
		{"diagram.svg", `<svg onload="alert(1)"><script>alert(1)</script></svg>`, "image/svg+xml", []string{`<img class="preview" src="/diagram.svg"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := New(Config{SitesDir: dir})
			defer s.staticPool.close()
			res := buildTestBundle(t, dir, "live", map[string]string{
				tc.name:    tc.source,
				"_headers": "/*\n  Content-Security-Policy: default-src *\n  X-Content-Type-Options: invalid\n  Content-Type: text/html\n",
			})
			applyStaticSite(t, s, "1", &agentpb.EdgeStatic{BundleId: "live", Sha256: res.SHA256, Title: "<script>alert(1)</script>", Description: "<b>Details</b>"})
			rec := requestStaticSite(s, "GET", "/")
			checkStaticPage(t, rec)
			body := rec.Body.String()
			for _, want := range append(tc.want, `href="/`+tc.name+`" download>`, "&lt;b&gt;Details&lt;/b&gt;") {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q in %s", want, body[strings.Index(body, "<main"):])
				}
			}
			for _, bad := range []string{"<script", "javascript:", "bad.invalid", "<svg", "<img onerror", "<img src=x", "innerHTML"} {
				if strings.Contains(body, bad) {
					t.Errorf("unsafe preview: %s", bad)
				}
			}
			raw := requestStaticSite(s, "GET", "/"+tc.name)
			if raw.Code != 200 || raw.Body.String() != tc.source || !strings.HasPrefix(raw.Header().Get("Content-Type"), tc.mediaType) || raw.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(raw.Header().Get("Content-Security-Policy"), "sandbox") {
				t.Errorf("unsafe or changed download: %d %v", raw.Code, raw.Header())
			}
		})
	}
}

func TestArtifactDataLimits(t *testing.T) {
	for _, tc := range []struct{ name, source string }{
		{"values.csv", "A,B\n" + strings.Repeat("one,two\n", maxPreviewRows+4)},
		{"values.json", "[" + strings.Repeat(`{"value":"`+strings.Repeat("x", 900)+`"},`, 350) + `{"value":"last"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := New(Config{SitesDir: dir})
			defer s.staticPool.close()
			res := buildTestBundle(t, dir, "large", map[string]string{tc.name: tc.source})
			applyStaticSite(t, s, "1", &agentpb.EdgeStatic{BundleId: "large", Sha256: res.SHA256})
			rec := requestStaticSite(s, "GET", "/")
			checkStaticPage(t, rec)
			if got := strings.Count(rec.Body.String(), "<tr>") - 1; got != maxPreviewRows || !strings.Contains(rec.Body.String(), staticLocales["en"].Truncated) {
				t.Fatalf("expected truncation after %d rows, got %d", maxPreviewRows, got)
			}
		})
	}
}

func TestArtifactImageGallery(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{SitesDir: dir})
	defer s.staticPool.close()
	res := buildTestBundle(t, dir, "gallery", map[string]string{"a & b.png": "a", "nested/<script>alert(1).svg": "b"})
	applyStaticSite(t, s, "1", &agentpb.EdgeStatic{BundleId: "gallery", Sha256: res.SHA256})
	if rec := requestStaticSite(s, "GET", "/"); rec.Code != 404 {
		t.Fatalf("gallery must be opt-in, got %d", rec.Code)
	}
	for i, opt := range []*agentpb.EdgeStatic{{AutoViewer: true}, {DirectoryListing: true}} {
		opt.BundleId, opt.Sha256 = "gallery", res.SHA256
		applyStaticSite(t, s, fmt.Sprint(2+i), opt)
		for lang, labels := range staticLocales {
			req := httptest.NewRequest("GET", "https://demo.example.org/", nil)
			req.Header.Set("Accept-Language", lang)
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			checkStaticPage(t, rec)
			body := rec.Body.String()
			nonce := regexp.MustCompile(`<script nonce="([^"]+)">`).FindStringSubmatch(body)
			if len(nonce) != 2 || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'nonce-"+nonce[1]+"'") {
				t.Fatal("gallery requires a nonce-bound script")
			}
			for _, want := range []string{labels.Gallery, labels.Close, labels.Enlarge, `src="/a%20&amp;%20b.png"`, `href="/nested/%3Cscript%3Ealert%281%29.svg"`, "dialog.showModal()", "&lt;script&gt;alert(1).svg"} {
				if !strings.Contains(body, want) {
					t.Errorf("gallery missing %q", want)
				}
			}
		}
	}
}
