package edge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/gatetoken"
)

func artifactSite() *agentpb.EdgeStatic {
	return &agentpb.EdgeStatic{BundleId: "live", Sha256: strings.Repeat("a", 64), StateEnabled: true}
}

func applyArtifact(t *testing.T, s *Server, version string, site *agentpb.EdgeStatic) {
	t.Helper()
	var hosts []*agentpb.EdgeHost
	for _, name := range []string{"demo.example.org", "alias.example.org"} {
		hosts = append(hosts, &agentpb.EdgeHost{Host: name, OrgId: "org_a", ServiceId: "svc_web", EnvId: "env_1", Static: site})
	}
	if err := s.Apply(&agentpb.ApplyEdge{Version: version, Hosts: hosts}); err != nil {
		t.Fatal(err)
	}
}

func TestArtifactStateValidation(t *testing.T) {
	var calls int
	s := New(Config{ArtifactState: func(ctx context.Context, req *agentpb.ArtifactStateRequest) (*agentpb.ArtifactStateResponse, error) {
		calls++
		if req.OrgId != "org_a" || req.EnvId != "env_1" || req.ServiceId != "svc_web" || req.Host != "demo.example.org" || req.Member {
			t.Errorf("unexpected scope: %q %q %q %q %t", req.OrgId, req.EnvId, req.ServiceId, req.Host, req.Member)
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Error("state RPC has no deadline")
		}
		switch req.Key {
		case "invalid":
			return &agentpb.ArtifactStateResponse{Status: 200, Value: []byte("private")}, nil
		case "error":
			return nil, errors.New("private")
		case "absent":
			return &agentpb.ArtifactStateResponse{Status: 404, Value: []byte("private")}, nil
		case "counter.x-1_y":
		default:
			t.Errorf("unexpected key %q", req.Key)
		}
		switch req.Method {
		case "GET":
			return &agentpb.ArtifactStateResponse{Status: 200, Value: []byte(`{"n":3}`)}, nil
		case "PUT":
			if len(req.Value) != stateMaxValue {
				t.Errorf("PUT value size %d", len(req.Value))
			}
		case "DELETE":
			if len(req.Value) != 0 {
				t.Error("unexpected value")
			}
		default:
			t.Errorf("unexpected method %s", req.Method)
		}
		return &agentpb.ArtifactStateResponse{Status: 204}, nil
	}})
	defer s.staticPool.close()
	const key = "counter.x-1_y"
	applyArtifact(t, s, "1", &agentpb.EdgeStatic{Waiting: true, StateEnabled: true})
	if rec := requestStaticSite(s, "GET", statePath+key); rec.Code != 404 {
		t.Fatalf("waiting site exposed state: %d", rec.Code)
	}
	site := artifactSite()
	site.StateEnabled = false
	applyArtifact(t, s, "2", site)
	if rec := requestStaticSite(s, "GET", statePath+key); rec.Code != 404 {
		t.Fatalf("disabled state: %d", rec.Code)
	}
	applyArtifact(t, s, "3", artifactSite())
	if rec := requestStaticSite(s, "DELETE", statePath+key); rec.Code != 403 || calls != 0 {
		t.Fatalf("anonymous write reached private state: %d", rec.Code)
	}
	site = artifactSite()
	site.StatePublicWrite = true
	applyArtifact(t, s, "4", site)
	full := "\"" + strings.Repeat("a", stateMaxValue-2) + "\""
	for _, tc := range []struct {
		method, key, body, origin string
		status                    int
		rpc                       bool
	}{
		{"GET", key, "", "", 200, true},
		{"GET", "", "", "", 400, false},
		{"GET", "..", "", "", 400, false},
		{"GET", "bad%2Fkey", "", "", 400, false},
		{"GET", "artifact:other:key", "", "", 400, false},
		{"GET", strings.Repeat("x", 129), "", "", 400, false},
		{"POST", key, "", "", 405, false},
		{"PUT", key, "{", "", 400, false},
		{"PUT", key, "\"\xff\"", "", 400, false},
		{"PUT", key, full + " ", "", 413, false},
		{"PUT", key, full, "https://other.example.org", 403, false},
		{"DELETE", key, "", "null", 403, false},
		{"PUT", key, full, "https://demo.example.org", 204, true},
		{"DELETE", key, "", "", 204, true},
		{"GET", "absent", "", "", 404, true},
		{"GET", "error", "", "", 503, true},
		{"GET", "invalid", "", "", 502, true},
	} {
		start := calls
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, "https://demo.example.org"+statePath+tc.key, strings.NewReader(tc.body))
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("X-Forwarded-Proto", "https")
		s.ServeHTTP(rec, req)
		if rec.Code != tc.status || (calls != start) != tc.rpc || strings.Contains(rec.Body.String(), "private") {
			t.Errorf("%s %q: status=%d, RPC=%t, want %d, %t", tc.method, tc.key, rec.Code, calls != start, tc.status, tc.rpc)
		}
		if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("state headers: %v", rec.Header())
		}
		if tc.status == 200 && (rec.Body.String() != `{"n":3}` || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json")) {
			t.Errorf("GET response: %q %v", rec.Body.String(), rec.Header())
		}
	}
}

