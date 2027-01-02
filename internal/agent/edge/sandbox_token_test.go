package edge

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/gatetoken"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSandboxPreviewAccessToken(t *testing.T) {
	const rawTok = "bsx_test-secret-preview-token-1234567890"
	sum := sha256.Sum256([]byte(rawTok))
	tokHash := hex.EncodeToString(sum[:])

	var seenAuth, seenSbxHdr, seenCookie, seenQuery string
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	srv := New(Config{
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return time.Unix(1_800_000_000, 0) },
	})
	srv.tr = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seenAuth = r.Header.Get("Authorization")
		seenSbxHdr = r.Header.Get(SandboxTokenHeader)
		seenCookie = r.Header.Get("Cookie")
		seenQuery = r.URL.RawQuery
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       io.NopCloser(strings.NewReader("hello sandbox")),
			Request:    r,
		}, nil
	})
	const previewHost = "abc12345-5173.acme.preview.example.com"
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version:        "0000000000000001-a",
		GatePublicKeys: [][]byte{pub},
		PanelUrl:       "https://panel.example.com",
		Hosts: []*agentpb.EdgeHost{{
			Host:             previewHost,
			OrgId:            "org_a",
			EnvId:            "sbx_abc12345",
			Protected:        true,
			CacheOff:         true,
			SandboxTokenHash: tokHash,
			Backends:         []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:41001", Weight: 1}},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Missing or invalid token on non-HTML request returns 401.
	req := httptest.NewRequest(http.MethodGet, "https://"+previewHost+"/api", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}

	bad := httptest.NewRequest(http.MethodGet, "https://"+previewHost+"/api", nil)
	bad.Header.Set("X-Forwarded-Proto", "https")
	bad.Header.Set(SandboxTokenHeader, "bsx_wrong")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, bad)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", rec.Code)
	}

	// 2. X-Berth-Sandbox-Token header admits request, strips itself, and preserves app Authorization.
	seenAuth, seenSbxHdr, seenCookie, seenQuery = "", "", "", ""
	okHdr := httptest.NewRequest(http.MethodGet, "https://"+previewHost+"/api?foo=1", nil)
	okHdr.Header.Set("X-Forwarded-Proto", "https")
	okHdr.Header.Set(SandboxTokenHeader, rawTok)
	okHdr.Header.Set("Authorization", "Bearer app-own-token")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, okHdr)
	if rec.Code != http.StatusOK || rec.Body.String() != "hello sandbox" {
		t.Fatalf("header auth status = %d body = %q", rec.Code, rec.Body.String())
	}
	if seenSbxHdr != "" {
		t.Fatalf("X-Berth-Sandbox-Token leaked to backend: %q", seenSbxHdr)
	}
	if seenAuth != "Bearer app-own-token" {
		t.Fatalf("app Authorization altered: got %q", seenAuth)
	}

	// 3. Authorization: Bearer <token> admits request and strips Authorization from backend.
	seenAuth = ""
	okBearer := httptest.NewRequest(http.MethodGet, "https://"+previewHost+"/api", nil)
	okBearer.Header.Set("X-Forwarded-Proto", "https")
	okBearer.Header.Set("Authorization", "Bearer "+rawTok)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, okBearer)
	if rec.Code != http.StatusOK {
		t.Fatalf("bearer auth status = %d, want 200", rec.Code)
	}
	if seenAuth != "" {
		t.Fatalf("sandbox bearer Authorization leaked to backend: %q", seenAuth)
	}

	// 4. Non-HTML request with query param admits directly and strips _berth_sandbox_token from backend query.
	seenQuery = ""
	okQuery := httptest.NewRequest(http.MethodGet, "https://"+previewHost+"/api?a=1&"+SandboxTokenParam+"="+rawTok+"&b=2", nil)
	okQuery.Header.Set("X-Forwarded-Proto", "https")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, okQuery)
	if rec.Code != http.StatusOK {
		t.Fatalf("query auth status = %d, want 200", rec.Code)
	}
	if strings.Contains(seenQuery, SandboxTokenParam) || seenQuery != "a=1&b=2" {
		t.Fatalf("backend query = %q, want a=1&b=2", seenQuery)
	}

	// 5. Browser HTML request with query param sets __Host-berth_sandbox cookie and 302-redirects without token.
	browserReq := httptest.NewRequest(http.MethodGet, "https://"+previewHost+"/page?x=1&"+SandboxTokenParam+"="+rawTok, nil)
	browserReq.Header.Set("X-Forwarded-Proto", "https")
	browserReq.Header.Set("Accept", "text/html")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, browserReq)
	if rec.Code != http.StatusFound {
		t.Fatalf("browser query redirect status = %d, want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/page?x=1" {
		t.Fatalf("redirect Location = %q, want /page?x=1", loc)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("redirect Cache-Control = %q, want no-store", cc)
	}
	if rp := rec.Header().Get("Referrer-Policy"); rp != "no-referrer" {
		t.Fatalf("redirect Referrer-Policy = %q, want no-referrer", rp)
	}
	cookies := rec.Result().Cookies()
	var sbxCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == hostPrefix+sandboxBase {
			sbxCookie = c
		}
	}
	if sbxCookie == nil || sbxCookie.Value != rawTok || !sbxCookie.HttpOnly || !sbxCookie.Secure {
		t.Fatalf("expected secure HttpOnly %s cookie, got %+v", hostPrefix+sandboxBase, sbxCookie)
	}

	// 6. Subsequent browser request with cookie is admitted and berth_sandbox cookie is stripped from upstream.
	seenCookie = ""
	followUp := httptest.NewRequest(http.MethodGet, "https://"+previewHost+"/page?x=1", nil)
	followUp.Header.Set("X-Forwarded-Proto", "https")
	followUp.Header.Set("Accept", "text/html")
	followUp.AddCookie(sbxCookie)
	followUp.AddCookie(&http.Cookie{Name: "app_session", Value: "keep-me"})
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, followUp)
	if rec.Code != http.StatusOK {
		t.Fatalf("cookie follow-up status = %d, want 200", rec.Code)
	}
	if strings.Contains(seenCookie, sandboxBase) || !strings.Contains(seenCookie, "app_session=keep-me") {
		t.Fatalf("upstream Cookie = %q, want app_session=keep-me without %s", seenCookie, sandboxBase)
	}
}

