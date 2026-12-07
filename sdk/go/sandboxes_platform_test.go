package config

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func jsonResp(status int, body any) *http.Response {
	b, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(b)),
	}
}

func TestSandboxPlatformSDKFlow(t *testing.T) {
	var paths []string
	var pauseBody, resumeBody string
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pause"):
			b, _ := io.ReadAll(r.Body)
			pauseBody = string(b)
			return jsonResp(200, Sandbox{ID: "sbx_1", Status: "paused", CheckpointState: "local"}), nil
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resume"):
			b, _ := io.ReadAll(r.Body)
			resumeBody = string(b)
			return jsonResp(200, SandboxResumeResult{Sandbox: &Sandbox{ID: "sbx_1", Status: "running"}, RestoredMode: "memory"}), nil
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/tokens"):
			return jsonResp(201, SandboxTokenIssueResult{
				Token:       "bst_v1.tok",
				JTI:         "sbt_1",
				DataURL:     "https://sbx.example.com/v1/n/nod_1/sandboxes/sbx_1",
				FallbackURL: "/api/v1/orgs/org_1/sandboxes/sbx_1",
			}), nil
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/processes"):
			return jsonResp(201, SandboxProcess{ID: "proc_1", Status: "running", Tag: "dev"}), nil
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/code/run"):
			return jsonResp(200, SandboxCodeRunResult{ContextID: "ctx_1", Stdout: "42\n", ExecutionCount: 1}), nil
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/usage"):
			return jsonResp(200, map[string]any{"items": []SandboxUsageBucket{{ExternalUserID: "u1", VCPUSeconds: 120}}}), nil
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/files/stream"):
			b, _ := io.ReadAll(r.Body)
			return jsonResp(200, SandboxFileWriteResult{Path: r.URL.Query().Get("path"), Size: int64(len(b))}), nil
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/files/stream"):
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"application/gzip"}},
				Body:       io.NopCloser(bytes.NewReader([]byte{0x1f, 0x8b, 0x08})),
			}, nil
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/files/watch"):
			if r.URL.Query().Get("path") == "/home/user/err" {
				sse := "event: error\ndata: {\"code\":\"unavailable\",\"message\":\"watcher failed\"}\n\n"
				return &http.Response{
					StatusCode: 200,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			}
			sse := "event: change\ndata: {\"type\":\"modify\",\"path\":\"/home/user/app.py\"}\n\n"
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}, nil
		default:
			return jsonResp(200, map[string]any{"ok": true}), nil
		}
	})}

	cli := NewSandboxClient("https://panel.example.com", "org_1", "bmt_tok", WithSandboxHTTPClient(hc), WithSandboxProject("prj_1"))
	ctx := context.Background()

	paused, err := cli.Pause(ctx, "sbx_1", SandboxPauseOptions{Archive: true})
	if err != nil || paused.Status != "paused" {
		t.Fatalf("Pause: %+v err=%v", paused, err)
	}
	if !strings.Contains(pauseBody, `"archive_to_s3":true`) {
		t.Fatalf("Pause body = %q, want archive_to_s3:true (C4)", pauseBody)
	}
	resumed, err := cli.Resume(ctx, "sbx_1", SandboxResumeOptions{AllowColdFallback: true})
	if err != nil || resumed.RestoredMode != "memory" {
		t.Fatalf("Resume: %+v err=%v", resumed, err)
	}
	if !strings.Contains(resumeBody, `"fallback":"cold_start"`) {
		t.Fatalf("Resume body = %q, want fallback:cold_start (C5)", resumeBody)
	}
	tok, err := cli.IssueToken(ctx, "sbx_1", SandboxTokenIssueOptions{Capabilities: []string{"files:write", "watch"}})
	if err != nil || tok.Token != "bst_v1.tok" {
		t.Fatalf("IssueToken: %+v err=%v", tok, err)
	}
	proc, err := cli.StartProcess(ctx, "sbx_1", SandboxProcessStartOptions{Cmd: "sleep 10", Tag: "dev"})
	if err != nil || proc.ID != "proc_1" {
		t.Fatalf("StartProcess: %+v err=%v", proc, err)
	}
	cr, err := cli.RunCode(ctx, "sbx_1", SandboxCodeRunOptions{Code: "print(42)"})
	if err != nil || cr.Stdout != "42\n" {
		t.Fatalf("RunCode: %+v err=%v", cr, err)
	}
	usage, err := cli.QueryUsage(ctx, SandboxUsageQuery{Granularity: "day", GroupBy: "external_user"})
	if err != nil || len(usage) != 1 || usage[0].ExternalUserID != "u1" {
		t.Fatalf("QueryUsage: %+v err=%v", usage, err)
	}

	// Project-scoped client rejects org-only methods cleanly (C11) and empty IDs (C19).
	if _, err := cli.ListCustomTemplates(ctx); err == nil {
		t.Fatal("expected project-scoped ListCustomTemplates to fail")
	}
	if _, err := cli.GetProcess(ctx, "sbx_1", ""); err == nil {
		t.Fatal("expected empty procID to fail")
	}

	// Verify project-scoped URL routing was used.
	if !strings.Contains(paths[0], "/orgs/org_1/projects/prj_1/sandboxes/sbx_1/pause") {
		t.Fatalf("expected project-scoped path, got %q", paths[0])
	}

	// Direct worker data plane with bst_v1 token: streaming upload (format=tar.gz, C12) + download + SSE watch & error (C14).
	dc := NewSandboxDataClient("https://panel.example.com", tok, hc)
	if dc.BaseURL() != tok.DataURL {
		t.Fatalf("expected direct data URL %q, got %q", tok.DataURL, dc.BaseURL())
	}
	wr, err := dc.UploadFileStream(ctx, "/home/user/big.bin", strings.NewReader("hello-stream"), "0644", true)
	if err != nil || wr.Size != 12 {
		t.Fatalf("UploadFileStream: %+v err=%v", wr, err)
	}
	if !strings.Contains(paths[len(paths)-1], "format=tar.gz") {
		t.Fatalf("expected format=tar.gz query param, got %q", paths[len(paths)-1])
	}
	var dlBuf bytes.Buffer
	if n, err := dc.DownloadFileStream(ctx, "/home/user", true, &dlBuf); err != nil || n != 3 || !strings.Contains(paths[len(paths)-1], "format=tar.gz") {
		t.Fatalf("DownloadFileStream: n=%d err=%v path=%q", n, err, paths[len(paths)-1])
	}
	var watched []SandboxWatchEvent
	if err := dc.WatchFiles(ctx, "/home/user", 100, func(ev SandboxWatchEvent) bool {
		watched = append(watched, ev)
		return true
	}); err != nil || len(watched) != 1 || watched[0].Path != "/home/user/app.py" {
		t.Fatalf("WatchFiles: watched=%+v err=%v", watched, err)
	}
	if err := dc.WatchFiles(ctx, "/home/user/err", 100, func(SandboxWatchEvent) bool { return true }); err == nil || !strings.Contains(err.Error(), "watcher failed") {
		t.Fatalf("WatchFiles SSE error event = %v, want watcher failed", err)
	}
	if err := dc.WatchFiles(ctx, "/home/user", 100, nil); err == nil {
		t.Fatal("expected nil onEvent callback to fail")
	}
}
