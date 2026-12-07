package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
)

func TestSandboxEgressProxySecretInjection(t *testing.T) {
	const realKey = "sk-ant-real-super-secret-value-9999"

	var gotHeader, gotPath, gotQuery string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Api-Key")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("X-Upstream", "ok")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	stateFile := filepath.Join(t.TempDir(), "proxy-state.json")
	proxy := newSandboxEgressProxy(nil, netguard.Policy{AllowLocal: true, AllowPrivate: true}, nil)
	proxy.policy.AllowLocal = true
	proxy.policy.AllowPrivate = true
	proxy.stateFile = stateFile
	defer proxy.Close()

	cfg, _, err := proxy.registerOnBridgeWithSecrets(
		context.Background(),
		"sbx_sec1",
		nil,
		[]*agentpb.SandboxEgressSecret{{
			Name:           "anthropic",
			TargetBaseUrl:  upstream.URL,
			HeaderName:     "x-api-key",
			SecretValue:    realKey,
			EnvBaseUrl:     "ANTHROPIC_BASE_URL",
			EnvPlaceholder: "ANTHROPIC_API_KEY",
		}},
		"bsx-egress",
		netip.MustParseAddr("127.0.0.1"),
	)
	if err != nil {
		t.Fatalf("registerOnBridgeWithSecrets: %v", err)
	}

	// Real secret must NEVER be present in returned container env or persisted proxy state file.
	baseURL := cfg.UpstreamEnv["ANTHROPIC_BASE_URL"]
	placeholder := cfg.UpstreamEnv["ANTHROPIC_API_KEY"]
	if !strings.Contains(baseURL, "/upstreams/sbx_sec1/anthropic") {
		t.Fatalf("unexpected ANTHROPIC_BASE_URL = %q", baseURL)
	}
	if !strings.HasPrefix(placeholder, sandboxProxyPlaceholderPrefix) || strings.Contains(placeholder, realKey) {
		t.Fatalf("unexpected placeholder = %q", placeholder)
	}
	if rawState, err := os.ReadFile(stateFile); err == nil && strings.Contains(string(rawState), realKey) {
		t.Fatalf("real secret leaked into persisted proxy state file: %s", string(rawState))
	}

	// 1. Valid placeholder injects real upstream header and strips placeholder.
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/messages?beta=1", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("x-api-key", placeholder)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode, string(body))
	}
	if gotHeader != realKey || gotPath != "/v1/messages" || gotQuery != "beta=1" {
		t.Fatalf("upstream saw header=%q path=%q query=%q", gotHeader, gotPath, gotQuery)
	}

	// 2. Missing or wrong placeholder is rejected 401 and never reaches upstream.
	gotHeader = ""
	badReq, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/messages", nil)
	badReq.Header.Set("x-api-key", "berth-proxy-wrong")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", badResp.StatusCode)
	}
	if gotHeader != "" {
		t.Fatalf("unauthorized request reached upstream")
	}
}
