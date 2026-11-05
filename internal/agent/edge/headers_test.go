package edge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"net/textproto"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/errorpage"
)

func TestResponseHeaders(t *testing.T) {
	tag := errorpage.NodeTag("")
	spoofing := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "nginx")
		w.Header().Set("X-Berth-Error", "UPSTREAM_ERROR")
		w.Header().Set("X-Berth-Id", "spoofed")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(pageHTML))
	})
	cases := []struct {
		name       string
		app        http.Handler
		mod        func(*agentpb.EdgeHost)
		hdr        map[string]string
		path       string
		status     int
		errCode    string
		deployment string
	}{
		{
			name:       "proxied: app headers replaced, deployment in id",
			app:        spoofing,
			mod:        func(h *agentpb.EdgeHost) { h.Protected = false; h.Deployment.DeploymentId = "dep_1" },
			path:       "/",
			status:     http.StatusOK,
			deployment: "dep_1",
		},
		{
			name:    "protected without sign-in",
			app:     htmlApp(),
			hdr:     map[string]string{"Accept": "application/json"},
			path:    "/",
			status:  http.StatusUnauthorized,
			errCode: "PREVIEW_PROTECTED",
		},
		{
			name:    "no backend",
			app:     htmlApp(),
			mod:     func(h *agentpb.EdgeHost) { h.Protected = false; h.Backends = nil },
			path:    "/",
			status:  http.StatusServiceUnavailable,
			errCode: "DEPLOYMENT_NOT_READY",
		},
		{
			name: "backend refused",
			app:  htmlApp(),
			mod: func(h *agentpb.EdgeHost) {
				h.Protected = false
				h.Backends = []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:1"}}
			},
			path:    "/",
			status:  http.StatusBadGateway,
			errCode: "UPSTREAM_ERROR",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, tt.app, tt.mod)
			resp := f.do("GET", tt.path, tt.hdr, nil)
			if resp.StatusCode != tt.status {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.status)
			}
			if got := resp.Header.Get("Server"); got != "Berth" {
				t.Fatalf("Server = %q", got)
			}
			if got := resp.Header.Get("X-Berth-Error"); got != tt.errCode {
				t.Fatalf("X-Berth-Error = %q, want %q", got, tt.errCode)
			}
			id := strings.Split(resp.Header.Get("X-Berth-Id"), "::")
			if len(id) != 3 || id[0] != tag || id[2] == "" {
				t.Fatalf("X-Berth-Id = %q", resp.Header.Get("X-Berth-Id"))
			}
			if tt.deployment != "" {
				if id[1] != tt.deployment {
					t.Fatalf("X-Berth-Id deployment = %q", id[1])
				}
				if got := f.last().Header.Get(RequestIDHeader); got != id[2] {
					t.Fatalf("app saw request id %q, response carries %q", got, id[2])
				}
			}
		})
	}
}

func TestUnknownHostNotFound(t *testing.T) {
	f := newFixture(t, htmlApp(), nil)
	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "unknown.example.com"
	rec := httptest.NewRecorder()
	f.edge.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || rec.Header().Get("X-Berth-Error") != "NOT_FOUND" || rec.Header().Get("Server") != "Berth" {
		t.Fatalf("status %d, headers %v", rec.Code, rec.Header())
	}
}

func TestProtectedJSONErrorBody(t *testing.T) {
	f := newFixture(t, htmlApp(), nil)
	resp := f.do("GET", "/", map[string]string{"Accept": "application/json"}, nil)
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != "PREVIEW_PROTECTED" {
		t.Fatalf("code = %q", body.Error.Code)
	}
}

