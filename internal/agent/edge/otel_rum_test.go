package edge

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/gatetoken"
)

type fakeOTelRUM struct {
	mu    sync.Mutex
	calls []struct {
		profile         core.OTelRUMProfile
		contentType     string
		contentEncoding string
		body            []byte
	}
}

func (f *fakeOTelRUM) IngestRUM(_ context.Context, p *core.OTelRUMProfile, ct, ce string, body []byte) (int, string, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, struct {
		profile         core.OTelRUMProfile
		contentType     string
		contentEncoding string
		body            []byte
	}{profile: *p, contentType: ct, contentEncoding: ce, body: append([]byte(nil), body...)})
	return http.StatusOK, "application/json", []byte(`{}`), nil
}

func TestEdgeOTelRUMOriginAllowlistAndLimits(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	fake := &fakeOTelRUM{}
	srv := New(Config{
		OTel: fake,
		Now:  func() time.Time { return now },
	})
	rumJSON, _ := json.Marshal(core.OTelRUMProfile{
		OrgID:          "org_1",
		OrgSlug:        "acme",
		ProjectID:      "prj_1",
		EnvironmentID:  "env_prod",
		ServiceID:      "svc_web",
		ServiceName:    "web-frontend",
		DeploymentID:   "dep_1",
		AllowedOrigins: []string{"https://app.example.com", "https://docs.example.com"},
	})
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{
			{
				Host:        "app.example.com",
				OrgId:       "org_1",
				EnvId:       "env_prod",
				ServiceId:   "svc_web",
				Backends:    []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:8080", Weight: 1}},
				OtelRumJson: rumJSON,
			},
			{
				Host:      "no-rum.example.com",
				OrgId:     "org_1",
				EnvId:     "env_prod",
				ServiceId: "svc_api",
				Backends:  []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:8081", Weight: 1}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	do := func(host, method, origin, ct, ce string, body []byte, remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://"+host+otelRUMTracesPath, bytes.NewReader(body))
		req.Host = host
		req.RemoteAddr = remote
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		if ce != "" {
			req.Header.Set("Content-Encoding", ce)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Disabled host returns 404.
	if rec := do("no-rum.example.com", http.MethodPost, "https://no-rum.example.com", "application/json", "", []byte(`{}`), "198.51.100.1:1234"); rec.Code != http.StatusNotFound {
		t.Fatalf("disabled host status = %d, want 404", rec.Code)
	}

	// 2. Missing, unknown, or spoofed-prefix Origin returns 403 with no ACAO header.
	for _, badOrigin := range []string{"", "https://evil.example", "https://app.example.com.evil.example", "http://app.example.com"} {
		rec := do("app.example.com", http.MethodPost, badOrigin, "application/json", "", []byte(`{}`), "198.51.100.2:1234")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("origin=%q status=%d, want 403", badOrigin, rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("origin=%q unexpectedly got ACAO=%q", badOrigin, got)
		}
	}

	// 3. OPTIONS preflight with allowed origin returns 204 and strict CORS (no credentials).
	opt := do("app.example.com", http.MethodOptions, "https://docs.example.com", "", "", nil, "198.51.100.3:1234")
	if opt.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS status = %d, want 204", opt.Code)
	}
	if opt.Header().Get("Access-Control-Allow-Origin") != "https://docs.example.com" {
		t.Fatalf("OPTIONS ACAO = %q", opt.Header().Get("Access-Control-Allow-Origin"))
	}
	if opt.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("OPTIONS must never send Access-Control-Allow-Credentials")
	}
	if acah := opt.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(acah, "Content-Type") || !strings.Contains(acah, "Content-Encoding") {
		t.Fatalf("OPTIONS Access-Control-Allow-Headers = %q, want Content-Type and Content-Encoding", acah)
	}

	// 4. Unsupported Content-Type or Content-Encoding returns 415; >128 KiB returns 413.
	if rec := do("app.example.com", http.MethodPost, "https://app.example.com", "text/plain", "", []byte(`hi`), "198.51.100.4:1234"); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("bad content-type status = %d, want 415", rec.Code)
	}
	if rec := do("app.example.com", http.MethodPost, "https://app.example.com", "application/json", "br", []byte(`{}`), "198.51.100.4:1234"); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("bad content-encoding status = %d, want 415", rec.Code)
	}
	big := bytes.Repeat([]byte("a"), maxRUMBodyBytes+1)
	if rec := do("app.example.com", http.MethodPost, "https://app.example.com", "application/json", "", big, "198.51.100.5:1234"); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", rec.Code)
	}

	// 5. Valid POST forwards to OTelRUM with verified tenant identity & no-store headers.
	okRec := do("app.example.com", http.MethodPost, "https://app.example.com", "application/json; charset=utf-8", "", []byte(`{"resourceSpans":[]}`), "198.51.100.6:1234")
	if okRec.Code != http.StatusOK {
		t.Fatalf("valid POST status = %d body=%s", okRec.Code, okRec.Body.String())
	}
	if okRec.Header().Get("Access-Control-Allow-Origin") != "https://app.example.com" || !strings.Contains(okRec.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("headers = %v", okRec.Header())
	}
	if len(fake.calls) != 1 || fake.calls[0].profile.OrgID != "org_1" || fake.calls[0].profile.ServiceName != "web-frontend" || fake.calls[0].contentType != "application/json" {
		t.Fatalf("forwarded calls = %+v", fake.calls)
	}

	// 6. Per-IP rate limit triggers 429 once burst (10) is exhausted.
	limited := false
	for range rumIPBurst + 3 {
		r := do("app.example.com", http.MethodPost, "https://app.example.com", "application/json", "", []byte(`{}`), "198.51.100.99:4444")
		if r.Code == http.StatusTooManyRequests {
			limited = true
			if r.Header().Get("Retry-After") == "" {
				t.Fatalf("429 missing Retry-After")
			}
			break
		}
	}
	if !limited {
		t.Fatal("expected per-IP rate limit to trigger 429")
	}
}

