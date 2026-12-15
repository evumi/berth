package edge

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func solveChallengeForTest(challenge string, diff int) string {
	for i := 0; i < 1<<24; i++ {
		nonce := strconv.Itoa(i)
		sum := sha256.Sum256([]byte(challenge + ":" + nonce))
		if leadingZeroBits(sum) >= diff {
			return nonce
		}
	}
	panic("failed to solve test challenge")
}

func TestAttackModePoWEndToEnd(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	var seenCookie string
	upstreamHits := 0
	srv := New(Config{
		Now: func() time.Time { return now },
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			upstreamHits++
			seenCookie = r.Header.Get("Cookie")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("upstream-ok")),
				Request:    r,
			}, nil
		}),
	})

	key1 := bytes.Repeat([]byte{0x11}, 32)
	key2 := bytes.Repeat([]byte{0x22}, 32)
	amJSON, err := json.Marshal(&core.AttackModeProfile{
		Enabled:     true,
		Difficulty:  core.AttackModeMinDifficulty, // 14 bits: fast in tests
		TTLSeconds:  1800,
		BypassPaths: []string{"/healthz", "/api/webhooks/"},
	})
	if err != nil {
		t.Fatal(err)
	}
	apply := func(ver string, curKey, prevKey []byte, am []byte) {
		t.Helper()
		if err := srv.Apply(&agentpb.ApplyEdge{
			Version:    ver,
			PowKey:     curKey,
			PrevPowKey: prevKey,
			Hosts: []*agentpb.EdgeHost{{
				Host:           "app.example.com",
				OrgId:          "org_1",
				ServiceId:      "svc_1",
				EnvId:          "env_1",
				Backends:       []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999", Weight: 1}},
				AttackModeJson: am,
			}},
		}); err != nil {
			t.Fatalf("Apply(%s): %v", ver, err)
		}
	}
	apply("1", key1, nil, amJSON)

	// 1. Bypass paths and ACME challenge pass straight to upstream.
	for _, p := range []string{"/healthz", "/api/webhooks/stripe", "/.well-known/acme-challenge/tok"} {
		req := httptest.NewRequest(http.MethodGet, "https://app.example.com"+p, nil)
		req.Header.Set("X-Forwarded-Proto", "https")
		req.RemoteAddr = "203.0.113.10:12345"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("bypass %s: got %d, want 200", p, rec.Code)
		}
	}
	if upstreamHits != 3 {
		t.Fatalf("bypass upstreamHits = %d, want 3", upstreamHits)
	}

	// 2. Non-browser client without clearance gets 429 JSON.
	apiReq := httptest.NewRequest(http.MethodGet, "https://app.example.com/api/data", nil)
	apiReq.Header.Set("X-Forwarded-Proto", "https")
	apiReq.Header.Set("Accept", "application/json")
	apiReq.Header.Set("User-Agent", "curl/8.0")
	apiReq.RemoteAddr = "203.0.113.10:12345"
	apiRec := httptest.NewRecorder()
	srv.ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusTooManyRequests {
		t.Fatalf("non-browser status = %d, want 429", apiRec.Code)
	}
	if apiRec.Header().Get("X-Berth-Challenge") != "pow" {
		t.Fatalf("missing X-Berth-Challenge header")
	}
	if !strings.Contains(apiRec.Body.String(), "proof_of_work_required") {
		t.Fatalf("unexpected non-browser body: %s", apiRec.Body.String())
	}

	// 3. /_berth/pow.wasm serves valid WebAssembly binary.
	wasmReq := httptest.NewRequest(http.MethodGet, "https://app.example.com/_berth/pow.wasm", nil)
	wasmReq.Header.Set("X-Forwarded-Proto", "https")
	wasmRec := httptest.NewRecorder()
	srv.ServeHTTP(wasmRec, wasmReq)
	if wasmRec.Code != http.StatusOK {
		t.Fatalf("wasm status = %d, want 200", wasmRec.Code)
	}
	if wasmRec.Header().Get("Content-Type") != "application/wasm" {
		t.Fatalf("wasm content-type = %q", wasmRec.Header().Get("Content-Type"))
	}
	wasmBytes := wasmRec.Body.Bytes()
	if len(wasmBytes) < 300 || !bytes.Equal(wasmBytes[:8], []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}) {
		t.Fatalf("invalid wasm binary header (len=%d)", len(wasmBytes))
	}

	// 4. Browser GET gets 429 HTML challenge page.
	ua := "Mozilla/5.0 TestBrowser/1.0"
	pageReq := httptest.NewRequest(http.MethodGet, "https://app.example.com/", nil)
	pageReq.Header.Set("X-Forwarded-Proto", "https")
	pageReq.Header.Set("Accept", "text/html,application/xhtml+xml")
	pageReq.Header.Set("User-Agent", ua)
	pageReq.RemoteAddr = "203.0.113.10:12345"
	pageRec := httptest.NewRecorder()
	srv.ServeHTTP(pageRec, pageReq)
	if pageRec.Code != http.StatusTooManyRequests {
		t.Fatalf("browser challenge status = %d, want 429", pageRec.Code)
	}
	if pageRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected no-store on challenge page, got %q", pageRec.Header().Get("Cache-Control"))
	}
	re := regexp.MustCompile(`var CHALLENGE="([^"]+)"`)
	m := re.FindStringSubmatch(pageRec.Body.String())
	if len(m) != 2 {
		t.Fatalf("failed to extract CHALLENGE from interstitial HTML")
	}
	challenge := m[1]

	// 5a. Cross-origin POST to /_berth/pow/verify is rejected.
	badOriginReq := httptest.NewRequest(http.MethodPost, "https://app.example.com/_berth/pow/verify", strings.NewReader(`{"challenge":"x","nonce":"0"}`))
	badOriginReq.Header.Set("X-Forwarded-Proto", "https")
	badOriginReq.Header.Set("Origin", "https://evil.example.net")
	badOriginRec := httptest.NewRecorder()
	srv.ServeHTTP(badOriginRec, badOriginReq)
	if badOriginRec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin verify status = %d, want 403", badOriginRec.Code)
	}

	// 5b. Wrong nonce is rejected.
	wrongBody, _ := json.Marshal(map[string]string{"challenge": challenge, "nonce": "definitely-wrong-nonce-xyz"})
	wrongReq := httptest.NewRequest(http.MethodPost, "https://app.example.com/_berth/pow/verify", bytes.NewReader(wrongBody))
	wrongReq.Header.Set("X-Forwarded-Proto", "https")
	wrongReq.Header.Set("Origin", "https://app.example.com")
	wrongReq.Header.Set("User-Agent", ua)
	wrongReq.RemoteAddr = "203.0.113.10:12345"
	wrongRec := httptest.NewRecorder()
	srv.ServeHTTP(wrongRec, wrongReq)
	if wrongRec.Code != http.StatusForbidden {
		t.Fatalf("wrong nonce verify status = %d, want 403", wrongRec.Code)
	}

	// 5c. Valid nonce passes and issues __Host-berth_pow cookie.
	nonce := solveChallengeForTest(challenge, core.AttackModeMinDifficulty)
	okBody, _ := json.Marshal(map[string]string{"challenge": challenge, "nonce": nonce})
	okReq := httptest.NewRequest(http.MethodPost, "https://app.example.com/_berth/pow/verify", bytes.NewReader(okBody))
	okReq.Header.Set("X-Forwarded-Proto", "https")
	okReq.Header.Set("Origin", "https://app.example.com")
	okReq.Header.Set("User-Agent", ua)
	okReq.RemoteAddr = "203.0.113.10:12345"
	okRec := httptest.NewRecorder()
	srv.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("valid verify status = %d (%s), want 200", okRec.Code, okRec.Body.String())
	}
	var powCookie *http.Cookie
	for _, c := range okRec.Result().Cookies() {
		if c.Name == "__Host-berth_pow" {
			powCookie = c
		}
	}
	if powCookie == nil || !powCookie.HttpOnly || !powCookie.Secure {
		t.Fatalf("expected secure HttpOnly __Host-berth_pow cookie, got %+v", powCookie)
	}

	// 6. Follow-up request with clearance cookie reaches upstream, and cookie is stripped before upstream.
	passReq := httptest.NewRequest(http.MethodGet, "https://app.example.com/dashboard", nil)
	passReq.Header.Set("X-Forwarded-Proto", "https")
	passReq.Header.Set("Accept", "text/html")
	passReq.Header.Set("User-Agent", ua)
	passReq.RemoteAddr = "203.0.113.10:12345"
	passReq.AddCookie(powCookie)
	passReq.AddCookie(&http.Cookie{Name: "app_session", Value: "keepme"})
	passRec := httptest.NewRecorder()
	srv.ServeHTTP(passRec, passReq)
	if passRec.Code != http.StatusOK || passRec.Body.String() != "upstream-ok" {
		t.Fatalf("cleared request got %d %q, want 200 upstream-ok", passRec.Code, passRec.Body.String())
	}
	if strings.Contains(seenCookie, "berth_pow") || !strings.Contains(seenCookie, "app_session=keepme") {
		t.Fatalf("upstream Cookie header = %q, expected berth_pow stripped and app_session kept", seenCookie)
	}

	// 7. Replaying cookie from another IP or UA is rejected.
	spoofIP := httptest.NewRequest(http.MethodGet, "https://app.example.com/dashboard", nil)
	spoofIP.Header.Set("X-Forwarded-Proto", "https")
	spoofIP.Header.Set("Accept", "application/json")
	spoofIP.Header.Set("User-Agent", ua)
	spoofIP.RemoteAddr = "198.51.100.77:9999"
	spoofIP.AddCookie(powCookie)
	spoofIPRec := httptest.NewRecorder()
	srv.ServeHTTP(spoofIPRec, spoofIP)
	if spoofIPRec.Code != http.StatusTooManyRequests {
		t.Fatalf("different IP replay got %d, want 429", spoofIPRec.Code)
	}

	spoofUA := httptest.NewRequest(http.MethodGet, "https://app.example.com/dashboard", nil)
	spoofUA.Header.Set("X-Forwarded-Proto", "https")
	spoofUA.Header.Set("Accept", "application/json")
	spoofUA.Header.Set("User-Agent", "OtherBot/2.0")
	spoofUA.RemoteAddr = "203.0.113.10:12345"
	spoofUA.AddCookie(powCookie)
	spoofUARec := httptest.NewRecorder()
	srv.ServeHTTP(spoofUARec, spoofUA)
	if spoofUARec.Code != http.StatusTooManyRequests {
		t.Fatalf("different UA replay got %d, want 429", spoofUARec.Code)
	}

	// 8. Key rotation (key1 moves to prevPowKey) preserves existing clearance cookie.
	apply("2", key2, key1, amJSON)
	rotReq := httptest.NewRequest(http.MethodGet, "https://app.example.com/after-rotate", nil)
	rotReq.Header.Set("X-Forwarded-Proto", "https")
	rotReq.Header.Set("User-Agent", ua)
	rotReq.RemoteAddr = "203.0.113.10:12345"
	rotReq.AddCookie(powCookie)
	rotRec := httptest.NewRecorder()
	srv.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusOK {
		t.Fatalf("post-rotation request got %d, want 200", rotRec.Code)
	}

	// 9. Raising difficulty invalidates lower-difficulty clearance cookie.
	harderJSON, _ := json.Marshal(&core.AttackModeProfile{
		Enabled:    true,
		Difficulty: 16,
		TTLSeconds: 1800,
	})
	apply("3", key2, key1, harderJSON)
	bumpReq := httptest.NewRequest(http.MethodGet, "https://app.example.com/after-bump", nil)
	bumpReq.Header.Set("X-Forwarded-Proto", "https")
	bumpReq.Header.Set("Accept", "application/json")
	bumpReq.Header.Set("User-Agent", ua)
	bumpReq.RemoteAddr = "203.0.113.10:12345"
	bumpReq.AddCookie(powCookie)
	bumpRec := httptest.NewRecorder()
	srv.ServeHTTP(bumpRec, bumpReq)
	if bumpRec.Code != http.StatusTooManyRequests {
		t.Fatalf("post-difficulty-bump request got %d, want 429", bumpRec.Code)
	}

	// 10. Metrics export all edge_pow_* counters.
	var metricsBuf bytes.Buffer
	srv.writeMetrics(&metricsBuf)
	mText := metricsBuf.String()
	for _, want := range []string{
		"edge_pow_challenges_issued_total 1",
		"edge_pow_challenges_passed_total 1",
		"edge_pow_challenges_failed_total 2",
		"edge_pow_blocked_non_browser_total 4",
		"edge_pow_auto_triggered_total 0",
	} {
		if !strings.Contains(mText, want) {
			t.Fatalf("metrics missing %q:\n%s", want, mText)
		}
	}
}

