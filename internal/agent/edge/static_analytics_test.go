package edge

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

const artifactHost = "demo.example.org"

func applyStaticAnalytics(t *testing.T, s *Server, version string, site *agentpb.EdgeStatic, profile *agentpb.EdgeAnalytics) {
	t.Helper()
	err := s.Apply(&agentpb.ApplyEdge{Version: version, Hosts: []*agentpb.EdgeHost{{
		Host: artifactHost, OrgId: "org_demo", ServiceId: "svc_demo", EnvId: "env_demo", Static: site, Analytics: profile,
	}}})
	if err != nil {
		t.Fatal(err)
	}
}

func artifactNavigation(s *Server, method, path, dest string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "https://"+artifactHost+path, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0) AppleWebKit/537.36 Chrome/130.0")
	req.Header.Set("Accept-Language", "en")
	req.Header.Set("Sec-Fetch-Dest", dest)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if dest == "document" {
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("Accept", "text/html")
	} else {
		req.Header.Set("Sec-Fetch-Mode", "cors")
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func checkArtifactTraffic(t *testing.T, s *Server, requests, pages, api, assets, responseBytes uint64) {
	t.Helper()
	deltas := s.DrainTrafficDeltas()
	if len(deltas) != 1 {
		t.Fatalf("got %d traffic deltas", len(deltas))
	}
	d := deltas[0]
	if d.OrgId != "org_demo" || d.EnvironmentId != "env_demo" || d.ServiceId != "svc_demo" || d.Requests != requests || d.Status_2Xx != requests ||
		d.Pages != pages || d.ApiRequests != api || d.AssetRequests != assets || d.Bytes != responseBytes {
		t.Fatalf("unexpected traffic %v, want requests=%d pages=%d API=%d assets=%d bytes=%d", d, requests, pages, api, assets, responseBytes)
	}
	if pages > 0 && (len(d.TopPages) != 1 || d.TopPages[0].Key != "/" || d.TopPages[0].Count != pages || len(d.VisitorHll) == 0) {
		t.Fatalf("invalid page or visitor aggregation %v", d.TopPages)
	}
}

func TestArtifactAnalyticsAndTraffic(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		asset string
	}{
		{"HTML", map[string]string{"index.html": pageHTML}, ""},
		{"Markdown", map[string]string{"guide.md": "# Welcome\n\nSome content"}, ""},
		{"CSV", map[string]string{"records.csv": "key,value\nA,1"}, ""},
		{"TSV", map[string]string{"data.tsv": "name\tvalue\nA\t2"}, ""},
		{"JSON", map[string]string{"records.json": `[{"n":1}]`}, ""},
		{"PDF", map[string]string{"report.pdf": "%PDF-1.5"}, ""},
		{"Image", map[string]string{"photo.png": "png data"}, "/photo.png"},
		{"SVG", map[string]string{"diagram.svg": "<svg></svg>"}, "/diagram.svg"},
		{"Gallery", map[string]string{"one.jpg": "jpeg", "two.png": "png"}, "/one.jpg"},
		{"Directory", map[string]string{"one.txt": "hello", "images/avatar.jpg": "jpeg"}, "/images/avatar.jpg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := New(Config{SitesDir: dir, Now: func() time.Time { return time.Unix(1_800_000_000, 0) }})
			defer s.staticPool.close()
			res := buildTestBundle(t, dir, "live", tc.files)
			site := &agentpb.EdgeStatic{BundleId: "live", Sha256: res.SHA256, AutoViewer: true, DirectoryListing: true}
			profile := &agentpb.EdgeAnalytics{ScriptUrl: "https://provider.invalid/js", DataApi: "https://provider.invalid/event", DataDomain: artifactHost}
			applyStaticAnalytics(t, s, "1", site, profile)
			var size uint64
			var lastNonce string
			for range 2 {
				rec := artifactNavigation(s, "GET", "/?secret=redacted", "document")
				body := rec.Body.String()
				size += uint64(rec.Body.Len())
				if rec.Code != 200 || strings.Count(body, "data-berth></script>") != 1 || strings.Contains(body, "provider.invalid") || strings.Contains(body, Snippet) {
					t.Fatalf("expected exactly one first-party script on %s", tc.name)
				}
				if tc.name == "HTML" {
					if !strings.Contains(body, `src="`+analyticsScriptPath+`"`) {
						t.Fatal("missing standard HTML injection")
					}
					continue
				}
				checkStaticPage(t, rec)
				match := regexp.MustCompile(`<script defer nonce="([^"]+)" src="/_berth/a\.js" data-domain="demo.example.org" data-api="/_berth/a/e" data-berth></script>`).FindStringSubmatch(body)
				if len(match) != 2 || match[1] == lastNonce {
					t.Fatal("expected a fresh nonce on the first-party tracker")
				}
				nonce := match[1]
				lastNonce = nonce
				csp := rec.Header().Get("Content-Security-Policy")
				if strings.Count(csp, "script-src") != 1 || strings.Count(csp, "connect-src") != 1 || !strings.Contains(csp, "; script-src 'nonce-"+nonce+"';") ||
					!strings.Contains(csp, "; connect-src 'self';") || !strings.Contains(csp, "style-src 'nonce-"+nonce+"'") || strings.Contains(csp, "provider.invalid") ||
					!strings.Contains(body, `<style nonce="`+nonce+`">`) || strings.Count(body, "<script ") != strings.Count(body, `nonce="`+nonce+`"`)-1 {
					t.Fatalf("CSP, styles and scripts must agree on the same nonce: %s", csp)
				}
			}
			head := artifactNavigation(s, "HEAD", "/", "document")
			if head.Code != 200 || head.Body.Len() != 0 {
				t.Fatalf("unexpected HEAD: %d, %d bytes", head.Code, head.Body.Len())
			}
			checkArtifactTraffic(t, s, 3, 2, 0, 0, size)
			if tc.asset != "" {
				raw := artifactNavigation(s, "GET", tc.asset, "image")
				if raw.Code != 200 || raw.Body.String() != tc.files[tc.asset[1:]] {
					t.Fatal("unexpected raw image response")
				}
				checkArtifactTraffic(t, s, 1, 0, 0, 1, uint64(raw.Body.Len()))
			}
			if tc.name == "PDF" {
				raw := artifactNavigation(s, "GET", "/report.pdf?_berth_preview=pdf", "iframe")
				if raw.Code != 200 || raw.Body.String() != tc.files["report.pdf"] {
					t.Fatal("unexpected raw PDF response")
				}
				checkArtifactTraffic(t, s, 1, 0, 0, 0, uint64(raw.Body.Len()))
			}
			if n := s.AnalyticsCounts()[artifactHost][OutcomeInjected]; n != 2 {
				t.Fatalf("injection count %d, want 2", n)
			}
		})
	}
}

