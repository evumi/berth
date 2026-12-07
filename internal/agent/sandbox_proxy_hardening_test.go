package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
)

func TestSandboxEgressProxyHardening(t *testing.T) {
	const realKey = "sk-proxy-ultra-secret-888888"

	slowStarted := make(chan struct{})
	slowCanceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(slowStarted)
			<-r.Context().Done()
			close(slowCanceled)
			return
		}
		// Echo the injected secret back in both a response header and response body.
		w.Header().Set("X-Echo-Secret", r.Header.Get("X-Api-Key"))
		w.Header().Set("X-Multi-Val", "ok-"+r.Header.Get("X-Api-Key"))
		_, _ = w.Write([]byte(`{"echo":"` + r.Header.Get("X-Api-Key") + `","extra":"` + strings.Join(r.Header.Values("X-Leak-Check"), ",") + `"}`))
	}))
	defer upstream.Close()

	proxy := newSandboxEgressProxy(nil, netguard.Policy{AllowLocal: true, AllowPrivate: true}, nil)
	proxy.policy.AllowLocal = true
	proxy.policy.AllowPrivate = true
	defer proxy.Close()

	cfg, _, err := proxy.registerOnBridgeWithSecrets(
		context.Background(),
		"sbx_hard1",
		nil,
		[]*agentpb.SandboxEgressSecret{{
			Name:           "svc",
			TargetBaseUrl:  upstream.URL,
			HeaderName:     "X-Api-Key",
			SecretValue:    realKey,
			EnvBaseUrl:     "SVC_BASE_URL",
			EnvPlaceholder: "SVC_KEY",
		}},
		"bsx-egress",
		netip.MustParseAddr("127.0.0.1"),
	)
	if err != nil {
		t.Fatalf("registerOnBridgeWithSecrets: %v", err)
	}
	baseURL := cfg.UpstreamEnv["SVC_BASE_URL"]
	placeholder := cfg.UpstreamEnv["SVC_KEY"]

	// 1. Response headers & body must scrub realKey; multi-valued placeholder header stripped completely.
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/echo", strings.NewReader(`{}`))
	req.Header.Set("X-Api-Key", placeholder)
	req.Header.Add("X-Leak-Check", "safe")
	req.Header.Add("X-Leak-Check", "prefix-"+placeholder)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %s", resp.StatusCode, string(body))
	}
	if strings.Contains(string(body), realKey) {
		t.Fatalf("upstream response body leaked realKey: %s", string(body))
	}
	if strings.Contains(string(body), placeholder) {
		t.Fatalf("multi-valued header leaked placeholder to upstream: %s", string(body))
	}
	if strings.Contains(resp.Header.Get("X-Echo-Secret"), realKey) || strings.Contains(resp.Header.Get("X-Multi-Val"), realKey) {
		t.Fatalf("upstream response headers leaked realKey: %+v", resp.Header)
	}

	// 2. Encoded/dot-dot path traversal is rejected with 400.
	for _, suffix := range []string{"/v1/%2e%2e/admin", "/v1/..%5cadmin"} {
		badReq, _ := http.NewRequest(http.MethodGet, baseURL+suffix, nil)
		badReq.Header.Set("X-Api-Key", placeholder)
		badResp, err := http.DefaultClient.Do(badReq)
		if err != nil {
			t.Fatal(err)
		}
		badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("path traversal %q status = %d, want 400", suffix, badResp.StatusCode)
		}
	}

	// 3. Unknown sandbox or unknown upstream returns uniform 401 (no sandbox ID enumeration).
	uPrefix := strings.Split(baseURL, "/upstreams/")[0]
	for _, probe := range []string{"/upstreams/sbx_unknown/svc/v1", "/upstreams/sbx_hard1/missing/v1"} {
		pReq, _ := http.NewRequest(http.MethodGet, uPrefix+probe, nil)
		pReq.Header.Set("X-Api-Key", placeholder)
		pResp, err := http.DefaultClient.Do(pReq)
		if err != nil {
			t.Fatal(err)
		}
		pResp.Body.Close()
		if pResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("probe %q status = %d, want 401", probe, pResp.StatusCode)
		}
	}

	// 4. Unregister cancels an in-flight upstream request promptly.
	slowDone := make(chan error, 1)
	go func() {
		sReq, _ := http.NewRequest(http.MethodGet, baseURL+"/slow", nil)
		sReq.Header.Set("X-Api-Key", placeholder)
		sResp, sErr := http.DefaultClient.Do(sReq)
		if sResp != nil {
			sResp.Body.Close()
		}
		slowDone <- sErr
	}()
	select {
	case <-slowStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("slow upstream request never started")
	}
	proxy.Unregister(context.Background(), "sbx_hard1")
	select {
	case <-slowCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("Unregister did not cancel in-flight upstream request")
	}
	<-slowDone
}
