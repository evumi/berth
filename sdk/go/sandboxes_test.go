package config

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSandboxClientLifecycleAndOperations(t *testing.T) {
	const token = "btk_sandbox_secret_token"
	type reqRec struct {
		method string
		uri    string
		auth   string
		body   map[string]any
	}
	var seen []reqRec

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &body)
		}
		seen = append(seen, reqRec{method: r.Method, uri: r.URL.RequestURI(), auth: r.Header.Get("Authorization"), body: body})
		w.Header().Set("Content-Type", "application/json")

		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/orgs/org_1/sandboxes/templates":
			io.WriteString(w, `{"templates":[{"key":"python","name":"Python 3.13","image":"python:3.13-slim","default_cpu_milli":1000,"default_memory_mb":512,"default_disk_mb":256}]}`)
		case "POST /api/v1/orgs/org_1/sandboxes":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"sbx_1","org_id":"org_1","template":"python","image":"python:3.13-slim","status":"running","network_mode":"isolated","runtime_mode":"runsc","rootfs_mode":"readonly","idle_timeout_seconds":300}`)
		case "GET /api/v1/orgs/org_1/sandboxes":
			io.WriteString(w, `{"items":[{"id":"sbx_1","org_id":"org_1","status":"running","image":"python:3.13-slim"}]}`)
		case "GET /api/v1/orgs/org_1/sandboxes/sbx_1":
			io.WriteString(w, `{"id":"sbx_1","org_id":"org_1","status":"running","image":"python:3.13-slim","env":[{"key":"API_KEY","last4":"1234"}]}`)
		case "POST /api/v1/orgs/org_1/sandboxes/sbx_1/exec":
			io.WriteString(w, `{"exit_code":0,"stdout":"42\n","stderr":"","duration_ms":15,"timed_out":false,"truncated":false}`)
		case "GET /api/v1/orgs/org_1/sandboxes/sbx_1/files":
			if r.URL.Query().Get("list") == "1" {
				io.WriteString(w, `{"entries":[{"name":"app.py","path":"/home/user/app.py","is_dir":false,"size":12,"mode":"-rw-r--r--"}]}`)
			} else {
				io.WriteString(w, `{"path":"/home/user/app.py","content":"print(42)\n","encoding":"utf8","size":10}`)
			}
		case "PUT /api/v1/orgs/org_1/sandboxes/sbx_1/files":
			io.WriteString(w, `{"path":"/home/user/app.py","size":10}`)
		case "DELETE /api/v1/orgs/org_1/sandboxes/sbx_1/files":
			w.WriteHeader(http.StatusNoContent)
		case "PATCH /api/v1/orgs/org_1/sandboxes/sbx_1/timeout":
			io.WriteString(w, `{"id":"sbx_1","org_id":"org_1","status":"running","idle_timeout_seconds":1800}`)
		case "POST /api/v1/orgs/org_1/sandboxes/sbx_1/kill":
			io.WriteString(w, `{"id":"sbx_1","org_id":"org_1","status":"stopped"}`)
		case "DELETE /api/v1/orgs/org_1/sandboxes/sbx_1":
			w.WriteHeader(http.StatusNoContent)
		case "POST /api/v1/orgs/org_1/sandboxes/sbx_1/ports":
			io.WriteString(w, `{"port":{"container_port":5173,"hostname":"sbx1-5173.acme.preview.example","protected":true},"url":"https://sbx1-5173.acme.preview.example","access_token":"tok_once"}`)
		case "DELETE /api/v1/orgs/org_1/sandboxes/sbx_1/ports/5173":
			w.WriteHeader(http.StatusNoContent)
		case "POST /api/v1/orgs/org_1/sandboxes/sbx_1/snapshots":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"sbs_1","org_id":"org_1","sandbox_id":"sbx_1","name":"snap-1","image":"python:3.13-slim","size_bytes":2048}`)
		case "GET /api/v1/orgs/org_1/sandboxes/snapshots":
			io.WriteString(w, `{"items":[{"id":"sbs_1","org_id":"org_1","name":"snap-1","image":"python:3.13-slim","size_bytes":2048}]}`)
		case "DELETE /api/v1/orgs/org_1/sandboxes/snapshots/sbs_1":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":{"code":"not_found","message":"no such route"}}`)
		}
	}))
	defer srv.Close()

	// Accept baseURL with trailing /api/v1/ as well.
	client := NewSandboxClient(srv.URL+"/api/v1/", "org_1", token, WithSandboxTimeout(5*time.Second))
	ctx := context.Background()

	tpls, err := client.Templates(ctx)
	if err != nil || len(tpls) != 1 || tpls[0].Key != "python" {
		t.Fatalf("Templates: %+v err=%v", tpls, err)
	}

	sbx, err := client.Create(ctx, SandboxCreateOptions{
		Name:     "worker",
		Template: "python",
		CPUMilli: 1000,
		MemoryMB: 512,
		Env:      map[string]string{"API_KEY": "secret1234"},
	})
	if err != nil || sbx.ID != "sbx_1" || sbx.Status != "running" {
		t.Fatalf("Create: %+v err=%v", sbx, err)
	}

	list, err := client.List(ctx, &SandboxListOptions{Status: "running", NodeID: "node_1", Limit: 10})
	if err != nil || len(list) != 1 || list[0].ID != "sbx_1" {
		t.Fatalf("List: %+v err=%v", list, err)
	}
	if seen[len(seen)-1].uri != "/api/v1/orgs/org_1/sandboxes?limit=10&node_id=node_1&status=running" {
		t.Fatalf("List URI = %s", seen[len(seen)-1].uri)
	}

	got, err := client.Get(ctx, "sbx_1")
	if err != nil || len(got.Env) != 1 || got.Env[0].Last4 != "1234" {
		t.Fatalf("Get: %+v err=%v", got, err)
	}

	execRes, err := client.Exec(ctx, "sbx_1", SandboxExecOptions{Argv: []string{"python3", "-c", "print(42)"}, TimeoutMS: 5000})
	if err != nil || execRes.ExitCode != 0 || execRes.Stdout != "42\n" {
		t.Fatalf("Exec: %+v err=%v", execRes, err)
	}

	wr, err := client.WriteFile(ctx, "sbx_1", SandboxFileWriteOptions{Path: "/home/user/app.py", Content: "print(42)\n", Encoding: "utf8", Mode: "0644"})
	if err != nil || wr.Size != 10 {
		t.Fatalf("WriteFile: %+v err=%v", wr, err)
	}

	rd, err := client.ReadFile(ctx, "sbx_1", "/home/user/app.py", "utf8")
	if err != nil || rd.Content != "print(42)\n" {
		t.Fatalf("ReadFile: %+v err=%v", rd, err)
	}

	entries, err := client.ListFiles(ctx, "sbx_1", "", 2)
	if err != nil || len(entries) != 1 || entries[0].Name != "app.py" {
		t.Fatalf("ListFiles: %+v err=%v", entries, err)
	}
	if seen[len(seen)-1].uri != "/api/v1/orgs/org_1/sandboxes/sbx_1/files?depth=2&list=1&path=%2Fhome%2Fuser" {
		t.Fatalf("ListFiles URI = %s", seen[len(seen)-1].uri)
	}

	if err := client.DeleteFile(ctx, "sbx_1", "/home/user/app.py"); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}

	ext, err := client.ExtendTimeout(ctx, "sbx_1", 1800)
	if err != nil || ext.IdleTimeoutSeconds != 1800 {
		t.Fatalf("ExtendTimeout: %+v err=%v", ext, err)
	}

	portRes, err := client.ExposePort(ctx, "sbx_1", 5173, true)
	if err != nil || portRes.URL != "https://sbx1-5173.acme.preview.example" || portRes.AccessToken != "tok_once" {
		t.Fatalf("ExposePort: %+v err=%v", portRes, err)
	}

	if err := client.UnexposePort(ctx, "sbx_1", 5173); err != nil {
		t.Fatalf("UnexposePort: %v", err)
	}

	snap, err := client.CreateSnapshot(ctx, "sbx_1", "snap-1")
	if err != nil || snap.ID != "sbs_1" {
		t.Fatalf("CreateSnapshot: %+v err=%v", snap, err)
	}

	snaps, err := client.ListSnapshots(ctx)
	if err != nil || len(snaps) != 1 || snaps[0].ID != "sbs_1" {
		t.Fatalf("ListSnapshots: %+v err=%v", snaps, err)
	}

	if err := client.DeleteSnapshot(ctx, "sbs_1"); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}

	killed, err := client.Kill(ctx, "sbx_1")
	if err != nil || killed.Status != "stopped" {
		t.Fatalf("Kill: %+v err=%v", killed, err)
	}

	if err := client.Delete(ctx, "sbx_1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	for _, r := range seen {
		if r.auth != "Bearer "+token {
			t.Errorf("%s %s: missing bearer token", r.method, r.uri)
		}
	}
}

func TestSandboxClientValidationAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"code":"rate_limited","message":"slow down"}}`)
	}))
	defer srv.Close()

	ctx := context.Background()
	empty := NewSandboxClient("", "org_1", "tok")
	if _, err := empty.Templates(ctx); !errors.Is(err, ErrMissingEnv) {
		t.Fatalf("missing config err = %v, want ErrMissingEnv", err)
	}

	c := NewSandboxClient(srv.URL, "org_1", "btk_secret_never_leak")
	if _, err := c.Exec(ctx, "sbx_1", SandboxExecOptions{}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("empty exec err = %v, want ErrBadRequest", err)
	}
	if _, err := c.Exec(ctx, "sbx_1", SandboxExecOptions{Cmd: "ls", Argv: []string{"ls"}}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("both cmd & argv err = %v, want ErrBadRequest", err)
	}
	if _, err := c.ExposePort(ctx, "sbx_1", 70000, true); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("invalid port err = %v, want ErrBadRequest", err)
	}

	_, err := c.List(ctx, nil)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("429 err = %v, want ErrRateLimited", err)
	}
	var ce *Error
	if !errors.As(err, &ce) || ce.RetryAfter != 3*time.Second || strings.Contains(ce.Error(), "btk_secret_never_leak") {
		t.Fatalf("429 detail = %+v", ce)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSandboxClientTimeouts(t *testing.T) {
	c := NewSandboxClient("https://panel.example", "org_1", "tok")

	execCases := []struct {
		timeoutMS int
		want      time.Duration
	}{
		{0, 90 * time.Second},
		{5_000, 90 * time.Second},
		{60_000, 90 * time.Second},
		{300_000, 330 * time.Second},
		{600_000, 630 * time.Second},
		{900_000, 630 * time.Second},
	}
	for _, tc := range execCases {
		if got := c.execTimeout(tc.timeoutMS); got != tc.want {
			t.Errorf("execTimeout(%d) = %v, want %v", tc.timeoutMS, got, tc.want)
		}
	}
	if got := c.longOpTimeout(); got != 330*time.Second {
		t.Errorf("longOpTimeout() = %v, want 330s", got)
	}

	// Custom shorter default still scales up for long exec & long ops; larger custom default is preserved.
	shortClient := NewSandboxClient("https://panel.example", "org_1", "tok", WithSandboxTimeout(10*time.Second))
	if got := shortClient.execTimeout(120_000); got != 150*time.Second {
		t.Errorf("shortClient.execTimeout(120000) = %v, want 150s", got)
	}
	if got := shortClient.longOpTimeout(); got != 330*time.Second {
		t.Errorf("shortClient.longOpTimeout() = %v, want 330s", got)
	}
	longClient := NewSandboxClient("https://panel.example", "org_1", "tok", WithSandboxTimeout(500*time.Second))
	if got := longClient.longOpTimeout(); got != 500*time.Second {
		t.Errorf("longClient.longOpTimeout() = %v, want 500s", got)
	}

	// Verify actual request context deadlines via in-memory RoundTripper.
	var lastRemaining time.Duration
	var hadDeadline bool
	hc := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if dl, ok := r.Context().Deadline(); ok {
				hadDeadline = true
				lastRemaining = time.Until(dl)
			} else {
				hadDeadline = false
				lastRemaining = 0
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"sbx_1","status":"running","exit_code":0}`)),
			}, nil
		}),
	}
	rtClient := NewSandboxClient("https://panel.example", "org_1", "tok", WithSandboxHTTPClient(hc))
	ctx := context.Background()

	if _, err := rtClient.Create(ctx, SandboxCreateOptions{Template: "python"}); err != nil {
		t.Fatal(err)
	}
	if !hadDeadline || lastRemaining < 325*time.Second || lastRemaining > 331*time.Second {
		t.Fatalf("Create deadline remaining = %v, want ~330s", lastRemaining)
	}

	if _, err := rtClient.CreateSnapshot(ctx, "sbx_1", "cp1"); err != nil {
		t.Fatal(err)
	}
	if !hadDeadline || lastRemaining < 325*time.Second || lastRemaining > 331*time.Second {
		t.Fatalf("CreateSnapshot deadline remaining = %v, want ~330s", lastRemaining)
	}

	if _, err := rtClient.Exec(ctx, "sbx_1", SandboxExecOptions{Cmd: "sleep 500", TimeoutMS: 600_000}); err != nil {
		t.Fatal(err)
	}
	if !hadDeadline || lastRemaining < 625*time.Second || lastRemaining > 631*time.Second {
		t.Fatalf("Exec(600s) deadline remaining = %v, want ~630s", lastRemaining)
	}

	if _, err := rtClient.Get(ctx, "sbx_1"); err != nil {
		t.Fatal(err)
	}
	if !hadDeadline || lastRemaining < 85*time.Second || lastRemaining > 91*time.Second {
		t.Fatalf("Get deadline remaining = %v, want ~90s", lastRemaining)
	}

	// Shorter caller ctx deadline must always win.
	shortCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := rtClient.Exec(shortCtx, "sbx_1", SandboxExecOptions{Cmd: "sleep 500", TimeoutMS: 600_000}); err != nil {
		t.Fatal(err)
	}
	if !hadDeadline || lastRemaining > 3*time.Second {
		t.Fatalf("shorter caller ctx deadline was not respected: remaining = %v", lastRemaining)
	}
}