func TestArtifactAnalyticsIsolation(t *testing.T) {
	dir := t.TempDir()
	s := New(Config{SitesDir: dir})
	defer s.staticPool.close()
	res := buildTestBundle(t, dir, "report", map[string]string{"a.md": "# Hello", "_headers": "/*\n  Content-Security-Policy: default-src *\n"})
	site := &agentpb.EdgeStatic{BundleId: "report", Sha256: res.SHA256}
	profile := &agentpb.EdgeAnalytics{ScriptUrl: "https://provider.invalid/js", DataApi: "https://provider.invalid/event", DataDomain: `demo"><script>alert(1)</script>`}
	applyStaticAnalytics(t, s, "1", site, nil)
	off := requestStaticSite(s, "GET", "/")
	checkStaticPage(t, off)
	if csp := off.Header().Get("Content-Security-Policy"); strings.Contains(csp, "connect-src") || strings.Contains(csp, "script-src") || strings.Contains(off.Body.String(), "<script") {
		t.Fatal("untracked document enabled scripts or connections")
	}
	applyStaticAnalytics(t, s, "2", &agentpb.EdgeStatic{Waiting: true}, profile)
	waiting := requestStaticSite(s, "GET", "/")
	checkStaticPage(t, waiting)
	if strings.Contains(waiting.Body.String(), "data-berth") || !strings.Contains(waiting.Body.String(), "/_berth/static-ready") || len(s.AnalyticsCounts()) != 0 {
		t.Fatal("the waiting page must only poll for readiness")
	}
	applyStaticAnalytics(t, s, "3", site, profile)
	doc := requestStaticSite(s, "GET", "/")
	checkStaticPage(t, doc)
	if !strings.Contains(doc.Body.String(), `data-domain="demo&#34;&gt;&lt;script&gt;alert(1)&lt;/script&gt;"`) || strings.Count(doc.Body.String(), "<script") != 1 {
		t.Fatal("unescaped analytics domain")
	}
	existing := `<html><body><script data-domain="demo.example.org" src="/tracker.js"></script></body></html>`
	html := buildTestBundle(t, dir, "html", map[string]string{"index.html": existing})
	applyStaticAnalytics(t, s, "4", &agentpb.EdgeStatic{BundleId: "html", Sha256: html.SHA256}, profile)
	if rec := artifactNavigation(s, "GET", "/", "document"); rec.Body.String() != existing || s.AnalyticsCounts()[artifactHost][SkipExistingTracker] != 1 {
		t.Fatal("existing tracker was duplicated")
	}
}

func TestArtifactAnalyticsEndpointsAndProxyTraffic(t *testing.T) {
	provider := newEvumiStub(t)
	profile := &agentpb.EdgeAnalytics{ScriptUrl: provider.srv.URL + "/js/script.js", DataApi: provider.srv.URL + "/api/event", DataDomain: artifactHost}
	const body = `{"ok":true}`
	s := New(Config{AnalyticsTransport: http.DefaultTransport, Transport: geoTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/stats" {
			t.Fatalf("unexpected backend path %q", r.URL.Path)
		}
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})})
	defer s.staticPool.close()
	site := artifactSite()
	site.ProxyRoutes = []*agentpb.EdgeStaticProxy{{Prefix: "/api/", ServiceId: "svc_api", StripPrefix: true, Backends: []*agentpb.EdgeBackend{{Url: "http://10.0.0.2:8080"}}}}
	applyStaticAnalytics(t, s, "1", site, profile)
	if js := requestStaticSite(s, "GET", artifactAnalyticsScriptPath); js.Code != 200 || js.Body.String() != "/*evumi*/" {
		t.Fatalf("script: %d", js.Code)
	}
	if event := requestStaticSite(s, "POST", artifactAnalyticsEventPath); event.Code != 202 {
		t.Fatalf("event: %d", event.Code)
	}
	if len(s.DrainTrafficDeltas()) != 0 {
		t.Fatal("internal analytics requests polluted tenant traffic")
	}
	if proxy := artifactNavigation(s, "GET", "/api/stats", "empty"); proxy.Code != 200 || proxy.Body.String() != body {
		t.Fatalf("proxy: %d", proxy.Code)
	}
	checkArtifactTraffic(t, s, 1, 0, 1, 0, uint64(len(body)))
	if len(s.AnalyticsCounts()) != 0 {
		t.Fatal("unexpected injection into API response")
	}
}
