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
	"github.com/evumi/berth/internal/flags"
)

func TestEdgeFeatureFlagsEndpoint(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	srv := New(Config{Now: func() time.Time { return now }})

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
	edgePayload, err := flags.MarshalEdgePayload(4, "digest_v4", doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Apply(&agentpb.ApplyEdge{
		Version: "1",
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
				Host:      "priv.example.com",
				OrgId:     "org_1",
				ServiceId: "svc_1",
				EnvId:     "env_2",
				Protected: true,
				Backends:  []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:9999", Weight: 1}},
				FlagsJson: edgePayload,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. GET /_berth/flags mints sticky __Host-berth_ff_id cookie and hides server-only flags + overrides/salt.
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
	if firstResp.Version != 4 || firstResp.Digest != "digest_v4" {
		t.Fatalf("unexpected header metadata: %+v", firstResp)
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

	// 2. Subsequent GET with sticky cookie stays deterministic and does not re-mint cookie.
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

	// 3. Cross-origin POST is refused with 403.
	badPost := httptest.NewRequest(http.MethodPost, "https://app.example.com/_berth/flags", bytes.NewBufferString(`{"attributes":{"locale":"zh"}}`))
	badPost.Header.Set("X-Forwarded-Proto", "https")
	badPost.Header.Set("Origin", "https://evil.example")
	recBad := httptest.NewRecorder()
	srv.ServeHTTP(recBad, badPost)
	if recBad.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST = %d, want 403", recBad.Code)
	}

	// 4. Same-origin POST evaluates attribute targeting rule.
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

	// 5. Protected host refuses unauthenticated /_berth/flags.
	privReq := httptest.NewRequest(http.MethodGet, "https://priv.example.com/_berth/flags", nil)
	privReq.Header.Set("X-Forwarded-Proto", "https")
	recPriv := httptest.NewRecorder()
	srv.ServeHTTP(recPriv, privReq)
	if recPriv.Code != http.StatusUnauthorized && recPriv.Code != http.StatusFound {
		t.Fatalf("protected host unauthenticated = %d, want 401/302", recPriv.Code)
	}
}