func TestEdgeOTelRUMProtectedHostRequiresGateOrShareCookie(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeOTelRUM{}
	srv := New(Config{
		OTel: fake,
		Now:  func() time.Time { return now },
	})
	const prevHost = "pr-1.preview.example.com"
	rumJSON, _ := json.Marshal(core.OTelRUMProfile{
		OrgID:           "org_1",
		ProjectID:       "prj_1",
		EnvironmentID:   "env_prev",
		EnvironmentKind: string(core.EnvPreview),
		ServiceID:       "svc_web",
		ServiceName:     "web",
		AllowedOrigins:  []string{"https://" + prevHost},
	})
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version:        "1",
		GatePublicKeys: [][]byte{pub},
		PanelUrl:       "https://panel.example.com",
		RevokedShareIds: []string{"jti_revoked"},
		Hosts: []*agentpb.EdgeHost{{
			Host:        prevHost,
			OrgId:       "org_1",
			EnvId:       "env_prev",
			ServiceId:   "svc_web",
			Protected:   true,
			Backends:    []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:8080", Weight: 1}},
			OtelRumJson: rumJSON,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	do := func(method, cookieHeader, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "https://"+prevHost+otelRUMTracesPath, bytes.NewReader([]byte(`{}`)))
		req.Host = prevHost
		req.RemoteAddr = "198.51.100.10:1234"
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("Origin", "https://"+prevHost)
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
		}
		if cookieHeader != "" {
			req.Header.Set("Cookie", cookieHeader)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. OPTIONS preflight works without cookies.
	if rec := do(http.MethodOptions, "", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("protected OPTIONS status = %d, want 204", rec.Code)
	}

	// 2. Unauthenticated POST returns 401 JSON (NEVER a 302 login redirect, even with Accept: text/html).
	unauth := do(http.MethodPost, "", "text/html,application/json")
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated protected RUM POST status = %d, want 401", unauth.Code)
	}
	if unauth.Header().Get("Location") != "" {
		t.Fatalf("protected RUM POST must never redirect, got Location=%q", unauth.Header().Get("Location"))
	}

	// 3. Valid bound gate cookie succeeds (200).
	gateTok, err := gatetoken.Sign(priv, gatetoken.Claims{
		Type:  gatetoken.TypeGate,
		Org:   "org_1",
		Env:   "env_prev",
		Host:  prevHost,
		Sub:   "usr_1",
		Email: "dev@example.com",
		JTI:   "j_gate",
		Nonce: testNonce,
		IAT:   now.Unix(),
		Exp:   now.Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Unbound gate cookie (missing __Host-berth_bind) must fail with 401.
	if rec := do(http.MethodPost, CookieSecure+"="+gateTok, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unbound gate cookie status = %d, want 401", rec.Code)
	}
	// Bound gate cookie succeeds.
	if rec := do(http.MethodPost, CookieSecure+"="+gateTok+"; "+hostPrefix+bindBase+"="+testBind, ""); rec.Code != http.StatusOK {
		t.Fatalf("valid bound gate cookie status = %d body=%s", rec.Code, rec.Body.String())
	}

	// 4. Valid share cookie succeeds (200); revoked share cookie fails (401).
	shareTok, err := gatetoken.Sign(priv, gatetoken.Claims{
		Type: gatetoken.TypeShare,
		Org:  "org_1",
		Env:  "env_prev",
		JTI:  "jti_valid",
		IAT:  now.Unix(),
		Exp:  now.Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec := do(http.MethodPost, hostPrefix+shareBase+"="+shareTok, ""); rec.Code != http.StatusOK {
		t.Fatalf("valid share cookie status = %d body=%s", rec.Code, rec.Body.String())
	}
	revokedTok, err := gatetoken.Sign(priv, gatetoken.Claims{
		Type: gatetoken.TypeShare,
		Org:  "org_1",
		Env:  "env_prev",
		JTI:  "jti_revoked",
		IAT:  now.Unix(),
		Exp:  now.Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec := do(http.MethodPost, hostPrefix+shareBase+"="+revokedTok, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked share cookie status = %d, want 401", rec.Code)
	}
}

func TestEdgeOTelRUMPerHostIPMapPreventsCrossTenantStarvation(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st := newOTelRUMState(func() time.Time { return now })

	// Fill 9 attacker hosts with 600 unique IPs each (> 512 per host and > 4096 total).
	for h := range 9 {
		host := fmt.Sprintf("attacker-%d.example.com", h)
		for i := range 600 {
			// Advance time slightly every 50 requests so per-host rate limiter replenishes.
			if i%50 == 0 {
				now = now.Add(15 * time.Second)
			}
			rel, ok := st.allowAndAcquire(host, fmt.Sprintf("198.51.%d.%d", i/250, i%250))
			if ok {
				rel()
			}
		}
	}

	st.mu.Lock()
	if st.totalIPCount > maxRUMIPBucketsTotal {
		st.mu.Unlock()
		t.Fatalf("totalIPCount = %d, exceeds cap %d", st.totalIPCount, maxRUMIPBucketsTotal)
	}
	for h, m := range st.ipByHost {
		if len(m) > maxRUMIPBucketsPerHost {
			st.mu.Unlock()
			t.Fatalf("host %s ip map size %d exceeds per-host cap %d", h, len(m), maxRUMIPBucketsPerHost)
		}
	}
	st.mu.Unlock()

	// Victim tenant MUST NOT be starved despite all 4096 slots being occupied by other hosts!
	rel, ok := st.allowAndAcquire("victim.example.com", "203.0.113.7")
	if !ok {
		t.Fatal("victim tenant RUM traffic was starved by other hosts' IP spray")
	}
	rel()
}

type fakeOTelEdgeTracer struct {
	fakeOTelRUM
	edgeCh chan struct {
		profile core.OTelRUMProfile
		rid     string
		berthID string
		body    []byte
	}
}

func (f *fakeOTelEdgeTracer) IngestEdgeSpan(_ context.Context, p *core.OTelRUMProfile, rid, berthID string, body []byte) error {
	f.edgeCh <- struct {
		profile core.OTelRUMProfile
		rid     string
		berthID string
		body    []byte
	}{profile: *p, rid: rid, berthID: berthID, body: append([]byte(nil), body...)}
	return nil
}

func TestEdgeTracingInjectsTraceparentCorrelatesRequestIDAndKeepsRUMClosed(t *testing.T) {
	now := time.Date(2026, 12, 1, 15, 30, 0, 0, time.UTC)

	var (
		upMu          sync.Mutex
		gotTraceHdr   string
		gotReqIDHdr   string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upMu.Lock()
		gotTraceHdr = r.Header.Get("Traceparent")
		gotReqIDHdr = r.Header.Get(RequestIDHeader)
		upMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()

	tracer := &fakeOTelEdgeTracer{
		edgeCh: make(chan struct {
			profile core.OTelRUMProfile
			rid     string
			berthID string
			body    []byte
		}, 4),
	}
	srv := New(Config{
		OTel: tracer,
		Now:  func() time.Time { return now },
	})
	// EdgeTracing enabled, BrowserRUM disabled (no AllowedOrigins).
	profJSON, _ := json.Marshal(core.OTelRUMProfile{
		OrgID:         "org_1",
		OrgSlug:       "acme",
		ProjectID:     "prj_1",
		EnvironmentID: "env_prod",
		ServiceID:     "svc_web",
		ServiceName:   "frontend-api",
		EdgeTracing:   true,
		BrowserRUM:    false,
	})
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{{
			Host:        "edge.example.com",
			OrgId:       "org_1",
			EnvId:       "env_prod",
			ServiceId:   "svc_web",
			Deployment:  &agentpb.EdgeDeployment{DeploymentId: "dep_1"},
			Backends:    []*agentpb.EdgeBackend{{Url: upstream.URL, Weight: 1}},
			OtelRumJson: profJSON,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Browser RUM path stays 404 when browser_rum=false.
	rumReq := httptest.NewRequest(http.MethodPost, "https://edge.example.com"+otelRUMTracesPath, bytes.NewReader([]byte(`{}`)))
	rumReq.Host = "edge.example.com"
	rumReq.Header.Set("Origin", "https://edge.example.com")
	rumReq.Header.Set("Content-Type", "application/json")
	rumRec := httptest.NewRecorder()
	srv.ServeHTTP(rumRec, rumReq)
	if rumRec.Code != http.StatusNotFound {
		t.Fatalf("RUM endpoint should be 404 when browser_rum=false, got %d", rumRec.Code)
	}

	// 2. Request without incoming Traceparent generates W3C traceparent, sets X-Berth-Trace-Id,
	//    and emits a correlated Berth Edge root span carrying X-Berth-Request-Id / X-Berth-Id.
	req := httptest.NewRequest(http.MethodGet, "https://edge.example.com/hello", nil)
	req.Host = "edge.example.com"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	berthID := rec.Header().Get("X-Berth-Id")
	traceID := rec.Header().Get(TraceIDHeader)
	if berthID == "" || !isLowerHexNonZero(traceID, 32) {
		t.Fatalf("missing correlation headers: X-Berth-Id=%q X-Berth-Trace-Id=%q", berthID, traceID)
	}
	upMu.Lock()
	tp, rid := gotTraceHdr, gotReqIDHdr
	upMu.Unlock()
	upTraceID, upEdgeSpanID, _, ok := parseTraceparent(tp)
	if !ok || upTraceID != traceID {
		t.Fatalf("upstream Traceparent = %q (parsed trace=%q), want trace=%q", tp, upTraceID, traceID)
	}
	if rid == "" || !strings.HasSuffix(berthID, "::"+rid) {
		t.Fatalf("X-Berth-Id %q does not end with ::%s", berthID, rid)
	}

	select {
	case ev := <-tracer.edgeCh:
		if ev.rid != rid || ev.berthID != berthID || ev.profile.ServiceID != "svc_web" {
			t.Fatalf("unexpected edge span metadata: rid=%q berthID=%q svc=%q", ev.rid, ev.berthID, ev.profile.ServiceID)
		}
		var doc struct {
			ResourceSpans []struct {
				ScopeSpans []struct {
					Spans []struct {
						TraceID      string `json:"traceId"`
						SpanID       string `json:"spanId"`
						ParentSpanID string `json:"parentSpanId"`
						Name         string `json:"name"`
					} `json:"spans"`
				} `json:"scopeSpans"`
			} `json:"resourceSpans"`
		}
		if err := json.Unmarshal(ev.body, &doc); err != nil {
			t.Fatalf("edge span json decode: %v", err)
		}
		sp := doc.ResourceSpans[0].ScopeSpans[0].Spans[0]
		if sp.TraceID != traceID || sp.SpanID != upEdgeSpanID || sp.ParentSpanID != "" || sp.Name != "GET /hello" {
			t.Fatalf("unexpected edge root span: %+v", sp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Berth Edge root span emission")
	}

	// 3. Incoming Traceparent is propagated with the same trace_id and edge span chains parentSpanId.
	const extTrace = "0123456789abcdef0123456789abcdef"
	const extParent = "1111222233334444"
	req2 := httptest.NewRequest(http.MethodGet, "https://edge.example.com/chained", nil)
	req2.Host = "edge.example.com"
	req2.Header.Set("Traceparent", "00-"+extTrace+"-"+extParent+"-01")
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Header().Get(TraceIDHeader) != extTrace {
		t.Fatalf("propagated X-Berth-Trace-Id = %q, want %q", rec2.Header().Get(TraceIDHeader), extTrace)
	}
	select {
	case ev := <-tracer.edgeCh:
		if !strings.Contains(string(ev.body), `"traceId":"`+extTrace+`"`) || !strings.Contains(string(ev.body), `"parentSpanId":"`+extParent+`"`) {
			t.Fatalf("edge span did not chain incoming traceparent: %s", string(ev.body))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for chained edge span")
	}

	// 4. Unsampled incoming Traceparent (-00) stays unsampled (-00) and does not emit an edge span on 200.
	req3 := httptest.NewRequest(http.MethodGet, "https://edge.example.com/unsampled", nil)
	req3.Host = "edge.example.com"
	req3.Header.Set("Traceparent", "00-"+extTrace+"-"+extParent+"-00")
	rec3 := httptest.NewRecorder()
	srv.ServeHTTP(rec3, req3)
	upMu.Lock()
	tp3 := gotTraceHdr
	upMu.Unlock()
	if !strings.HasSuffix(tp3, "-00") {
		t.Fatalf("unsampled incoming traceparent was promoted: %q", tp3)
	}
	select {
	case ev := <-tracer.edgeCh:
		t.Fatalf("unexpected edge span for unsampled 200 request: %s", string(ev.body))
	case <-time.After(100 * time.Millisecond):
	}
}

func TestEdgeTracingSecurityGuardsAndInterimStatus(t *testing.T) {
	now := time.Date(2026, 12, 1, 15, 45, 0, 0, time.UTC)

	// Invalid traceparent version/flags (non-hex) must be rejected.
	if _, _, _, ok := parseTraceparent("ZZ-0123456789abcdef0123456789abcdef-1111222233334444-??"); ok {
		t.Fatal("expected non-hex traceparent version/flags to be rejected")
	}

	// Interim 103 Early Hints must not mask a subsequent 500 response status.
	rec := httptest.NewRecorder()
	tw := &edgeTraceResponseWriter{ResponseWriter: rec}
	tw.WriteHeader(http.StatusEarlyHints)
	tw.WriteHeader(http.StatusInternalServerError)
	if tw.status != http.StatusInternalServerError {
		t.Fatalf("tw.status = %d, want 500 after 103 Early Hints", tw.status)
	}

	// Protected host must NOT emit edge spans for unauthenticated requests rejected by gate,
	// and disabled host must NOT reflect client Traceparent in X-Berth-Trace-Id.
	tracer := &fakeOTelEdgeTracer{
		edgeCh: make(chan struct {
			profile core.OTelRUMProfile
			rid     string
			berthID string
			body    []byte
		}, 4),
	}
	srv := New(Config{
		OTel: tracer,
		Now:  func() time.Time { return now },
	})
	profJSON, _ := json.Marshal(core.OTelRUMProfile{
		OrgID:         "org_1",
		ProjectID:     "prj_1",
		EnvironmentID: "env_prev",
		ServiceID:     "svc_web",
		ServiceName:   "preview-api",
		EdgeTracing:   true,
	})
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1",
		Hosts: []*agentpb.EdgeHost{
			{
				Host:        "protected.example.com",
				OrgId:       "org_1",
				EnvId:       "env_prev",
				ServiceId:   "svc_web",
				Protected:   true,
				Backends:    []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:1", Weight: 1}},
				OtelRumJson: profJSON,
			},
			{
				Host:      "notrace.example.com",
				OrgId:     "org_1",
				EnvId:     "env_prod",
				ServiceId: "svc_off",
				Backends:  []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:1", Weight: 1}},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Unauthenticated request to protected host: gate rejects, no edge span emitted.
	protReq := httptest.NewRequest(http.MethodGet, "https://protected.example.com/secret", nil)
	protReq.Host = "protected.example.com"
	protRec := httptest.NewRecorder()
	srv.ServeHTTP(protRec, protReq)
	if protRec.Header().Get(TraceIDHeader) != "" {
		t.Fatalf("protected unauthenticated response leaked %s=%q", TraceIDHeader, protRec.Header().Get(TraceIDHeader))
	}
	select {
	case ev := <-tracer.edgeCh:
		t.Fatalf("unauthenticated protected host emitted edge span: %s", string(ev.body))
	case <-time.After(100 * time.Millisecond):
	}

	// Disabled host must not reflect client Traceparent in X-Berth-Trace-Id.
	const clientTrace = "abcdef0123456789abcdef0123456789"
	offReq := httptest.NewRequest(http.MethodGet, "https://notrace.example.com/", nil)
	offReq.Host = "notrace.example.com"
	offReq.Header.Set("Traceparent", "00-"+clientTrace+"-1111222233334444-01")
	offRec := httptest.NewRecorder()
	srv.ServeHTTP(offRec, offReq)
	if got := offRec.Header().Get(TraceIDHeader); got != "" {
		t.Fatalf("disabled host reflected X-Berth-Trace-Id=%q", got)
	}

	// Per-host concurrency cap prevents one noisy host from starving another tenant host.
	st := newOTelRUMState(func() time.Time { return now })
	var rels []func()
	for i := 0; i < maxEdgeSpanInFlightPerHost; i++ {
		rel, ok := st.allowAndAcquireEdgeSpan("noisy.example.com")
		if !ok {
			t.Fatalf("expected host slot %d to succeed", i)
		}
		rels = append(rels, rel)
	}
	if _, ok := st.allowAndAcquireEdgeSpan("noisy.example.com"); ok {
		t.Fatal("expected per-host edge span cap to reject extra slot for noisy host")
	}
	relOther, ok := st.allowAndAcquireEdgeSpan("healthy.example.com")
	if !ok {
		t.Fatal("noisy host starved healthy host edge span slots")
	}
	relOther()
	for _, r := range rels {
		r()
	}
}

func TestEdgeSpanDropStatsAndMetrics(t *testing.T) {
	now := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)
	srv := New(Config{Now: func() time.Time { return now }})

	// Fill per-host in-flight cap (8) then trigger 1 in-flight drop.
	var rels []func()
	for i := 0; i < maxEdgeSpanInFlightPerHost; i++ {
		rel, ok := srv.rum.allowAndAcquireEdgeSpan("app.example.com")
		if !ok {
			t.Fatalf("expected slot %d to succeed", i)
		}
		rels = append(rels, rel)
	}
	if _, ok := srv.rum.allowAndAcquireEdgeSpan("app.example.com"); ok {
		t.Fatal("expected in-flight cap drop")
	}
	for _, r := range rels {
		r()
	}

	// Exhaust remaining rate-limit burst (40 - 8 = 32), then trigger 2 rate-limit drops.
	for i := maxEdgeSpanInFlightPerHost; i < edgeSpanHostBurst; i++ {
		rel, ok := srv.rum.allowAndAcquireEdgeSpan("app.example.com")
		if !ok {
			t.Fatalf("expected burst token %d to succeed", i)
		}
		rel()
	}
	for range 2 {
		if _, ok := srv.rum.allowAndAcquireEdgeSpan("app.example.com"); ok {
			t.Fatal("expected rate-limit drop after burst exhausted")
		}
	}

	stats := srv.OTelEdgeSpanStats()
	if stats.Emitted != edgeSpanHostBurst || stats.DroppedInFlight != 1 || stats.DroppedRateLimit != 2 {
		t.Fatalf("unexpected OTelEdgeSpanStats: %+v", stats)
	}

	var buf bytes.Buffer
	srv.writeMetrics(&buf)
	out := buf.String()
	for _, want := range []string{
		fmt.Sprintf("edge_otel_spans_emitted_total %d\n", edgeSpanHostBurst),
		`edge_otel_spans_dropped_total{reason="rate_limit"} 2`,
		`edge_otel_spans_dropped_total{reason="in_flight"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %q:\n%s", want, out)
		}
	}
}