func TestSandboxPreviewTokenHygiene(t *testing.T) {
	const (
		rawTok      = "bsx_hygiene-secret-preview-token-987654"
		previewHost = "hyg12345-5173.acme.preview.example.com"
	)
	sum := sha256.Sum256([]byte(rawTok))
	tokHash := hex.EncodeToString(sum[:])

	now := time.Unix(1_800_000_000, 0)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	waf := &fakeWAF{action: "allow"}
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	ws := core.DefaultWAFSettings()
	ws.Production.Enabled = true
	profile := core.EffectiveWAF(p, ws, core.EnvProduction, nil)
	wafJSON, _ := json.Marshal(profile)

	var seenAuth, seenSbxHdr, seenQuery string
	srv := New(Config{
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return now },
		WAF: waf,
	})
	srv.tr = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seenAuth = r.Header.Get("Authorization")
		seenSbxHdr = r.Header.Get(SandboxTokenHeader)
		seenQuery = r.URL.RawQuery
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       io.NopCloser(strings.NewReader("ok")),
			Request:    r,
		}, nil
	})
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version:        "0000000000000002-a",
		GatePublicKeys: [][]byte{pub},
		PanelUrl:       "https://panel.example.com",
		Hosts: []*agentpb.EdgeHost{{
			Host:             previewHost,
			OrgId:            "org_a",
			EnvId:            "sbx_hyg12345",
			Protected:        true,
			CacheOff:         true,
			SandboxTokenHash: tokHash,
			WafProfileJson:   wafJSON,
			Backends:         []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:41002", Weight: 1}},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	gateTok, err := gatetoken.Sign(priv, gatetoken.Claims{
		Type:  gatetoken.TypeGate,
		Host:  previewHost,
		Org:   "org_a",
		Env:   "sbx_hyg12345",
		Sub:   "usr_1",
		Email: "dev@example.com",
		Nonce: testNonce,
		IAT:   now.Add(-time.Minute).Unix(),
		Exp:   now.Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	gateCookieHdr := hostPrefix + gateBase + "=" + gateTok + "; " + hostPrefix + bindBase + "=" + testBind

	// 1. Valid gate cookie authenticates first, yet sandbox Bearer token, bsx_ Bearer token,
	//    and X-Berth-Sandbox-Token MUST still be stripped from upstream and from WAF inspection.
	for _, tc := range []struct {
		name     string
		authz    string
		wantAuth string
	}{
		{"matching sandbox bearer stripped", "Bearer " + rawTok, ""},
		{"bsx-prefixed bearer stripped", "Bearer bsx_rotated_or_stale_token", ""},
		{"app bearer preserved", "Bearer app-own-token", "Bearer app-own-token"},
	} {
		t.Run("gate_cookie/"+tc.name, func(t *testing.T) {
			seenAuth, seenSbxHdr, seenQuery = "", "", ""
			waf.called = false
			srv.wafKnown = wafVerdicts{} // the WAF is shown two of these requests alike
			req := httptest.NewRequest(http.MethodGet, "https://"+previewHost+"/api?keep=1&"+SandboxTokenParam+"="+rawTok, nil)
			req.Header.Set("X-Forwarded-Proto", "https")
			req.Header.Set("Cookie", gateCookieHdr+"; "+hostPrefix+sandboxBase+"="+rawTok)
			req.Header.Set("Authorization", tc.authz)
			req.Header.Set(SandboxTokenHeader, rawTok)
			req.Header["X_Berth_Sandbox_Token"] = []string{rawTok}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if seenAuth != tc.wantAuth {
				t.Fatalf("upstream Authorization = %q, want %q", seenAuth, tc.wantAuth)
			}
			if seenSbxHdr != "" {
				t.Fatalf("upstream %s leaked: %q", SandboxTokenHeader, seenSbxHdr)
			}
			if seenQuery != "keep=1" {
				t.Fatalf("upstream query = %q, want keep=1", seenQuery)
			}
			if !waf.called {
				t.Fatal("expected WAF Inspect to be called")
			}
			if strings.Contains(waf.request.URI, rawTok) || strings.Contains(waf.request.URI, SandboxTokenParam) {
				t.Fatalf("WAF URI leaked sandbox token: %q", waf.request.URI)
			}
			if waf.request.URI != "/api?keep=1" {
				t.Fatalf("WAF URI = %q, want /api?keep=1", waf.request.URI)
			}
			if got := waf.request.Headers.Get(SandboxTokenHeader); got != "" {
				t.Fatalf("WAF saw %s: %q", SandboxTokenHeader, got)
			}
			if got := waf.request.Headers["X_Berth_Sandbox_Token"]; len(got) > 0 {
				t.Fatalf("WAF saw underscore X_Berth_Sandbox_Token: %v", got)
			}
			if got := waf.request.Headers.Get("Authorization"); got != tc.wantAuth {
				t.Fatalf("WAF Authorization = %q, want %q", got, tc.wantAuth)
			}
			if strings.Contains(waf.request.Headers.Get("Cookie"), rawTok) {
				t.Fatalf("WAF Cookie leaked sandbox token: %q", waf.request.Headers.Get("Cookie"))
			}
		})
	}

	// 2. X-Berth-Sandbox-Token authenticates first, yet an accompanying sandbox Bearer token
	//    is still stripped from both upstream and WAF.
	seenAuth, seenSbxHdr = "", ""
	waf.called = false
	req := httptest.NewRequest(http.MethodGet, "https://"+previewHost+"/api", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set(SandboxTokenHeader, rawTok)
	req.Header.Set("Authorization", "Bearer "+rawTok)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if seenAuth != "" {
		t.Fatalf("sandbox Authorization leaked when X-Berth-Sandbox-Token authenticated first: %q", seenAuth)
	}
	if got := waf.request.Headers.Get("Authorization"); got != "" {
		t.Fatalf("WAF saw sandbox Authorization when X-Berth-Sandbox-Token authenticated first: %q", got)
	}

	// 3. Member redirect stripping _berth_sandbox_token also sets Cache-Control: no-store and Referrer-Policy: no-referrer.
	memRedir := httptest.NewRequest(http.MethodGet, "https://"+previewHost+"/dash?ok=1&"+SandboxTokenParam+"="+rawTok, nil)
	memRedir.Header.Set("X-Forwarded-Proto", "https")
	memRedir.Header.Set("Accept", "text/html")
	memRedir.Header.Set("Cookie", gateCookieHdr)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, memRedir)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/dash?ok=1" {
		t.Fatalf("member redirect = %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("member redirect headers: cc=%q rp=%q", rec.Header().Get("Cache-Control"), rec.Header().Get("Referrer-Policy"))
	}
}

func TestServeStaticStripsSandboxTokenParam(t *testing.T) {
	sitesDir := t.TempDir()
	res := buildTestBundle(t, sitesDir, "dep_sbx_redir", map[string]string{
		"index.html": "<h1>ok</h1>",
		"_redirects": "/old https://other.example/dest 302\n",
	})
	s := New(Config{SitesDir: sitesDir})
	if err := s.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host: "sbx-static.example.com",
			Static: &agentpb.EdgeStatic{
				BundleId: "dep_sbx_redir",
				Sha256:   res.SHA256,
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "https://sbx-static.example.com/old?foo=1&"+SandboxTokenParam+"=bsx_secret&"+ShareParam+"=shr_secret&bar=2", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302, got %d", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if strings.Contains(loc, "bsx_secret") || strings.Contains(loc, SandboxTokenParam) || strings.Contains(loc, ShareParam) {
		t.Fatalf("preview token leaked into static redirect Location: %q", loc)
	}
	if loc != "https://other.example/dest?foo=1&bar=2" {
		t.Fatalf("unexpected redirect Location: %q", loc)
	}
}
