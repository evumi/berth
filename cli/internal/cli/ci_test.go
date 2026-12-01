package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBerthTokenHeadlessAndCICommands(t *testing.T) {
	var gotAuth, gotMethod, gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotMethod = r.Method
		gotPath = r.URL.Path
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		gotBody = buf.String()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "DELETE" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	// Empty config dir (no saved credentials on disk), authenticated solely via BERTH_TOKEN.
	cfgDir := t.TempDir()
	t.Setenv("BERTH_PANEL", srv.URL)
	t.Setenv("BERTH_CONFIG_DIR", cfgDir)
	t.Setenv("BERTH_TOKEN", "bmt_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	cases := []struct {
		args       []string
		wantMethod string
		wantPath   string
		wantSubstr string
	}{
		{
			args:       []string{"org", "machine-tokens", "--org", "org_test"},
			wantMethod: "GET",
			wantPath:   "/api/v1/orgs/org_test/machine-tokens",
		},
		{
			args: []string{
				"org", "machine-token-create", "--org", "org_test",
				"--name", "gh-actions", "--role", "member",
				"--scopes", "services:read,deploy", "--expires-in-days", "30",
				"--project", "prj_test", "--allow-cidrs", "203.0.113.0/24",
			},
			wantMethod: "POST",
			wantPath:   "/api/v1/orgs/org_test/machine-tokens",
			wantSubstr: `"expires_in_days":30`,
		},
		{
			args:       []string{"org", "machine-token-revoke", "--org", "org_test", "--token", "mtk_123"},
			wantMethod: "DELETE",
			wantPath:   "/api/v1/orgs/org_test/machine-tokens/mtk_123",
		},
		{
			args:       []string{"service", "deploy-hooks", "--org", "org_test", "--service", "svc_1"},
			wantMethod: "GET",
			wantPath:   "/api/v1/orgs/org_test/services/svc_1/deploy-hooks",
		},
		{
			args: []string{
				"service", "deploy-hook-create", "--org", "org_test", "--service", "svc_1",
				"--name", "ci-hook", "--mode", "rebuild", "--allow-ref-override",
			},
			wantMethod: "POST",
			wantPath:   "/api/v1/orgs/org_test/services/svc_1/deploy-hooks",
			wantSubstr: `"allow_ref_override":true`,
		},
		{
			args:       []string{"service", "deploy-hook-delete", "--org", "org_test", "--service", "svc_1", "--hook", "dhk_123"},
			wantMethod: "DELETE",
			wantPath:   "/api/v1/orgs/org_test/services/svc_1/deploy-hooks/dhk_123",
		},
	}

	for _, tc := range cases {
		var out, errOut bytes.Buffer
		if err := Run(context.Background(), tc.args, &out, &errOut, "test"); err != nil {
			t.Fatalf("%v: %v (stderr: %s)", tc.args, err, errOut.String())
		}
		if gotAuth != "Bearer bmt_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
			t.Fatalf("%v: auth header = %q", tc.args, gotAuth)
		}
		if gotMethod != tc.wantMethod || gotPath != tc.wantPath {
			t.Fatalf("%v: got %s %s, want %s %s", tc.args, gotMethod, gotPath, tc.wantMethod, tc.wantPath)
		}
		if tc.wantSubstr != "" && !strings.Contains(gotBody, tc.wantSubstr) {
			// Normalize whitespace for JSON comparison.
			var m map[string]any
			_ = json.Unmarshal([]byte(gotBody), &m)
			compact, _ := json.Marshal(m)
			if !strings.Contains(string(compact), tc.wantSubstr) {
				t.Fatalf("%v: body %s missing %s", tc.args, compact, tc.wantSubstr)
			}
		}
	}
}
