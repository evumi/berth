//go:build docker

package configsrv

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

func TestD2GatewayRealLibSQL(t *testing.T) {
	ctx := context.Background()
	rt, err := docker.New(ctx, docker.Options{BackendIP: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	pub, priv, _ := ed25519.GenerateKey(nil)
	b64 := base64.RawURLEncoding
	sign := func(key ed25519.PrivateKey) string {
		body := b64.EncodeToString([]byte(`{"alg":"EdDSA","typ":"JWT"}`)) + "." + b64.EncodeToString([]byte(`{"a":"rw"}`))
		return body + "." + b64.EncodeToString(ed25519.Sign(key, []byte(body)))
	}
	token := sign(priv)
	run, err := rt.RunContainer(ctx, &agentpb.RunContainer{InstanceId: fmt.Sprintf("ins_d2_test_%d", time.Now().UnixNano()), Name: fmt.Sprintf("berth-d2-gateway-test-%d", time.Now().UnixNano()), Image: "ghcr.io/tursodatabase/libsql-server:v0.24.33", ContainerPort: 8080, MemoryMb: 256, Env: map[string]string{"SQLD_NODE": "standalone", "SQLD_AUTH_JWT_KEY": b64.EncodeToString(pub)}})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.RemoveContainer(ctx, run.ContainerId)
	server := New(Config{NodeID: "local"})
	defer server.Close()
	for i, env := range []string{"pr1", "pr2"} {
		e := envCfg(env, `{}`, 1)
		e.D2 = &agentpb.EnvD2{Backend: run.BackendAddr, NodeId: "local", ResourceEnvironmentId: "env_resources_p"}
		if err := server.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{e}}); err != nil {
			t.Fatal(err)
		}
		ip := fmt.Sprintf("127.0.0.%d", i+1)
		server.listeners[ip] = &listener{network: e.Network}
		defer delete(server.listeners, ip)
	}
	request := func(ip, token, sql string) (int, string) {
		body := fmt.Sprintf(`{"requests":[{"type":"execute","stmt":{"sql":%q}},{"type":"close"}]}`, sql)
		req := httptest.NewRequest("POST", "/v1/d2/v2/pipeline", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req = req.WithContext(context.WithValue(ctx, http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP(ip)}))
		w := httptest.NewRecorder()
		server.Handler().ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		code, body := request("127.0.0.1", token, "CREATE TABLE IF NOT EXISTS shared(value TEXT)")
		if code == 200 && !strings.Contains(body, `"type":"error"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("libSQL not ready: %d %s", code, body)
		}
		time.Sleep(100 * time.Millisecond)
	}
	code, body := request("127.0.0.1", token, "INSERT INTO shared VALUES ('from-pr1')")
	if code != 200 || strings.Contains(body, `"type":"error"`) {
		t.Fatalf("write: %d %s", code, body)
	}
	code, body = request("127.0.0.2", token, "SELECT value FROM shared")
	if code != 200 || !strings.Contains(body, "from-pr1") {
		t.Fatalf("shared read: %d %s", code, body)
	}
	if strings.Contains(body, run.BackendAddr) {
		t.Fatal("backend routing address leaked")
	}
	_, other, _ := ed25519.GenerateKey(nil)
	code, _ = request("127.0.0.2", sign(other), "SELECT value FROM shared")
	if code == 200 {
		t.Fatal("another scope JWT accepted")
	}
}
