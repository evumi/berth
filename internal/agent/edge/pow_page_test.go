package edge

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	powTestHost = "check.example.com"
	powTestUA   = "Mozilla/5.0 TestBrowser/1.0"
)

var powChallengeRE = regexp.MustCompile(`var CHALLENGE="([^"]+)"`)

func powTestServer(t *testing.T, now *time.Time, p core.AttackModeProfile, health ...string) *Server {
	t.Helper()
	srv := New(Config{
		Now: func() time.Time { return *now },
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/plain"}},
				Body: io.NopCloser(strings.NewReader(r.Header.Get("Cookie"))), Request: r}, nil
		}),
	})
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1", PowKey: bytes.Repeat([]byte{0x44}, 32),
		Hosts: []*agentpb.EdgeHost{{Host: powTestHost, Backends: []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999", Weight: 1}}, AttackModeJson: raw, HealthPath: strings.Join(health, "")}},
	}); err != nil {
		t.Fatal(err)
	}
	return srv
}

func powDo(srv *Server, method, path, body string, cookies []*http.Cookie, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "https://"+powTestHost+path, strings.NewReader(body))
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("User-Agent", powTestUA)
	req.Header.Set("Accept", "text/html")
	req.Header.Set("Origin", "https://"+powTestHost)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	req.RemoteAddr = "203.0.113.10:12345"
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func powSolved(t *testing.T, page *httptest.ResponseRecorder, probe bool) string {
	t.Helper()
	m := powChallengeRE.FindStringSubmatch(page.Body.String())
	if page.Code != http.StatusTooManyRequests || len(m) != 2 {
		t.Fatalf("no challenge page: %d", page.Code)
	}
	b, _ := json.Marshal(map[string]any{"challenge": m[1], "nonce": solveChallengeForTest(m[1], core.AttackModeMinDifficulty), "probe": probe})
	return string(b)
}

func powError(rec *httptest.ResponseRecorder) string {
	var v struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &v)
	return v.Error
}