func TestSandboxClientKillReasonAndTrim(t *testing.T) {
	var lastPath string
	var lastBody string
	hc := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			lastPath = r.URL.Path
			b, _ := io.ReadAll(r.Body)
			lastBody = string(b)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"sbx_1","status":"stopped"}`)),
			}, nil
		}),
	}
	c := NewSandboxClient("https://panel.example", "org_1", "tok", WithSandboxHTTPClient(hc))
	ctx := context.Background()

	if _, err := c.Kill(ctx, "sbx_1"); err != nil {
		t.Fatal(err)
	}
	if lastPath != "/api/v1/orgs/org_1/sandboxes/sbx_1/kill" || lastBody != `{}` {
		t.Fatalf("Kill without reason: path=%q body=%s", lastPath, lastBody)
	}

	if _, err := c.Kill(ctx, "  sbx_1  ", "  runaway loop  "); err != nil {
		t.Fatal(err)
	}
	if lastPath != "/api/v1/orgs/org_1/sandboxes/sbx_1/kill" || lastBody != `{"reason":"runaway loop"}` {
		t.Fatalf("Kill with reason: path=%q body=%s", lastPath, lastBody)
	}

	if _, err := c.Kill(ctx, "sbx_1", "   "); err != nil {
		t.Fatal(err)
	}
	if lastBody != `{}` {
		t.Fatalf("Kill with blank reason: body=%s, want {}", lastBody)
	}

	if _, err := c.Kill(ctx, "   "); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("Kill with whitespace sandboxID err = %v, want ErrBadRequest", err)
	}
}