func TestApplicationErrorsPassThrough(t *testing.T) {
	for _, code := range []int{500, 502, 503, 504} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			f := newFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"application":"original error"}`))
			}), func(h *agentpb.EdgeHost) { h.Protected = false; h.Toolbar = false })
			resp := f.do("GET", "/", nil, nil)
			defer resp.Body.Close()
			var body map[string]string
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != code || resp.Header.Get("X-Berth-Error") != "" || body["application"] != "original error" {
				t.Fatalf("application error replaced: %d %v", resp.StatusCode, body)
			}
		})
	}
}

func TestAllUnhealthyBackendsReturnPlatform503(t *testing.T) {
	f := newFixture(t, htmlApp(), func(h *agentpb.EdgeHost) { h.Protected = false })
	p := newPool([]*backend{{addr: strings.TrimPrefix(f.backend.URL, "http://"), weight: 100, unhealthy: true}}, "/ready")
	req := httptest.NewRequest("GET", "http://example.test/", nil)
	_, err := (&poolTransport{base: http.DefaultTransport, now: func() time.Time { return time.Now() }}).RoundTrip(req.WithContext(context.WithValue(req.Context(), poolKey{}, p)))
	if !errors.Is(err, errNoBackend) {
		t.Fatalf("all unhealthy should return no-backend error: %v", err)
	}
	// Exercise the same error through the real edge response handler.
	for _, entry := range f.edge.tab.Load().hosts {
		for _, b := range entry.pool.backends {
			entry.pool.setHealthy(b, false)
		}
	}
	resp := f.do("GET", "/", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 503 || resp.Header.Get("X-Berth-Error") != "DEPLOYMENT_NOT_READY" {
		t.Fatalf("platform unavailable: %d %v", resp.StatusCode, resp.Header)
	}
}

func TestClientIdentityHeaders(t *testing.T) {
	var got http.Header
	s := New(Config{Geo: geoFunc(func(ip netip.Addr) string {
		if ip.String() == "2001:db8::1" {
			return "US"
		}
		return ""
	}), Transport: geoTransport(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Clone()
		return &http.Response{StatusCode: 200, Header: http.Header{"X_Berth_Client_Ip": {"spoof"}, "X-Berth-Client-Country": {"spoof"}}, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
	})})
	profile, _ := json.Marshal(core.GeoProfile{DefaultNode: "control", ClientIP: core.WAFClientIP{Mode: "cloudflare", TrustedCIDRs: []string{"173.245.48.0/20"}}})
	if err := s.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "app.example", GeoProfileJson: profile, Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9001", Weight: 1}}}}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, remote, xff, cf, ip, country string }{
		{"trusted proxy", "127.0.0.1:1234", "173.245.48.1", "2001:db8::1", "2001:db8::1", "US"},
		{"untrusted proxy", "127.0.0.1:1234", "198.51.100.1", "2001:db8::1", "198.51.100.1", ""},
		{"direct IPv6", "[2001:db8::1]:1234", "173.245.48.1", "198.51.100.2", "2001:db8::1", "US"},
		{"no safe source", "127.0.0.1:1234", "invalid", "2001:db8::1", "", ""},
		{"unknown peer", "bad", "2001:db8::1", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "http://app.example/", nil)
			r.RemoteAddr = tc.remote
			r.Header.Set("X-Forwarded-For", tc.xff)
			r.Header.Set("CF-Connecting-IP", tc.cf)
			r.Header["x_berth_client_ip"] = []string{"fake"}
			r.Header["x-berth-client-country"] = []string{"fake"}
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != 200 || got.Get(ClientIPHeader) != tc.ip || got.Get(ClientCountryHeader) != tc.country || got.Get("X_Berth_Client_Ip") != "" {
				t.Fatalf("status %d headers %v", w.Code, got)
			}
			if w.Header().Get(ClientIPHeader) != "" || w.Header().Get("X_Berth_Client_Ip") != "" || w.Header().Get(ClientCountryHeader) != "" {
				t.Fatalf("response headers %v", w.Header())
			}
		})
	}
	s.cfg.Geo = nil
	r := httptest.NewRequest("GET", "http://app.example/", nil)
	r.RemoteAddr = "198.51.100.5:1234"
	s.ServeHTTP(httptest.NewRecorder(), r)
	if got.Get(ClientIPHeader) != "198.51.100.5" || got.Get(ClientCountryHeader) != "" {
		t.Fatalf("no database: %v", got)
	}
}

func TestClientIdentityVaryIsNotCached(t *testing.T) {
	for _, field := range []string{ClientIPHeader, ClientCountryHeader, "x_berth_client_ip"} {
		h := http.Header{"Cache-Control": {"public, max-age=60"}, "Vary": {field}}
		if _, ok := responsePolicy(200, h, time.Now(), time.Now()); ok {
			t.Fatalf("cached Vary %s", field)
		}
	}
}

func TestClientIdentityVaryThroughCache(t *testing.T) {
	f := cacheFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("Vary", ClientIPHeader)
		_, _ = w.Write([]byte(r.Header.Get(ClientIPHeader)))
	}), nil)
	for _, ip := range []string{"203.0.113.1", "203.0.113.2"} {
		resp := f.do("GET", "/", map[string]string{"X-Forwarded-For": ip}, nil)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(resp.Header.Get("Cache-Control"), "private") {
			t.Fatalf("shared cache allowed: %v", resp.Header)
		}
		if err != nil || string(body) != ip {
			t.Fatalf("ip %s got %q err %v", ip, body, err)
		}
	}
}

func TestCloudflareIdentityWithoutProfiles(t *testing.T) {
	var got http.Header
	s := New(Config{Geo: geoFunc(func(netip.Addr) string { return "JP" }), Transport: geoTransport(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Clone()
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
	})})
	if err := s.Apply(&agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "app.example", Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9001", Weight: 1}}}}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, remote, chain, country, ip, wantCountry string }{
		{"cf IPv4", "127.0.0.1:4", "173.245.48.1", "US", "203.0.113.7", "US"},
		{"cf IPv6", "[::1]:4", "2606:4700::1", "GB", "203.0.113.7", "GB"},
		{"forged", "127.0.0.1:4", "198.51.100.1", "US", "198.51.100.1", "JP"},
		{"external direct", "198.51.100.2:4", "173.245.48.1", "US", "198.51.100.2", "JP"},
		{"unknown country", "127.0.0.1:4", "173.245.48.1", "XX", "203.0.113.7", "JP"},
		{"invalid country", "127.0.0.1:4", "173.245.48.1", "T1", "203.0.113.7", "JP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "http://app.example/", nil)
			r.RemoteAddr = tc.remote
			r.Header.Set("X-Forwarded-For", tc.chain)
			r.Header.Set("CF-Connecting-IP", "203.0.113.7")
			r.Header.Set("CF-IPCountry", tc.country)
			s.ServeHTTP(httptest.NewRecorder(), r)
			if got.Get(ClientIPHeader) != tc.ip || got.Get(ClientCountryHeader) != tc.wantCountry {
				t.Fatalf("headers %v", got)
			}
		})
	}
}

func TestIdentityResponseEarlyHintsAndTrailers(t *testing.T) {
	f := newFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X_Berth_Client_Anything", "leak")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Del("X_Berth_Client_Anything")
		w.Header().Add("Trailer", "X-Berth-Client-Ip, X_Berth_Client_Country, X-Safe")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok"))
		w.Header().Set("X-Berth-Client-Ip", "leak")
		w.Header().Set("X_Berth_Client_Country", "leak")
		w.Header().Set("X-Safe", "safe")
	}), func(h *agentpb.EdgeHost) { h.Protected = false; h.Toolbar = false })
	direct, err := http.Get(f.backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(direct.Body)
	direct.Body.Close()
	if err != nil || direct.Trailer.Get("X-Safe") != "safe" {
		t.Fatalf("direct trailer %v, error %v", direct.Trailer, err)
	}
	var early textproto.MIMEHeader
	req, _ := http.NewRequest("GET", f.url+"/", nil)
	req.Host = host
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{Got1xxResponse: func(_ int, h textproto.MIMEHeader) error { early = h; return nil }}))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
	if early == nil || early.Get("X_Berth_Client_Anything") != "" || resp.Trailer.Get("X-Berth-Client-Ip") != "" || resp.Trailer.Get("X_Berth_Client_Country") != "" || resp.Trailer.Get("X-Safe") != "safe" {
		t.Fatalf("early %v trailer %v", early, resp.Trailer)
	}
}

func TestGlobalPolicyCustomAndCloudflarePrecedence(t *testing.T) {
	var got string
	state := filepath.Join(t.TempDir(), "state.json")
	cfg := Config{StateFile: state, Transport: geoTransport(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Get(ClientIPHeader)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
	})}
	s := New(cfg)
	policy := core.WAFClientIP{Mode: "custom", Header: "True-Client-IP", TrustedCIDRs: []string{"10.0.0.0/8"}}
	ae := &agentpb.ApplyEdge{Version: "2", Hosts: []*agentpb.EdgeHost{{Host: "app.example", Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9001", Weight: 1}}}}}
	if err := s.ApplyWithClientIP(ae, &policy); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyWithClientIP(&agentpb.ApplyEdge{Version: "1"}, nil); !errors.Is(err, ErrStale) {
		t.Fatalf("stale: %v", err)
	}
	for _, server := range []*Server{s, New(cfg)} {
		for _, tc := range []struct{ chain, cf, want string }{{"10.0.0.1", "203.0.113.1", "198.51.100.7"}, {"173.245.48.1", "203.0.113.1", "203.0.113.1"}} {
			r := httptest.NewRequest("GET", "http://app.example/", nil)
			r.RemoteAddr = "127.0.0.1:4"
			r.Header.Set("X-Forwarded-For", tc.chain)
			r.Header.Set("CF-Connecting-IP", tc.cf)
			r.Header.Set("True-Client-IP", "198.51.100.7")
			server.ServeHTTP(httptest.NewRecorder(), r)
			if got != tc.want {
				t.Fatalf("chain %s: %q", tc.chain, got)
			}
		}
	}
}

func TestIdentityTrailersPreserveOrdinaryTrailers(t *testing.T) {
	for _, cacheOff := range []bool{false, true} {
		t.Run(fmt.Sprintf("cacheOff=%t", cacheOff), func(t *testing.T) {
			calls := 0
			f := cacheFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Cache-Control", "public, max-age=60")
				w.Header().Set("Trailer", "X-Safe, X-Berth-Client-Other")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("body"))
				w.Header().Set("X-Safe", "safe")
				w.Header().Set("X-Berth-Client-Other", "secret")
				w.Header().Set(http.TrailerPrefix+"X-Late", "late")
				w.Header().Set(http.TrailerPrefix+"X_Berth_Client_Late", "secret")
			}), func(h *agentpb.EdgeHost) { h.CacheOff = cacheOff })
			for range 2 {
				resp := f.do("GET", "/", nil, nil)
				_, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || resp.Trailer.Get("X-Safe") != "safe" || resp.Trailer.Get("X-Late") != "late" || resp.Trailer.Get("X-Berth-Client-Other") != "" || resp.Trailer.Get("X_Berth_Client_Late") != "" {
					t.Fatalf("trailers %v, err %v", resp.Trailer, err)
				}
			}
			if calls != 2 {
				t.Fatalf("trailer response was cached: %d calls", calls)
			}
		})
	}
}

func TestCloudflarePolicyRangesReplaceBuiltIn(t *testing.T) {
	var got string
	s := New(Config{Transport: geoTransport(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Get(ClientIPHeader)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
	})})
	// A refreshed list that added 192.0.2.0/24 and withdrew the built-in 173.245.48.0/20.
	policy := core.WAFClientIP{Mode: "cloudflare", TrustedCIDRs: []string{"192.0.2.0/24"}}
	ae := &agentpb.ApplyEdge{Version: "1", Hosts: []*agentpb.EdgeHost{{Host: "app.example", Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9001", Weight: 1}}}}}
	if err := s.ApplyWithClientIP(ae, &policy); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ chain, want string }{{"192.0.2.9", "203.0.113.1"}, {"173.245.48.1", "173.245.48.1"}} {
		r := httptest.NewRequest("GET", "http://app.example/", nil)
		r.RemoteAddr = "127.0.0.1:4"
		r.Header.Set("X-Forwarded-For", tc.chain)
		r.Header.Set("CF-Connecting-IP", "203.0.113.1")
		s.ServeHTTP(httptest.NewRecorder(), r)
		if got != tc.want {
			t.Fatalf("chain %s: %q", tc.chain, got)
		}
	}
}
