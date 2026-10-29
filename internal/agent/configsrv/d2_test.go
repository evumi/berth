package configsrv

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func TestD2GatewayUsesNetworkScopeAndSameNodeLoopback(t *testing.T) {
	hits := 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path != "/v3/pipeline" || r.Header.Get("Authorization") != "Bearer preview-jwt" || r.Header.Get("Cookie") != "" {
			t.Errorf("unexpected forwarded request: %s", r.URL.Path)
		}
		io.WriteString(w, `{"results":[],"base_url":null}`)
	}))
	defer backend.Close()
	s := New(Config{NodeID: "local"})
	defer s.Close()
	e := envCfg("pr1", `{}`, 1)
	e.D2 = &agentpb.EnvD2{Backend: strings.TrimPrefix(backend.URL, "http://"), NodeId: "local", ResourceEnvironmentId: "env_resources_p"}
	if err := s.Apply(context.Background(), &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{e}}); err != nil {
		t.Fatal(err)
	}
	s.listeners["127.0.0.1"] = &listener{network: e.Network}
	request := func(ip, path string) int {
		r := httptest.NewRequest("POST", path, strings.NewReader(`{"requests":[]}`))
		r.Header.Set("Authorization", "Bearer preview-jwt")
		r.Header.Set("Cookie", "panel-session=secret")
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP(ip), Port: 1234}))
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Code
	}
	if got := request("127.0.0.1", "/v1/d2/v3/pipeline"); got != 200 {
		t.Fatal(got)
	}
	if got := request("127.0.0.2", "/v1/d2/v3/pipeline"); got != 503 {
		t.Fatal("another network reached backend", got)
	}
	for _, path := range []string{"/v1/d2/v1/namespaces", "/v1/d2/health", "/v1/d2/v3/pipeline?target=http://evil.invalid"} {
		if got := request("127.0.0.1", path); got == 200 {
			t.Fatal("unsafe path", path)
		}
	}
	e.D2.NodeId = "other-node"
	if err := s.Apply(context.Background(), &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{e}}); err != nil {
		t.Fatal(err)
	}
	if got := request("127.0.0.1", "/v1/d2/v3/pipeline"); got != 503 {
		t.Fatal("remote loopback accepted", got)
	}
	if hits != 1 {
		t.Fatalf("unexpected upstream requests: %d", hits)
	}
	// Drop dummy listener before Close: it has no actual socket.
	delete(s.listeners, "127.0.0.1")
}