func TestArtifactStateRate(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := New(Config{Now: func() time.Time { return now }, ArtifactState: func(_ context.Context, req *agentpb.ArtifactStateRequest) (*agentpb.ArtifactStateResponse, error) {
		return &agentpb.ArtifactStateResponse{Status: 200, Value: []byte("true")}, nil
	}})
	defer s.staticPool.close()
	site := artifactSite()
	site.StatePublicWrite = true
	applyArtifact(t, s, "1", site)
	check := func(method, ip string, n, want int) {
		t.Helper()
		target := fmt.Sprintf("https://alias.example.org%skey%d", statePath, n)
		if n%2 == 0 {
			target = strings.Replace(target, "alias.", "demo.", 1)
		}
		req := httptest.NewRequest(method, target, strings.NewReader("null"))
		req.RemoteAddr = ip + ":9876"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", n))
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != want || want == 429 && rec.Header().Get("Retry-After") == "" {
			t.Fatalf("%s %s request %d: %d want %d", method, ip, n, rec.Code, want)
		}
	}
	const ip = "192.0.2.10"
	for i := 0; i < stateWritesPerMinute; i++ {
		check("PUT", ip, i, 200)
	}
	applyArtifact(t, s, "2", site)
	check("DELETE", ip, 21, 429)
	check("PUT", "192.0.2.11", 22, 200)
	for i := 0; i < stateReadsPerMinute; i++ {
		check("GET", ip, i, 200)
	}
	check("GET", ip, 61, 429)
	now = now.Add(2 * time.Minute)
	check("PUT", ip, 1, 200)
}

func TestArtifactGate(t *testing.T) {
	f := newFixtureCfg(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(201) }), func(h *agentpb.EdgeHost) {
		h.Static = artifactSite()
		h.Static.ProxyRoutes = []*agentpb.EdgeStaticProxy{{Prefix: "/api/", ServiceId: "svc_private", Protected: true, Backends: h.Backends}}
		h.Backends = nil
	}, func(c *Config) {
		c.ArtifactState = func(_ context.Context, r *agentpb.ArtifactStateRequest) (*agentpb.ArtifactStateResponse, error) {
			if r.Method == "GET" && !r.Member {
				return &agentpb.ArtifactStateResponse{Status: 200, Value: []byte("null")}, nil
			}
			if !r.Member {
				t.Error("non-member reached write RPC")
			}
			return &agentpb.ArtifactStateResponse{Status: 204}, nil
		}
	})
	share := shareBase + "=" + f.token(gatetoken.Claims{Type: gatetoken.TypeShare, JTI: "shr_1"})
	login := member(f.gateToken())
	for _, tc := range []struct {
		method, path, cookie string
		want                 int
	}{
		{"GET", statePath + "test", "", 401},
		{"GET", statePath + "test", share, 200},
		{"PUT", statePath + "test", share, 403},
		{"PUT", statePath + "test", login, 204},
		{"GET", "/api/private", share, 403},
		{"GET", "/api/private", login, 201},
	} {
		resp := f.do(tc.method, tc.path, map[string]string{"Cookie": tc.cookie}, strings.NewReader("null"))
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}
	if f.count() != 1 || f.last().Header.Get("Cookie") != "" {
		t.Fatal("unexpected backend request or gate cookie forwarded")
	}
}