func TestAttackModeAutoTriggerRPS(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	srv := New(Config{
		Now: func() time.Time { return now },
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("ok")),
				Request:    r,
			}, nil
		}),
	})
	amJSON, _ := json.Marshal(&core.AttackModeProfile{
		Enabled:        false,
		Difficulty:     core.AttackModeMinDifficulty,
		TTLSeconds:     1800,
		AutoTriggerRPS: 10,
	})
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1",
		PowKey:  bytes.Repeat([]byte{0x33}, 32),
		Hosts: []*agentpb.EdgeHost{{
			Host:           "burst.example.com",
			Backends:       []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999", Weight: 1}},
			AttackModeJson: amJSON,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// First 9 requests in 1s pass normally.
	for i := 0; i < 9; i++ {
		req := httptest.NewRequest(http.MethodGet, "https://burst.example.com/", nil)
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("Accept", "application/json")
		req.RemoteAddr = "203.0.113.10:1234"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("req %d before threshold got %d, want 200", i, rec.Code)
		}
	}
	// 10th request hits AutoTriggerRPS=10 -> Attack Mode auto-engages!
	req := httptest.NewRequest(http.MethodGet, "https://burst.example.com/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Accept", "application/json")
	req.RemoteAddr = "203.0.113.10:1234"
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("10th request at threshold got %d, want 429", rec.Code)
	}
	if srv.PoWMetrics().AutoTriggered != 1 {
		t.Fatalf("expected AutoTriggered=1, got %+v", srv.PoWMetrics())
	}

	// After 11 minutes, auto-trigger cools off and traffic passes again.
	now = now.Add(11 * time.Minute)
	coolReq := httptest.NewRequest(http.MethodGet, "https://burst.example.com/", nil)
	coolReq.Header.Set("X-Forwarded-Proto", "https")
	coolReq.Header.Set("Accept", "application/json")
	coolReq.RemoteAddr = "203.0.113.10:1234"
	coolRec := httptest.NewRecorder()
	srv.ServeHTTP(coolRec, coolReq)
	if coolRec.Code != http.StatusOK {
		t.Fatalf("after cooldown got %d, want 200", coolRec.Code)
	}
}

