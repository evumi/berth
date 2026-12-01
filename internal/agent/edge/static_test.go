package edge

import (
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andybalholm/brotli"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/gatetoken"
	"github.com/evumi/berth/internal/staticbundle"
	"github.com/evumi/berth/internal/wafwire"
)

func buildTestBundle(t *testing.T, sitesDir, bundleID string, files map[string]string) *staticbundle.PackResult {
	t.Helper()
	srcDir := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(sitesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(sitesDir, bundleID+".site")
	res, err := staticbundle.PackDir(srcDir, out, staticbundle.PackOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestServeStaticFeatures(t *testing.T) {
	sitesDir := t.TempDir()
	jsBody := strings.Repeat("console.log('hello-static-world');\n", 120)
	res := buildTestBundle(t, sitesDir, "dep_static1", map[string]string{
		"index.html":          "<!doctype html><html><body><h1>Home</h1></body></html>",
		"about.html":          "<!doctype html><html><body><h1>About</h1></body></html>",
		"docs/index.html":     "<!doctype html><html><body><h1>Docs</h1></body></html>",
		"404.html":            "<!doctype html><html><body><h1>Custom 404</h1></body></html>",
		"assets/app.a1b2c3d4.js": jsBody,
		"data.bin":            "0123456789ABCDEF",
		"_redirects": strings.Join([]string{
			"/legacy /about 301",
			"/blog/:slug /posts/:slug 302",
			"/old-docs/* /docs/:splat 308",
			"/app/* /index.html 200",
			"/force-me /about 301!",
		}, "\n"),
		"force-me.html": "<h1>should be overridden by force redirect</h1>",
		"_headers": strings.Join([]string{
			"/*",
			"  X-Frame-Options: DENY",
			"/assets/*",
			"  X-Asset-Tag: yes",
		}, "\n"),
	})

	// Inject denied headers into RulesJson directly to verify runtime defense-in-depth filtering.
	var compiled staticbundle.CompiledRules
	_ = json.Unmarshal(res.RulesJSON, &compiled)
	compiled.Headers = append(compiled.Headers, staticbundle.HeaderRule{
		Path: "/*",
		Headers: map[string]string{
			"X-Berth-Spoof": "bad",
			"Set-Cookie":    "evil=1",
		},
	})
	rulesWithDenied, _ := json.Marshal(compiled)

	s := New(Config{SitesDir: sitesDir})
	err := s.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host: "site.example.com",
			Static: &agentpb.EdgeStatic{
				BundleId:     "dep_static1",
				Sha256:       res.SHA256,
				SpaFallback:  true,
				CleanUrls:    true,
				NotFoundPage: "/404.html",
				RulesJson:    rulesWithDenied,
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	get := func(method, target string, hdrs map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://site.example.com"+target, nil)
		req.Header.Set("X-Forwarded-Proto", "https")
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		return rec
	}

	// 1. Method 405 on POST.
	rec := get(http.MethodPost, "/", nil)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST status=%d allow=%q", rec.Code, rec.Header().Get("Allow"))
	}

	// 2. Root index.html + _headers applied + denied headers stripped.
	rec = get(http.MethodGet, "/", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<h1>Home</h1>") {
		t.Fatalf("GET / status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing _headers X-Frame-Options: %v", rec.Header())
	}
	if rec.Header().Get("X-Berth-Spoof") != "" || rec.Header().Get("Set-Cookie") != "" {
		t.Fatalf("denied headers leaked: %v", rec.Header())
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "must-revalidate") {
		t.Fatalf("HTML Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}

	// 3. Clean URLs: /about -> about.html, /docs -> docs/index.html.
	if r := get(http.MethodGet, "/about", nil); r.Code != 200 || !strings.Contains(r.Body.String(), "<h1>About</h1>") {
		t.Fatalf("clean URL /about failed: %d %q", r.Code, r.Body.String())
	}
	if r := get(http.MethodGet, "/docs", nil); r.Code != 200 || !strings.Contains(r.Body.String(), "<h1>Docs</h1>") {
		t.Fatalf("clean URL /docs failed: %d %q", r.Code, r.Body.String())
	}

	// 4. SPA fallback: /dashboard/settings -> index.html (200); missing /missing.png -> custom 404 (404).
	if r := get(http.MethodGet, "/dashboard/settings", map[string]string{"Accept": "text/html"}); r.Code != 200 || !strings.Contains(r.Body.String(), "<h1>Home</h1>") {
		t.Fatalf("SPA fallback failed: %d %q", r.Code, r.Body.String())
	}
	if r := get(http.MethodGet, "/missing.png", nil); r.Code != 404 || !strings.Contains(r.Body.String(), "Custom 404") {
		t.Fatalf("missing asset should serve 404.html: %d %q", r.Code, r.Body.String())
	}

	// 5. Redirects: exact, :param, * -> :splat, 200 rewrite, force (!).
	if r := get(http.MethodGet, "/legacy?ref=1", nil); r.Code != 301 || r.Header().Get("Location") != "/about?ref=1" {
		t.Fatalf("/legacy redirect: %d loc=%q", r.Code, r.Header().Get("Location"))
	}
	if r := get(http.MethodGet, "/blog/hello", nil); r.Code != 302 || r.Header().Get("Location") != "/posts/hello" {
		t.Fatalf("/blog/:slug redirect: %d loc=%q", r.Code, r.Header().Get("Location"))
	}
	if r := get(http.MethodGet, "/old-docs/v1/intro", nil); r.Code != 308 || r.Header().Get("Location") != "/docs/v1/intro" {
		t.Fatalf("/old-docs/* redirect: %d loc=%q", r.Code, r.Header().Get("Location"))
	}
	if r := get(http.MethodGet, "/app/nested/view", nil); r.Code != 200 || !strings.Contains(r.Body.String(), "<h1>Home</h1>") {
		t.Fatalf("/app/* 200 rewrite: %d %q", r.Code, r.Body.String())
	}
	if r := get(http.MethodGet, "/force-me", nil); r.Code != 301 || r.Header().Get("Location") != "/about" {
		t.Fatalf("/force-me! redirect: %d loc=%q", r.Code, r.Header().Get("Location"))
	}

	// 6. Pre-compressed Brotli & Gzip negotiation + immutable cache + ETag 304.
	brRec := get(http.MethodGet, "/assets/app.a1b2c3d4.js", map[string]string{"Accept-Encoding": "gzip, br"})
	if brRec.Code != 200 || brRec.Header().Get("Content-Encoding") != "br" {
		t.Fatalf("expected br encoding: code=%d enc=%q", brRec.Code, brRec.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(brRec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("expected immutable Cache-Control: %q", brRec.Header().Get("Cache-Control"))
	}
	decodedBr, err := io.ReadAll(brotli.NewReader(brRec.Body))
	if err != nil || string(decodedBr) != jsBody {
		t.Fatalf("brotli decode failed: err=%v len=%d", err, len(decodedBr))
	}
	etag := brRec.Header().Get("ETag")
	notMod := get(http.MethodGet, "/assets/app.a1b2c3d4.js", map[string]string{"Accept-Encoding": "br", "If-None-Match": etag})
	if notMod.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d", notMod.Code)
	}

	gzRec := get(http.MethodGet, "/assets/app.a1b2c3d4.js", map[string]string{"Accept-Encoding": "gzip"})
	if gzRec.Code != 200 || gzRec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip encoding: code=%d enc=%q", gzRec.Code, gzRec.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(gzRec.Body)
	if err != nil {
		t.Fatal(err)
	}
	decodedGz, _ := io.ReadAll(zr)
	zr.Close()
	if string(decodedGz) != jsBody {
		t.Fatalf("gzip decode mismatch")
	}

	// 7. Range request via http.ServeContent on io.SectionReader.
	rng := get(http.MethodGet, "/data.bin", map[string]string{"Range": "bytes=4-9"})
	if rng.Code != http.StatusPartialContent || rng.Body.String() != "456789" {
		t.Fatalf("range request failed: code=%d body=%q", rng.Code, rng.Body.String())
	}
}

func TestServeStaticGateToolbarAnalyticsAndWAF(t *testing.T) {
	sitesDir := t.TempDir()
	res := buildTestBundle(t, sitesDir, "dep_prot", map[string]string{
		"index.html": "<!doctype html><html><body><h1>Protected Preview</h1></body></html>",
	})

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	s := New(Config{SitesDir: sitesDir})
	err = s.Apply(&agentpb.ApplyEdge{
		Version:        "1",
		PanelUrl:       "https://panel.example.com",
		GatePublicKeys: [][]byte{pub},
		Hosts: []*agentpb.EdgeHost{{
			Host:      "preview.example.com",
			OrgId:     "org_1",
			EnvId:     "env_1",
			Protected: true,
			Toolbar:       true,
			Analytics: &agentpb.EdgeAnalytics{
				ScriptUrl:  "https://analytics.example.com/script.js",
				DataDomain: "preview.example.com",
				DataApi:    "https://analytics.example.com/api/event",
			},
			Static: &agentpb.EdgeStatic{
				BundleId:    "dep_prot",
				Sha256:      res.SHA256,
				SpaFallback: true,
				CleanUrls:   true,
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Unauthenticated non-HTML request is rejected by the gate (401).
	req := httptest.NewRequest(http.MethodGet, "https://preview.example.com/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 from gate on protected static site, got %d", rec.Code)
	}

	// Authenticated via share cookie: served with privatize() + Toolbar + Analytics HTML injection!
	shareTok, err := gatetoken.Sign(priv, gatetoken.Claims{
		Type: gatetoken.TypeShare,
		Host: "preview.example.com",
		Org:  "org_1",
		Env:  "env_1",
		JTI:  "shr_1",
		IAT:  time.Now().Unix(),
		Exp:  time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "https://preview.example.com/", nil)
	req2.Header.Set("X-Forwarded-Proto", "https")
	req2.Header.Set("Accept", "text/html")
	req2.AddCookie(&http.Cookie{Name: "__Host-berth_share", Value: shareTok})
	rec2 := httptest.NewRecorder()
	s.ServeHTTP(rec2, req2)
	if rec2.Code != 200 {
		t.Fatalf("expected 200 for authenticated visitor, got %d", rec2.Code)
	}
	body := rec2.Body.String()
	if !strings.Contains(body, Snippet) {
		t.Fatalf("toolbar snippet missing from injected static HTML: %q", body)
	}
	if !strings.Contains(body, "data-berth") {
		t.Fatalf("analytics snippet missing from injected static HTML: %q", body)
	}
	cc := rec2.Header().Get("Cache-Control")
	if !strings.Contains(cc, "private") || strings.Contains(cc, "public") {
		t.Fatalf("expected privatize() Cache-Control on protected static site, got %q", cc)
	}
}

func TestServeStaticMissingBundleBackgroundRecovery(t *testing.T) {
	sitesDir := t.TempDir()
	// Prepare the bundle in a separate staging location; simulate missing local file.
	stageDir := t.TempDir()
	res := buildTestBundle(t, stageDir, "dep_missing", map[string]string{
		"index.html": "<h1>Recovered!</h1>",
	})
	srcBytes, err := os.ReadFile(filepath.Join(stageDir, "dep_missing.site"))
	if err != nil {
		t.Fatal(err)
	}

	var fetched atomic.Int32
	done := make(chan struct{})
	s := New(Config{
		SitesDir: sitesDir,
		FetchStatic: func(_ context.Context, bundleID, expectedSHA, destPath string) error {
			fetched.Add(1)
			if bundleID != "dep_missing" || expectedSHA != res.SHA256 {
				t.Errorf("unexpected fetch args: %s %s", bundleID, expectedSHA)
			}
			if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(destPath, srcBytes, 0o600); err != nil {
				return err
			}
			close(done)
			return nil
		},
	})
	if err := s.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host: "recover.example.com",
			Static: &agentpb.EdgeStatic{
				BundleId: "dep_missing",
				Sha256:   res.SHA256,
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// First request returns 503 DeploymentNotReady and kicks off singleflight background fetch.
	req := httptest.NewRequest(http.MethodGet, "https://recover.example.com/", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on missing bundle, got %d", rec.Code)
	}

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("background FetchStatic did not run")
	}

	// Subsequent request now succeeds from the recovered local .site packfile!
	rec2 := httptest.NewRecorder()
	s.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "https://recover.example.com/", nil))
	if rec2.Code != 200 || !strings.Contains(rec2.Body.String(), "<h1>Recovered!</h1>") {
		t.Fatalf("expected 200 after recovery, got %d %q", rec2.Code, rec2.Body.String())
	}
	if fetched.Load() != 1 {
		t.Fatalf("expected exactly 1 recovery fetch, got %d", fetched.Load())
	}

	// Evict releases file handle cleanly.
	s.EvictStaticBundle("dep_missing")
	if err := os.Remove(filepath.Join(sitesDir, "dep_missing.site")); err != nil {
		t.Fatalf("remove after evict: %v", err)
	}
	_ = core.ServiceKindStatic
}

func TestServeStaticStripsShareParamAndRejectsControlChars(t *testing.T) {
	sitesDir := t.TempDir()
	res := buildTestBundle(t, sitesDir, "dep_redir_sec", map[string]string{
		"index.html": "<h1>ok</h1>",
		"_redirects": "/old https://other.example/dest 302\n",
	})
	s := New(Config{SitesDir: sitesDir})
	if err := s.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host: "sec.example.com",
			Static: &agentpb.EdgeStatic{
				BundleId: "dep_redir_sec",
				Sha256:   res.SHA256,
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "https://sec.example.com/old?foo=1&_berth_share=secret_tok&bar=2", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302, got %d", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if strings.Contains(loc, "secret_tok") || strings.Contains(loc, ShareParam) {
		t.Fatalf("_berth_share leaked into redirect Location: %q", loc)
	}
	if loc != "https://other.example/dest?foo=1&bar=2" {
		t.Fatalf("unexpected redirect Location: %q", loc)
	}

	// Control characters in request path rejected.
	if _, ok := normalizeRequestPath("/foo\rbar"); ok {
		t.Fatal("expected control char rejection in normalizeRequestPath")
	}
	if _, ok := normalizeRequestPath("/foo\x7fbar"); ok {
		t.Fatal("expected DEL char rejection in normalizeRequestPath")
	}
}

func TestServeStaticSHA256VerificationCooldownAndClose(t *testing.T) {
	sitesDir := t.TempDir()
	res := buildTestBundle(t, sitesDir, "dep_sha", map[string]string{
		"index.html": "<h1>good</h1>",
	})

	// 1. Invalid sha256 rejected by Apply / newStaticHost.
	if _, err := newStaticHost(&agentpb.EdgeStatic{BundleId: "dep_sha", Sha256: "short"}); err == nil {
		t.Fatal("expected error for non-64-hex sha256")
	}

	// 2. Tampered local .site file fails SHA-256 check, gets removed, and triggers cooldown-limited recovery.
	tampered := filepath.Join(sitesDir, "dep_sha.site")
	if err := os.WriteFile(tampered, []byte("corrupted-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	doneFirst := make(chan struct{})
	s := New(Config{
		SitesDir: sitesDir,
		FetchStatic: func(_ context.Context, bundleID, expectedSHA, destPath string) error {
			if calls.Add(1) == 1 {
				defer close(doneFirst)
			}
			return errors.New("upstream unreachable")
		},
	})
	if err := s.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host: "sha.example.com",
			Static: &agentpb.EdgeStatic{
				BundleId: "dep_sha",
				Sha256:   res.SHA256,
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://sha.example.com/", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for tampered file, got %d", rec.Code)
	}
	if _, err := os.Stat(tampered); !os.IsNotExist(err) {
		t.Fatalf("expected tampered file to be deleted, stat err=%v", err)
	}
	select {
	case <-doneFirst:
	case <-time.After(3 * time.Second):
		t.Fatal("expected recovery attempt")
	}
	// Give the goroutine a brief moment to record cooldown.
	time.Sleep(30 * time.Millisecond)

	// Burst of subsequent requests during failure cooldown must NOT spawn extra recovery fetches.
	for range 10 {
		r := httptest.NewRecorder()
		s.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "https://sha.example.com/", nil))
		if r.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d", r.Code)
		}
	}
	time.Sleep(30 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected cooldown to cap recovery fetches to 1, got %d", got)
	}

	// 3. Close closes all open handles cleanly.
	res2 := buildTestBundle(t, sitesDir, "dep_sha", map[string]string{
		"index.html": "<h1>good</h1>",
	})
	if res2.SHA256 != res.SHA256 {
		// Re-apply if timestamp changed zip bytes.
		_ = s.Apply(&agentpb.ApplyEdge{
			Version: "2",
			Hosts: []*agentpb.EdgeHost{{
				Host: "sha.example.com",
				Static: &agentpb.EdgeStatic{
					BundleId: "dep_sha",
					Sha256:   res2.SHA256,
				},
			}},
		})
	}
	recOK := httptest.NewRecorder()
	s.ServeHTTP(recOK, httptest.NewRequest(http.MethodGet, "https://sha.example.com/", nil))
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid file, got %d", recOK.Code)
	}
	s.staticPool.close()
	s.staticPool.mu.Lock()
	remaining := len(s.staticPool.entries)
	s.staticPool.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected pool empty after close(), got %d", remaining)
	}
}

type recordingResponseWAF struct {
	fakeWAF
	lastResp    wafwire.Response
	respCalls   int
	respVerdict wafwire.Verdict
	respErr     error
	released    int
}

func (f *recordingResponseWAF) InspectResponse(_ context.Context, r wafwire.Response) (wafwire.Verdict, error) {
	f.respCalls++
	f.lastResp = r
	return f.respVerdict, f.respErr
}

func (f *recordingResponseWAF) Release(context.Context, wafwire.Release) {
	f.released++
}

func TestServeStaticWAFResponseInspection(t *testing.T) {
	sitesDir := t.TempDir()
	res := buildTestBundle(t, sitesDir, "dep_waf_resp", map[string]string{
		"index.html": "<!doctype html><html><body><h1>Secret Static Body</h1></body></html>",
		"data.bin":   "0123456789ABCDEF",
		"_headers":   "/*\n  X-Static-Marker: inspected\n",
		"_redirects": "/go-away /index.html 302\n",
	})

	makeProfile := func(failClosed bool) []byte {
		p := core.DefaultWAFPlatform()
		p.Enabled = true
		s := core.DefaultWAFSettings()
		s.Production.Enabled = true
		s.Production.ResponseHeaders = true
		if failClosed {
			s.Production.FailMode = "closed"
		}
		profile := core.EffectiveWAF(p, s, core.EnvProduction, nil)
		profile.Block = true
		b, err := json.Marshal(profile)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("blocks matching static response before committing headers or body", func(t *testing.T) {
		waf := &recordingResponseWAF{
			fakeWAF:     fakeWAF{action: "allow"},
			respVerdict: wafwire.Verdict{Action: "block", Matches: []core.WAFMatch{{RuleID: 950100}}},
		}
		srv := New(Config{SitesDir: sitesDir, WAF: waf})
		if err := srv.Apply(&agentpb.ApplyEdge{
			Version: "1",
			Hosts: []*agentpb.EdgeHost{{
				Host:           "wafstatic.example.com",
				WafProfileJson: makeProfile(false),
				Toolbar:        true,
				Static: &agentpb.EdgeStatic{
					BundleId: "dep_waf_resp",
					Sha256:   res.SHA256,
				},
			}},
		}); err != nil {
			t.Fatal(err)
		}

		// Standard static asset response (non-HTML Accept so it hits the direct file path).
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://wafstatic.example.com/", nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 WAF blocked, got %d", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "Secret Static Body") {
			t.Fatalf("blocked static body leaked: %q", rec.Body.String())
		}
		if rec.Header().Get("X-Static-Marker") != "" {
			t.Fatalf("blocked static custom header leaked: %q", rec.Header().Get("X-Static-Marker"))
		}
		if waf.respCalls != 1 || waf.lastResp.Status != http.StatusOK || waf.lastResp.Headers.Get("X-Static-Marker") != "inspected" {
			t.Fatalf("unexpected WAF response payload: calls=%d status=%d headers=%v", waf.respCalls, waf.lastResp.Status, waf.lastResp.Headers)
		}
		if waf.lastResp.Transaction == "" || waf.lastResp.Transaction != waf.request.Transaction {
			t.Fatalf("response inspection transaction mismatch: req=%q resp=%q", waf.request.Transaction, waf.lastResp.Transaction)
		}
		if srv.WAFResponse().Held != 0 {
			t.Fatalf("expected 0 held WAF response slots, got %d", srv.WAFResponse().Held)
		}

		// Injected HTML path also blocks before committing headers or body.
		reqHTML := httptest.NewRequest(http.MethodGet, "https://wafstatic.example.com/", nil)
		reqHTML.Header.Set("Accept", "text/html")
		recHTML := httptest.NewRecorder()
		srv.ServeHTTP(recHTML, reqHTML)
		if recHTML.Code != http.StatusForbidden || strings.Contains(recHTML.Body.String(), "Secret Static Body") {
			t.Fatalf("expected 403 on HTML injection path, got %d body=%q", recHTML.Code, recHTML.Body.String())
		}
		if recHTML.Header().Get("X-Static-Marker") != "" {
			t.Fatalf("blocked HTML custom header leaked: %q", recHTML.Header().Get("X-Static-Marker"))
		}

		// Static redirect path also runs response inspection with Location header.
		recRedir := httptest.NewRecorder()
		srv.ServeHTTP(recRedir, httptest.NewRequest(http.MethodGet, "https://wafstatic.example.com/go-away", nil))
		if recRedir.Code != http.StatusForbidden || recRedir.Header().Get("Location") != "" {
			t.Fatalf("expected 403 without Location header on blocked redirect, got %d loc=%q", recRedir.Code, recRedir.Header().Get("Location"))
		}
		if waf.lastResp.Status != http.StatusFound || waf.lastResp.Headers.Get("Location") != "/index.html" {
			t.Fatalf("redirect response not inspected accurately: status=%d loc=%q", waf.lastResp.Status, waf.lastResp.Headers.Get("Location"))
		}

		// Range request path inspects 206 status and headers before committing.
		reqRange := httptest.NewRequest(http.MethodGet, "https://wafstatic.example.com/data.bin", nil)
		reqRange.Header.Set("Range", "bytes=0-3")
		recRange := httptest.NewRecorder()
		srv.ServeHTTP(recRange, reqRange)
		if recRange.Code != http.StatusForbidden || strings.Contains(recRange.Body.String(), "0123") {
			t.Fatalf("expected 403 on blocked range request, got %d body=%q", recRange.Code, recRange.Body.String())
		}
		if waf.lastResp.Status != http.StatusPartialContent || waf.lastResp.Headers.Get("Content-Range") == "" {
			t.Fatalf("range response not inspected accurately: status=%d hdr=%v", waf.lastResp.Status, waf.lastResp.Headers)
		}
		if srv.WAFResponse().Held != 0 {
			t.Fatalf("expected 0 held WAF response slots, got %d", srv.WAFResponse().Held)
		}
	})

	t.Run("enforces fail-closed when response inspection errors", func(t *testing.T) {
		waf := &recordingResponseWAF{
			fakeWAF: fakeWAF{action: "allow"},
			respErr: context.DeadlineExceeded,
		}
		srv := New(Config{SitesDir: sitesDir, WAF: waf})
		if err := srv.Apply(&agentpb.ApplyEdge{
			Version: "1",
			Hosts: []*agentpb.EdgeHost{{
				Host:           "wafclosed.example.com",
				WafProfileJson: makeProfile(true),
				Static: &agentpb.EdgeStatic{
					BundleId: "dep_waf_resp",
					Sha256:   res.SHA256,
				},
			}},
		}); err != nil {
			t.Fatal(err)
		}

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://wafclosed.example.com/", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 fail-closed WAFUnavailable, got %d", rec.Code)
		}
		if strings.Contains(rec.Body.String(), "Secret Static Body") {
			t.Fatalf("fail-closed static body leaked: %q", rec.Body.String())
		}
		if waf.released != 1 || srv.WAFResponse().Held != 0 {
			t.Fatalf("expected transaction released once and 0 held slots, got released=%d held=%d", waf.released, srv.WAFResponse().Held)
		}
	})

	t.Run("allows static response when fail-open and response inspection errors", func(t *testing.T) {
		waf := &recordingResponseWAF{
			fakeWAF: fakeWAF{action: "allow"},
			respErr: context.DeadlineExceeded,
		}
		srv := New(Config{SitesDir: sitesDir, WAF: waf})
		if err := srv.Apply(&agentpb.ApplyEdge{
			Version: "1",
			Hosts: []*agentpb.EdgeHost{{
				Host:           "wafopen.example.com",
				WafProfileJson: makeProfile(false),
				Static: &agentpb.EdgeStatic{
					BundleId: "dep_waf_resp",
					Sha256:   res.SHA256,
				},
			}},
		}); err != nil {
			t.Fatal(err)
		}

		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "https://wafopen.example.com/", nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Secret Static Body") {
			t.Fatalf("expected 200 fail-open response, got %d body=%q", rec.Code, rec.Body.String())
		}
		if waf.released != 1 || srv.WAFResponse().Held != 0 {
			t.Fatalf("expected transaction released once and 0 held slots, got released=%d held=%d", waf.released, srv.WAFResponse().Held)
		}
	})
}
