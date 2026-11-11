package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// serveMCP runs berth mcp on an in-memory transport and returns a connected client.
func serveMCP(t *testing.T, errOut io.Writer, args ...string) *mcp.ClientSession {
	t.Helper()
	ct, st := mcp.NewInMemoryTransports()
	old := mcpTransport
	mcpTransport = func() mcp.Transport { return st }
	t.Cleanup(func() { mcpTransport = old })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, append([]string{"mcp"}, args...), io.Discard, errOut, "test") }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cs.Close()
		cancel()
		if err := <-done; err != nil {
			t.Errorf("berth mcp: %v", err)
		}
	})
	return cs
}

func mcpCall(t *testing.T, cs *mcp.ClientSession, name string, args any) (bool, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res)
	return res.IsError, string(b)
}

func TestMCPAgainstPanel(t *testing.T) {
	for _, k := range []string{"BERTH_ORG", "BERTH_PROJECT", "BERTH_SERVICE", "BERTH_ENV", "BERTH_PANEL"} {
		t.Setenv(k, "")
	}
	t.Setenv("BERTH_ORG", "org_1")
	var bodies sync.Map
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer access-secret" || r.Header.Get("User-Agent") != "berth-cli/test mcp" {
			t.Errorf("headers %v", r.Header)
		}
		b, _ := io.ReadAll(r.Body)
		bodies.Store(r.Method+" "+r.URL.Path, string(b))
		switch r.URL.Path {
		case "/api/v1/orgs/org_1/services/svc_1":
			io.WriteString(w, `{"id":"svc_1"}`)
		case "/api/v1/orgs/org_1/environments/env_1/variables":
			io.WriteString(w, `{"items":[{"key":"API_KEY","last4":"cret"}]}`)
		default:
			http.NotFound(w, r)
		}
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	var errOut bytes.Buffer
	cs := serveMCP(t, &errOut, "--panel", server.URL, "--config-dir", s.dir)
	isErr, text := mcpCall(t, cs, "berth_read", map[string]any{"command": "service get", "args": map[string]any{"service": "svc_1"}})
	if isErr || !strings.Contains(text, `berth service get --org org_1 --service svc_1`) {
		t.Fatalf("service get: %s", text)
	}
	isErr, text = mcpCall(t, cs, "berth_write", map[string]any{"command": "variable set", "args": map[string]any{"env": "env_1", "key": "API_KEY", "value": "s3cret"}})
	if isErr {
		t.Fatalf("variable set: %s", text)
	}
	if b, _ := bodies.Load("PUT /api/v1/orgs/org_1/environments/env_1/variables"); !strings.Contains(b.(string), "s3cret") {
		t.Fatalf("panel did not get the value: %v", b)
	}
	if strings.Contains(text, "s3cret") || strings.Contains(text, "access-secret") {
		t.Fatalf("a secret reached the result: %s", text)
	}
	if strings.Contains(errOut.String(), "s3cret") || strings.Contains(errOut.String(), "secret") {
		t.Fatalf("stderr: %s", errOut.String())
	}
}

func TestMCPRefreshesOnce(t *testing.T) {
	var rotations atomic.Int32
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			rotations.Add(1)
			io.WriteString(w, `{"access_token":"new-access","refresh_token":"new-refresh","token_type":"Bearer","expires_in":3600}`)
		default:
			io.WriteString(w, `{"user":{"id":"usr_1"}}`)
		}
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, true)
	cs := serveMCP(t, io.Discard, "--panel", server.URL, "--config-dir", s.dir)
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if isErr, text := mcpCall(t, cs, "berth_context", nil); isErr || !strings.Contains(text, "user:usr_1@127.0.0.1") {
				t.Errorf("context: %s", text)
			}
		})
	}
	wg.Wait()
	if rotations.Load() != 1 {
		t.Fatalf("%d refreshes", rotations.Load())
	}
}

func TestMCPStartsSignedOut(t *testing.T) {
	t.Setenv("BERTH_PANEL", "")
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	cs := serveMCP(t, &errOut, "--config-dir", dir)
	if isErr, text := mcpCall(t, cs, "berth_search", map[string]any{"query": "deploy"}); isErr || !strings.Contains(text, "deployment create") {
		t.Fatalf("search: %s", text)
	}
	if isErr, text := mcpCall(t, cs, "berth_read", map[string]any{"command": "whoami"}); !isErr || !strings.Contains(text, "berth login") {
		t.Fatalf("read without a login: %s", text)
	}
	if !strings.Contains(errOut.String(), "only berth_search works") {
		t.Fatalf("stderr: %q", errOut.String())
	}
}

// Stdout carries JSON-RPC and nothing else: the command's own output writer stays empty.
func TestMCPStdoutIsProtocolOnly(t *testing.T) {
	t.Setenv("BERTH_PANEL", "")
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	old := mcpTransport
	mcpTransport = func() mcp.Transport { return &mcp.IOTransport{Reader: inR, Writer: outW} }
	t.Cleanup(func() { mcpTransport = old })
	var out, errOut bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- Run(context.Background(), []string{"mcp", "--config-dir", t.TempDir()}, &out, &errOut, "test")
		outW.Close()
	}()
	go func() {
		for _, m := range []string{
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		} {
			io.WriteString(inW, m+"\n")
		}
	}()
	sc := bufio.NewScanner(outR)
	sc.Buffer(nil, 1<<20)
	for seen := 0; seen < 2 && sc.Scan(); seen++ {
		var msg struct {
			JSONRPC string          `json:"jsonrpc"`
			Result  json.RawMessage `json:"result"`
		}
		if json.Unmarshal(sc.Bytes(), &msg) != nil || msg.JSONRPC != "2.0" || msg.Result == nil {
			t.Fatalf("not a JSON-RPC result: %s", sc.Text())
		}
	}
	inW.Close()
	go io.Copy(io.Discard, outR)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("stdout writer got %q", out.String())
	}
}