func TestPoWBypassPathHardeningAndAutoRearm(t *testing.T) {
	// 1. "/" bypass_path is rejected by validator and rejected at decode time.
	bad := &core.WAFAttackMode{Enabled: true, BypassPaths: []string{"/"}}
	if _, err := core.NormalizeAttackMode(bad); err == nil {
		t.Fatalf("expected bypass_paths=[\"/\"] to fail validation")
	}
	rawBad, _ := json.Marshal(&core.AttackModeProfile{
		Enabled:     true,
		Difficulty:  core.AttackModeMinDifficulty,
		TTLSeconds:  1800,
		BypassPaths: []string{"/", "/healthz"},
	})
	if dec, err := decodeAttackMode(rawBad); err == nil {
		t.Fatalf("decodeAttackMode must reject \"/\", got %+v", dec)
	}

	// 2. Path traversal, encoded dots/slashes, and prefix boundary mismatches MUST NOT bypass PoW.
	for _, tc := range []struct {
		rawURL string
		exempt bool
	}{
		{"https://app.example.com/healthz", true},
		{"https://app.example.com/healthz/live", true},
		{"https://app.example.com/healthz-admin", false},
		{"https://app.example.com/healthz/%2e%2e/admin", false},
		{"https://app.example.com/healthz/../admin", false},
		{"https://app.example.com/healthz;bypass/admin", false},
		{"https://app.example.com/healthz%5c../admin", false},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.rawURL, nil)
		if got := powPathExempt(req, []string{"/healthz"}); got != tc.exempt {
			t.Fatalf("powPathExempt(%q) = %v, want %v", tc.rawURL, got, tc.exempt)
		}
	}

	// 3. Sustained flood re-arms auto-trigger seamlessly before the 10m window expires.
	tr := newPoWAutoTracker()
	t0 := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		tr.observe("flood.example.com", 10, t0)
	}
	if active, _ := tr.observe("flood.example.com", 10, t0.Add(9*time.Minute+55*time.Second)); !active {
		t.Fatalf("expected active at t+9m55s")
	}
	// Burst again at t+9m58s -> should extend engagedUntil past t+10m05s!
	for i := 0; i < 10; i++ {
		tr.observe("flood.example.com", 10, t0.Add(9*time.Minute+58*time.Second))
	}
	if active, _ := tr.observe("flood.example.com", 10, t0.Add(10*time.Minute+5*time.Second)); !active {
		t.Fatalf("expected sustained flood to seamlessly re-arm past initial 10m window")
	}

	// 4. Staggered UTC midnight rollover: lagging node with NextPowKey verifies cookie signed by rotated node.
	day1 := bytes.Repeat([]byte{0x11}, 32)
	day2 := bytes.Repeat([]byte{0x22}, 32)
	now := time.Date(2026, 12, 16, 0, 0, 1, 0, time.UTC)
	amJSON, _ := json.Marshal(&core.AttackModeProfile{Enabled: true, Difficulty: core.AttackModeMinDifficulty, TTLSeconds: 1800})
	lagging := New(Config{
		Now: func() time.Time { return now },
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
		}),
	})
	if err := lagging.Apply(&agentpb.ApplyEdge{
		Version:    "1",
		PowKey:     day1,
		NextPowKey: day2,
		Hosts:      []*agentpb.EdgeHost{{Host: "roll.example.com", Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999", Weight: 1}}, AttackModeJson: amJSON}},
	}); err != nil {
		t.Fatal(err)
	}
	// Cookie signed by an already-rotated peer using day2 key.
	bind := powBindingHash("roll.example.com", "203.0.113.5", "Mozilla/5.0")
	cookieVal := powSign(fmt.Sprintf("c:%d:%d:%s", now.Add(30*time.Minute).Unix(), core.AttackModeMinDifficulty, bind), day2)
	req := httptest.NewRequest(http.MethodGet, "https://roll.example.com/", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.RemoteAddr = "203.0.113.5:5555"
	req.AddCookie(&http.Cookie{Name: "__Host-berth_pow", Value: cookieVal})
	rec := httptest.NewRecorder()
	lagging.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("lagging node with NextPowKey rejected rotated peer cookie: status %d", rec.Code)
	}
}
