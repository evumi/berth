package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/panel/analytics"
)

type fakeEnroll struct {
	Analytics
	err   error
	token string
	req   analytics.EnrollRequest
	calls int
}

func (f *fakeEnroll) Enroll(_ context.Context, token string, req analytics.EnrollRequest) (analytics.EnrollResponse, error) {
	f.calls++
	f.token, f.req = token, req
	if f.err != nil {
		return analytics.EnrollResponse{}, f.err
	}
	return analytics.EnrollResponse{
		Contract:     1,
		ProviderID:   "anp_1",
		Client:       analytics.EnrollClient{ClientID: "berth-org_1-evi_1", RedirectURIs: []string{"https://panel.example/cb"}},
		Host:         analytics.EnrollHost{Kind: "berth", Account: analytics.EnrollAccount{ID: "org_1", Name: "Acme"}},
		RefreshAfter: 21600,
	}, nil
}

const enrollBody = `{"contract":1,"instance_id":"evi_1","app_url":"https://analytics.example.com","instance_key":{"kty":"EC","crv":"P-256"}}`

func enrollCall(t *testing.T, h *harness, authorization, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.srv.URL+apiPrefix+"/integrations/evumi/enroll", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, out
}

func enrollErrCode(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func configBearer(t *testing.T) string {
	t.Helper()
	tok, err := configdoc.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + tok
}

func TestEnrollSuccessShape(t *testing.T) {
	fake := &fakeEnroll{}
	h := newHarness(t, func(d *Deps) { d.Analytics = fake })
	bearer := configBearer(t)
	status, out := enrollCall(t, h, bearer, enrollBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d, body = %v", status, out)
	}
	if out["provider_id"] != "anp_1" || out["refresh_after"] != float64(21600) {
		t.Fatalf("body = %v", out)
	}
	client, _ := out["client"].(map[string]any)
	if client["client_id"] != "berth-org_1-evi_1" {
		t.Fatalf("client = %v", client)
	}
	if fake.token != strings.TrimPrefix(bearer, "Bearer ") || fake.req.InstanceID != "evi_1" || fake.req.AppURL != "https://analytics.example.com" {
		t.Fatalf("service got token/req %q %+v", fake.token, fake.req)
	}
}

func TestEnrollRefusalCodes(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"unauthorized", analytics.ErrEnrollUnauthorized, http.StatusUnauthorized, "unauthorized"},
		{"not production", analytics.ErrNotProduction, http.StatusForbidden, "not_production"},
		{"not integration", analytics.ErrNotIntegration, http.StatusForbidden, "not_integration"},
		{"instance unverified", analytics.ErrInstanceUnverified, http.StatusConflict, "instance_unverified"},
		{"instance conflict", analytics.ErrInstanceConflict, http.StatusConflict, "instance_conflict"},
		{"deregistered", analytics.ErrDeregistered, http.StatusGone, "deregistered"},
		{"wrapped refusal", fmt.Errorf("discovery: %w", analytics.ErrInstanceUnverified), http.StatusConflict, "instance_unverified"},
		{"provider unavailable", analytics.ErrProviderUnavailable, http.StatusServiceUnavailable, "analytics_provider_unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, func(d *Deps) { d.Analytics = &fakeEnroll{err: tc.err} })
			status, out := enrollCall(t, h, configBearer(t), enrollBody)
			if status != tc.status || enrollErrCode(out) != tc.code {
				t.Fatalf("status = %d code = %q, want %d %q", status, enrollErrCode(out), tc.status, tc.code)
			}
		})
	}
}

func TestEnrollRequiresConfigToken(t *testing.T) {
	for _, authorization := range []string{"", "Bearer bcfg_short", "Basic abc"} {
		t.Run(authorization, func(t *testing.T) {
			fake := &fakeEnroll{}
			h := newHarness(t, func(d *Deps) { d.Analytics = fake })
			status, out := enrollCall(t, h, authorization, enrollBody)
			if status != http.StatusUnauthorized || enrollErrCode(out) != "unauthorized" {
				t.Fatalf("status = %d code = %q", status, enrollErrCode(out))
			}
			if fake.calls != 0 {
				t.Fatal("refused request reached the analytics service")
			}
		})
	}
}

func TestEnrollRateLimitsPerToken(t *testing.T) {
	fake := &fakeEnroll{}
	h := newHarness(t, func(d *Deps) { d.Analytics = fake })
	bearer := configBearer(t)
	var ok, limited int
	for range 15 {
		status, out := enrollCall(t, h, bearer, enrollBody)
		switch status {
		case http.StatusOK:
			ok++
		case http.StatusTooManyRequests:
			limited++
			if enrollErrCode(out) != "rate_limited" {
				t.Fatalf("429 code = %q", enrollErrCode(out))
			}
		default:
			t.Fatalf("status = %d body = %v", status, out)
		}
	}
	if ok != 10 || limited != 5 {
		t.Fatalf("ok = %d limited = %d, want 10 and 5", ok, limited)
	}
}

func TestEnrollRateLimitsPerIPAcrossRandomTokens(t *testing.T) {
	fake := &fakeEnroll{}
	h := newHarness(t, func(d *Deps) { d.Analytics = fake })
	var ok, limited int
	for range 35 {
		status, out := enrollCall(t, h, configBearer(t), enrollBody)
		switch status {
		case http.StatusOK:
			ok++
		case http.StatusTooManyRequests:
			limited++
			if enrollErrCode(out) != "rate_limited" {
				t.Fatalf("429 code = %q", enrollErrCode(out))
			}
		default:
			t.Fatalf("status = %d body = %v", status, out)
		}
	}
	if ok != 30 || limited != 5 {
		t.Fatalf("ok = %d limited = %d, want 30 and 5", ok, limited)
	}
}

func TestRevealLimiterMaxKeysCap(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := &revealLimiter{limit: 2, window: time.Minute, maxKeys: 3}
	for i := range 3 {
		if ok, _ := l.allow(fmt.Sprintf("k%d", i), now); !ok {
			t.Fatalf("key %d unexpectedly rejected", i)
		}
	}
	// Table is full: a brand new key must fail closed without growing the map.
	if ok, _ := l.allow("overflow", now); ok {
		t.Fatal("overflow key should be rejected when map is at maxKeys")
	}
	if len(l.hits) != 3 {
		t.Fatalf("map grew past maxKeys: len=%d", len(l.hits))
	}
	// Existing keys still retain their remaining budget.
	if ok, _ := l.allow("k0", now); !ok {
		t.Fatal("existing key k0 should still be allowed")
	}
	// After the window elapses, idle entries are swept and new keys are admitted again.
	now = now.Add(61 * time.Second)
	if ok, _ := l.allow("fresh", now); !ok {
		t.Fatal("fresh key should be admitted after window expiry")
	}
}
