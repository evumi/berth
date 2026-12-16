package edge

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/flags"
)

func TestEdgeFeatureFlagsEndpoint(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	srv := New(Config{Now: func() time.Time { return now }})
	flagsKey := bytes.Repeat([]byte{0x42}, 32)
	powKey := bytes.Repeat([]byte{0x11}, 32)

	doc := flags.Document{Flags: []flags.Flag{
		{
			Key:           "server_secret_flag",
			Status:        flags.StatusRunning,
			Percentage:    100,
			Salt:          "salt_secret_11111",
			ClientExposed: false,
		},
		{
			Key:             "ui_banner",
			Status:          flags.StatusRunning,
			Percentage:      50,
			Salt:            "salt_banner_22222",
			InternalVariant: "treatment",
			Overrides:       map[string]string{"vip@secret.example": "treatment"},
			ClientExposed:   true,
			Rules: []flags.Rule{{
				ID: "locale-zh",
				Conditions: []flags.Condition{{
					Attribute: "locale", Op: flags.OpEq, Values: []string{"zh"},
				}},
				Variant: "treatment",
			}},
		},
	}}
	edgePayload, err := flags.MarshalEdgePayload(doc)
	if err != nil {
		t.Fatal(err)
	}
	// Changing a server-only flag must NOT alter the edge payload or its digest.
	doc2 := doc
	doc2.Flags = append([]flags.Flag(nil), doc.Flags...)
	doc2.Flags[0].Percentage = 10
	edgePayload2, err := flags.MarshalEdgePayload(doc2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(edgePayload, edgePayload2) {
		t.Fatalf("edge payload changed on server-only flag edit:\n1: %s\n2: %s", edgePayload, edgePayload2)
	}

	amJSON, err := json.Marshal(&core.AttackModeProfile{
		Enabled:    true,
		Difficulty: core.AttackModeMinDifficulty,
		TTLSeconds: 1800,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := srv.Apply(&agentpb.ApplyEdge{
		Version:  "1",
		PowKey:   powKey,
		FlagsKey: flagsKey,
		Hosts: []*agentpb.EdgeHost{
			{
				Host:      "app.example.com",
				OrgId:     "org_1",
				ServiceId: "svc_1",
				EnvId:     "env_1",
				Backends:  []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999", Weight: 1}},
				FlagsJson: edgePayload,
			},
			{
				Host:      "other.example.com",
				OrgId:     "org_1",
				ServiceId: "svc_1",
				EnvId:     "env_1",
				Backends:  []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999", Weight: 1}},
				FlagsJson: edgePayload,
			},
			{
				Host:      "priv.example.com",
				OrgId:     "org_1",
				ServiceId: "svc_1",
				EnvId:     "env_2",
				Protected: true,
				Backends:  []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999", Weight: 1}},
				FlagsJson: edgePayload,
			},
			{
				Host:      "noflags.example.com",
				OrgId:     "org_1",
				ServiceId: "svc_2",
				EnvId:     "env_1",
				Backends:  []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999", Weight: 1}},
			},
			{
				Host:      "wake.example.com",
				OrgId:     "org_1",
				ServiceId: "svc_3",
				EnvId:     "env_1",
				Wake:      true,
				FlagsJson: edgePayload,
			},
			{
				Host:           "attack.example.com",
				OrgId:          "org_1",
				ServiceId:      "svc_4",
				EnvId:          "env_1",
				Backends:       []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999", Weight: 1}},
				FlagsJson:      edgePayload,
				AttackModeJson: amJSON,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. GET /_berth/flags mints signed sticky __Host-berth_ff_id cookie and hides server-only flags + overrides/salt.
	req := httptest.NewRequest(http.MethodGet, "https://app.example.com/_berth/flags", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /_berth/flags = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, forbidden := range []string{"server_secret_flag", "salt_banner_22222", "vip@secret.example", "locale-zh"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("response leaked %q: %s", forbidden, body)
		}
	}
	var firstResp edgeFlagsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &firstResp); err != nil {
		t.Fatal(err)
	}
	if firstResp.Digest == "" {
		t.Fatalf("expected non-empty digest: %+v", firstResp)
	}
	if _, ok := firstResp.Flags["ui_banner"]; !ok {
		t.Fatalf("missing ui_banner: %+v", firstResp.Flags)
	}
	var stickyCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "__Host-berth_ff_id" {
			stickyCookie = c
		}
	}
	if stickyCookie == nil || !stickyCookie.HttpOnly || !stickyCookie.Secure {
		t.Fatalf("expected HttpOnly Secure __Host-berth_ff_id cookie, got %+v", rec.Result().Cookies())
	}
	if !strings.Contains(stickyCookie.Value, ".") {
		t.Fatalf("expected HMAC-signed cookie value (<id>.<sig>), got %q", stickyCookie.Value)
	}

	// 2. Subsequent GET with valid signed cookie stays deterministic and does not re-mint cookie.
	req2 := httptest.NewRequest(http.MethodGet, "https://app.example.com/_berth/flags", nil)
	req2.Header.Set("X-Forwarded-Proto", "https")
	req2.AddCookie(stickyCookie)
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	var secondResp edgeFlagsResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &secondResp); err != nil {
		t.Fatal(err)
	}
	if secondResp.Flags["ui_banner"].Variant != firstResp.Flags["ui_banner"].Variant {
		t.Fatalf("sticky cookie variant drifted: %+v vs %+v", firstResp.Flags["ui_banner"], secondResp.Flags["ui_banner"])
	}
	if len(rec2.Result().Cookies()) != 0 {
		t.Fatalf("unexpected Set-Cookie on repeat request: %+v", rec2.Result().Cookies())
	}

	// 3. Forged/unsigned cookie or cookie replayed from another host is rejected and re-minted.
	forgedReq := httptest.NewRequest(http.MethodGet, "https://app.example.com/_berth/flags", nil)
	forgedReq.Header.Set("X-Forwarded-Proto", "https")
	forgedReq.AddCookie(&http.Cookie{Name: "__Host-berth_ff_id", Value: "forgedVisitorId123456"})
	recForged := httptest.NewRecorder()
	srv.ServeHTTP(recForged, forgedReq)
	if recForged.Code != http.StatusOK || len(recForged.Result().Cookies()) == 0 {
		t.Fatalf("expected forged cookie to be re-minted, code=%d cookies=%+v", recForged.Code, recForged.Result().Cookies())
	}
	if recForged.Result().Cookies()[0].Value == "forgedVisitorId123456" {
		t.Fatal("forged unsigned cookie was accepted verbatim")
	}

	replayReq := httptest.NewRequest(http.MethodGet, "https://other.example.com/_berth/flags", nil)
	replayReq.Header.Set("X-Forwarded-Proto", "https")
	replayReq.AddCookie(stickyCookie) // signed for app.example.com
	recReplay := httptest.NewRecorder()
	srv.ServeHTTP(recReplay, replayReq)
	if recReplay.Code != http.StatusOK || len(recReplay.Result().Cookies()) == 0 {
		t.Fatalf("expected cross-host cookie to be re-minted, code=%d cookies=%+v", recReplay.Code, recReplay.Result().Cookies())
	}

	// 4. Overrides are stripped on Edge: even a validly signed cookie matching an override key gets bucketed normally.
	ovOnlyDoc := flags.Document{Flags: []flags.Flag{{
		Key:           "override_only",
		Status:        flags.StatusRunning,
		Percentage:    0,
		Salt:          "salt_ov_only_12345",
		Overrides:     map[string]string{"vip_subject_123456": "treatment"},
		ClientExposed: true,
	}}}
	ovRaw, err := flags.MarshalEdgePayload(ovOnlyDoc)
	if err != nil {
		t.Fatal(err)
	}
	ovParsed, err := flags.ParseEdgePayload(ovRaw)
	if err != nil {
		t.Fatal(err)
	}
	if len(ovParsed.Flags[0].Overrides) != 0 {
		t.Fatalf("overrides leaked into EdgePayload: %+v", ovParsed.Flags[0].Overrides)
	}
	ovRes := flags.EvaluateEdge(flags.Document{Flags: ovParsed.Flags}, "vip_subject_123456", nil, nil)
	if ovRes["override_only"].Enabled {
		t.Fatalf("override should never match on Edge: %+v", ovRes["override_only"])
	}

	// 5. Cross-origin POST is refused with 403.
	badPost := httptest.NewRequest(http.MethodPost, "https://app.example.com/_berth/flags", bytes.NewBufferString(`{"attributes":{"locale":"zh"}}`))
	badPost.Header.Set("X-Forwarded-Proto", "https")
	badPost.Header.Set("Origin", "https://evil.example")
	recBad := httptest.NewRecorder()
	srv.ServeHTTP(recBad, badPost)
	if recBad.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST = %d, want 403", recBad.Code)
	}

	// 6. Same-origin POST evaluates attribute targeting rule.
	okPost := httptest.NewRequest(http.MethodPost, "https://app.example.com/_berth/flags", bytes.NewBufferString(`{"attributes":{"locale":"zh"}}`))
	okPost.Header.Set("X-Forwarded-Proto", "https")
	okPost.Header.Set("Origin", "https://app.example.com")
	okPost.AddCookie(stickyCookie)
	recPost := httptest.NewRecorder()
	srv.ServeHTTP(recPost, okPost)
	if recPost.Code != http.StatusOK {
		t.Fatalf("same-origin POST = %d %s", recPost.Code, recPost.Body.String())
	}
	var postResp edgeFlagsResponse
	if err := json.Unmarshal(recPost.Body.Bytes(), &postResp); err != nil {
		t.Fatal(err)
	}
	if !postResp.Flags["ui_banner"].Enabled || postResp.Flags["ui_banner"].Variant != "treatment" {
		t.Fatalf("expected locale=zh rule hit: %+v", postResp.Flags["ui_banner"])
	}

	// 7. Protected host refuses unauthenticated /_berth/flags.
	privReq := httptest.NewRequest(http.MethodGet, "https://priv.example.com/_berth/flags", nil)
	privReq.Header.Set("X-Forwarded-Proto", "https")
	recPriv := httptest.NewRecorder()
	srv.ServeHTTP(recPriv, privReq)
	if recPriv.Code != http.StatusUnauthorized && recPriv.Code != http.StatusFound {
		t.Fatalf("protected host unauthenticated = %d, want 401/302", recPriv.Code)
	}

	// 8. Hosts without client-exposed flags or in wake mode return 404 and mint NO cookie.
	for _, host := range []string{"noflags.example.com", "wake.example.com"} {
		r := httptest.NewRequest(http.MethodGet, "https://"+host+"/_berth/flags", nil)
		r.Header.Set("X-Forwarded-Proto", "https")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s /_berth/flags = %d, want 404", host, w.Code)
		}
		if len(w.Result().Cookies()) != 0 {
			t.Fatalf("%s unexpectedly minted cookie on 404: %+v", host, w.Result().Cookies())
		}
	}

	// 9. Attack Mode blocks unverified requests to /_berth/flags (no bypass).
	amReq := httptest.NewRequest(http.MethodGet, "https://attack.example.com/_berth/flags", nil)
	amReq.Header.Set("X-Forwarded-Proto", "https")
	amReq.RemoteAddr = "198.51.100.7:1234"
	recAM := httptest.NewRecorder()
	srv.ServeHTTP(recAM, amReq)
	if recAM.Code == http.StatusOK {
		t.Fatalf("attack mode host allowed unchallenged /_berth/flags: %d %s", recAM.Code, recAM.Body.String())
	}

	// 10. berth_ff_id cookies are recognized as Berth internal cookies and stripped before upstream.
	if !isBerthCookie("__Host-berth_ff_id") || !isBerthCookie("berth_ff_id") {
		t.Fatal("expected isBerthCookie to recognize berth_ff_id cookies")
	}

	// 11. Per-IP rate limit (60 req / 10s) returns 429 with Retry-After.
	limited := false
	for i := range flagsIPRateLimit + 5 {
		r := httptest.NewRequest(http.MethodGet, "https://app.example.com/_berth/flags", nil)
		r.Header.Set("X-Forwarded-Proto", "https")
		r.RemoteAddr = "203.0.113.99:5555"
		r.AddCookie(stickyCookie)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code == http.StatusTooManyRequests {
			if w.Header().Get("Retry-After") == "" {
				t.Fatalf("429 missing Retry-After header at iter %d", i)
			}
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("expected per-IP rate limit 429 on /_berth/flags")
	}
}