func powCookieNamed(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestPoWVerifyOnNodeThatDidNotTrigger(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	p := core.AttackModeProfile{Difficulty: core.AttackModeMinDifficulty, TTLSeconds: 1800, AutoTriggerRPS: 10}
	busy, quiet := powTestServer(t, &now, p), powTestServer(t, &now, p)
	var page *httptest.ResponseRecorder
	for range 10 {
		page = powDo(busy, http.MethodGet, "/", "", nil)
	}
	rec := powDo(quiet, http.MethodPost, powVerifyPath, powSolved(t, page, true), page.Result().Cookies())
	if rec.Code != http.StatusOK {
		t.Fatalf("answer on the other node: %d %s", rec.Code, rec.Body)
	}
	// The clearance must be good on the node that asked for it.
	if got := powDo(busy, http.MethodGet, "/", "", rec.Result().Cookies()); got.Code != http.StatusOK {
		t.Fatalf("back on the node under load: %d", got.Code)
	}
	// Without a signed challenge the quiet node still gives nothing away.
	if got := powDo(quiet, http.MethodPost, powVerifyPath, `{"challenge":"x.y","nonce":"1"}`, nil); got.Code != http.StatusForbidden || len(got.Result().Cookies()) != 0 {
		t.Fatalf("forged challenge: %d %v", got.Code, got.Result().Cookies())
	}
}

func TestPoWVerifyWithoutAttackModeIsNotFound(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	srv := powTestServer(t, &now, core.AttackModeProfile{})
	if rec := powDo(srv, http.MethodPost, powVerifyPath, `{}`, nil); rec.Code != http.StatusNotFound || powError(rec) != "attack_mode_disabled" {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

func TestPoWBlockedCookiesAreReported(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	srv := powTestServer(t, &now, core.AttackModeProfile{Enabled: true, Difficulty: core.AttackModeMinDifficulty, TTLSeconds: 1800})
	page := powDo(srv, http.MethodGet, "/", "", nil)
	probe := powCookieNamed(page, "__Host-berth_pow_probe")
	if probe == nil || !probe.HttpOnly || !probe.Secure || probe.MaxAge <= int(powChallengeTTL.Seconds()) {
		t.Fatalf("probe cookie = %+v", probe)
	}
	for _, tc := range []struct {
		name    string
		probe   bool
		cookies []*http.Cookie
		code    int
		err     string
	}{
		{"blocked", true, nil, http.StatusForbidden, "cookies_blocked"},
		{"accepted", true, []*http.Cookie{probe}, http.StatusOK, ""},
		// Another tab passed first, and only its clearance is left.
		{"clearance instead of probe", true, []*http.Cookie{{Name: "__Host-berth_pow", Value: "stale"}}, http.StatusOK, ""},
		// The page of a node that is not upgraded yet sets no probe and says nothing about it.
		{"page of an older node", false, nil, http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := powDo(srv, http.MethodPost, powVerifyPath, powSolved(t, page, tc.probe), tc.cookies)
			if rec.Code != tc.code || powError(rec) != tc.err {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
			if got := powCookieNamed(rec, "__Host-berth_pow") != nil; got != (tc.code == http.StatusOK) {
				t.Fatalf("clearance issued = %v", got)
			}
		})
	}
	// Neither cookie is the application's business.
	pass := powDo(srv, http.MethodPost, powVerifyPath, powSolved(t, page, true), []*http.Cookie{probe})
	rec := powDo(srv, http.MethodGet, "/", "", append(pass.Result().Cookies(), probe, &http.Cookie{Name: "app", Value: "1"}))
	if rec.Code != http.StatusOK || rec.Body.String() != "app=1" {
		t.Fatalf("upstream saw %d %q", rec.Code, rec.Body)
	}
}

func TestPoWExpiredChallengeIsReported(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	srv := powTestServer(t, &now, core.AttackModeProfile{Enabled: true, Difficulty: core.AttackModeMinDifficulty, TTLSeconds: 1800})
	page := powDo(srv, http.MethodGet, "/", "", nil)
	body := powSolved(t, page, true)
	now = now.Add(powChallengeTTL)
	if rec := powDo(srv, http.MethodPost, powVerifyPath, body, page.Result().Cookies()); rec.Code != http.StatusForbidden || powError(rec) != "challenge_expired" {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

func TestPoWPageLanguages(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	srv := powTestServer(t, &now, core.AttackModeProfile{Enabled: true, Difficulty: core.AttackModeMinDifficulty, TTLSeconds: 1800})
	for _, tc := range []struct{ accept, lang, want string }{
		{"", "en", "Checking your browser"},
		{"fr-FR,fr;q=0.9", "en", "Checking your browser"},
		{"zh-CN,zh;q=0.9,en;q=0.8", "zh", "正在检查浏览器"},
		{"fr, JA;q=0.8", "ja", "ブラウザを確認しています"},
		{"es-MX", "es", "Comprobando el navegador"},
	} {
		rec := powDo(srv, http.MethodGet, "/", "", nil, "Accept-Language", tc.accept)
		body := rec.Body.String()
		if rec.Header().Get("Content-Language") != tc.lang || !strings.Contains(body, `<html lang="`+tc.lang+`">`) || !strings.Contains(body, tc.want) {
			t.Errorf("Accept-Language %q: %q", tc.accept, rec.Header().Get("Content-Language"))
		}
	}
}

func TestPoWPageIsComplete(t *testing.T) {
	for lang := range powPageTexts {
		out := string(powPages[lang].render(`a"><b>.example.com`, "rid<1>", `x</script>"`, 18))
		for _, bad := range []string{"%%", "<b>", "rid<1>", `x</script>`, `["",`, `,""]`, "http://", "https://"} {
			if strings.Contains(out, bad) {
				t.Errorf("%s: page contains %q", lang, bad)
			}
		}
		for _, want := range []string{"var DIFF=18;", "a&#34;&gt;&lt;b&gt;.example.com", "rid&lt;1&gt;", `var CHALLENGE="x\u003c/script\u003e\"";`} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: page lacks %q", lang, want)
			}
		}
	}
}

func BenchmarkPoWPage(b *testing.B) {
	r := httptest.NewRequest(http.MethodGet, "https://"+powTestHost+"/", nil)
	r.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	b.ReportAllocs()
	for b.Loop() {
		writePoWChallengePage(httptest.NewRecorder(), r, powTestHost, strings.Repeat("a", 90), 18, "8f3ac41e9b7d2065")
	}
}

func TestPoWLetsTheHealthCheckThrough(t *testing.T) {
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		health, method, path string
		pass                 bool
	}{
		{"/healthz", http.MethodGet, "/healthz", true},
		{"/healthz", http.MethodHead, "/healthz", true},
		{"/healthz", http.MethodPost, "/healthz", false},
		{"/healthz", http.MethodGet, "/healthz/", false},
		{"/healthz", http.MethodGet, "/healthz/admin", false},
		{"/healthz", http.MethodGet, "/healthz?next=/admin", false},
		{"/healthz", http.MethodGet, "/HEALTHZ", false},
		{"/healthz", http.MethodGet, "/%68ealthz", false},
		{"/healthz", http.MethodGet, "/healthz/%2e%2e/admin", false},
		{"/healthz", http.MethodGet, "/", false},
		{"/status?full=1", http.MethodGet, "/status?full=1", true},
		{"/status?full=1", http.MethodGet, "/status", false},
		{"/", http.MethodGet, "/", false},
		{"/?up", http.MethodGet, "/?up", false},
		{"//", http.MethodGet, "//", false},
		{"", http.MethodGet, "/healthz", false},
	} {
		srv := powTestServer(t, &now, core.AttackModeProfile{Enabled: true, Difficulty: core.AttackModeMinDifficulty, TTLSeconds: 1800}, tc.health)
		if rec := powDo(srv, tc.method, tc.path, "", nil); (rec.Code == http.StatusOK) != tc.pass {
			t.Errorf("health %q, %s %s: %d", tc.health, tc.method, tc.path, rec.Code)
		}
	}
}