func TestArtifactProxyDispatch(t *testing.T) {
	var calls int
	dir := t.TempDir()
	res := buildTestBundle(t, dir, "live", map[string]string{"index.html": "site", "api/example": "asset"})
	s := New(Config{SitesDir: dir, Transport: geoTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "payload" || r.Host != "demo.example.org" || r.Header.Get("Cookie") != "" || r.Header.Get(UserHeader) != "" || r.Method != "POST" {
			t.Errorf("unexpected upstream request: %s %s %q", r.Method, r.Host, body)
		}
		return &http.Response{Request: r, StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(r.URL.String()))}, nil
	})})
	defer s.staticPool.close()
	site := artifactSite()
	site.Sha256 = res.SHA256
	site.ProxyRoutes = []*agentpb.EdgeStaticProxy{
		{Prefix: "/api/", ServiceId: "svc_http", Backends: []*agentpb.EdgeBackend{{Url: "http://10.0.0.1:3000"}}},
		{Prefix: "/api/v2/", StripPrefix: true, ServiceId: "svc_worker", Backends: []*agentpb.EdgeBackend{{Url: "http://10.0.0.2:8080"}}},
		{Prefix: "/api/private/", ServiceId: "svc_private", Protected: true},
		{Prefix: "/api/offline/", ServiceId: "svc_unavailable"},
	}
	applyArtifact(t, s, "1", site)
	if rec := requestStaticSite(s, "GET", "/"); rec.Code != 200 || rec.Body.String() != "site" {
		t.Fatalf("static route: %d %s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		path string
		want int
		url  string
	}{
		{"/api/example?_berth_share=secret&ok=1", 200, "http://10.0.0.1:3000/api/example?ok=1"},
		{"/api/v2/example?a=1", 200, "http://10.0.0.2:8080/example?a=1"},
		{"/api/v2/", 200, "http://10.0.0.2:8080/"},
		{"/api/v2/%2e%2e/x", 400, ""},
		{"/api//other.invalid", 400, ""},
		{"/api/private/data", 403, ""},
		{"/api/offline/data", 503, ""},
	} {
		req := httptest.NewRequest("POST", "https://demo.example.org"+tc.path, strings.NewReader("payload"))
		req.Header.Set(UserHeader, "spoof")
		req.Header.Set("Cookie", shareBase+"=secret")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != tc.want || tc.url != "" && rec.Body.String() != tc.url {
			t.Errorf("%s: status %d, want %d, upstream %.120s", tc.path, rec.Code, tc.want, rec.Body.String())
		}
	}
	if calls != 3 {
		t.Errorf("expected 3 proxied requests, got %d", calls)
	}
}

func TestArtifactProxyRejectsUnsafeRoute(t *testing.T) {
	for _, tc := range []struct{ prefix, id, url string }{
		{"/api/", "svc_web", "http://10.0.0.1:8080"},
		{"/_berth/state/", "svc_api", "http://10.0.0.1:8080"},
		{"/api/../", "svc_api", "http://10.0.0.1:8080"},
		{"/api/", "svc_api", "http://metadata.invalid:80"},
		{"/api/", "svc_api", "http://169.254.169.254:80"},
		{"/api/", "svc_api", "http://foo@10.0.0.1:80"},
		{"/api/", "svc_api", "http://10.0.0.1:80/path"},
		{"/api/", "svc_api", "http://10.0.0.1:0"},
	} {
		h := &agentpb.EdgeHost{ServiceId: "svc_web", Static: artifactSite()}
		h.Static.ProxyRoutes = []*agentpb.EdgeStaticProxy{{Prefix: tc.prefix, ServiceId: tc.id, Backends: []*agentpb.EdgeBackend{{Url: tc.url}}}}
		if err := new(staticHost).compileProxies(h); err == nil {
			t.Errorf("accepted unsafe route %+v", tc)
		}
	}
}
