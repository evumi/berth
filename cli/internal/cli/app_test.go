package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestCommands(t *testing.T) {
	var method, path string
	var payload map[string]string
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&payload)
		}
		io.WriteString(w, `{"items":[]}`)
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	cases := []struct {
		args         []string
		method, path string
	}{
		{[]string{"whoami"}, "GET", "/api/v1/me"},
		{[]string{"projects", "--org", "org_test"}, "GET", "/api/v1/orgs/org_test/projects"},
		{[]string{"services", "--org", "org_test", "--project", "prj_test"}, "GET", "/api/v1/orgs/org_test/projects/prj_test/services"},
		{[]string{"environments", "--org", "org_test", "--project", "prj_test"}, "GET", "/api/v1/orgs/org_test/projects/prj_test/environments"},
		{[]string{"deploy", "--org", "org_test", "--service", "svc_test", "--env", "env_test", "--mode", "redeploy"}, "POST", "/api/v1/orgs/org_test/services/svc_test/deployments"},
	}
	for _, c := range cases {
		var out, stderr bytes.Buffer
		args := append(c.args, "--panel", server.URL, "--config-dir", s.dir)
		if err := Run(context.Background(), args, &out, &stderr, "test"); err != nil {
			t.Fatal(err)
		}
		if method != c.method || path != c.path {
			t.Errorf("%v: %s %s", c.args, method, path)
		}
		if !json.Valid(out.Bytes()) {
			t.Error("output is not JSON")
		}
		if c.args[0] == "deploy" && (payload["mode"] != "redeploy" || payload["environment_id"] != "env_test") {
			t.Errorf("payload %v", payload)
		}
	}
	for _, args := range [][]string{{"services", "--org", "org_test"}, {"deploy", "--org", "org_test", "--service", "svc_test"}, {"projects", "--org", "../other"}} {
		args = append(args, "--panel", server.URL, "--config-dir", s.dir)
		if err := Run(context.Background(), args, io.Discard, io.Discard, "test"); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

// Child processes must reload the rotated token after acquiring the OS lock.
func TestRefreshAcrossProcesses(t *testing.T) {
	if os.Getenv("BERTH_TEST_REFRESH_CHILD") == "1" {
		_, err := accessToken(context.Background(), store{dir: os.Getenv("BERTH_TEST_DIR")}, os.Getenv("BERTH_TEST_PANEL"), transport())
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	var refreshes int
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		refreshes++
		io.WriteString(w, `{"access_token":"process-access","refresh_token":"process-refresh","token_type":"Bearer","expires_in":3600}`)
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, true)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var cmds []*exec.Cmd
	var outputs []*bytes.Buffer
	for range 3 {
		cmd := exec.Command(exe, "-test.run=^TestRefreshAcrossProcesses$")
		cmd.Env = append(os.Environ(), "BERTH_TEST_REFRESH_CHILD=1", "BERTH_TEST_DIR="+s.dir, "BERTH_TEST_PANEL="+server.URL)
		output := new(bytes.Buffer)
		cmd.Stdout = output
		cmd.Stderr = output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
		outputs = append(outputs, output)
	}
	for i, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("child: %v %s", err, outputs[i])
		}
	}
	if refreshes != 1 {
		t.Fatalf("rotations=%d", refreshes)
	}
}

func TestLockCancellationAndPanelIsolation(t *testing.T) {
	s := store{dir: t.TempDir()}
	seed(t, s, "https://a.example", false)
	if _, err := s.read("https://b.example"); err == nil {
		t.Fatal("credentials crossed panels")
	}
	unlock, err := s.lock(context.Background(), "https://a.example")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := s.lock(ctx, "https://a.example"); err == nil {
		t.Fatal("lock did not cancel")
	}
}

func TestHelpAndVersion(t *testing.T) {
	for _, cmd := range []string{"help", "version"} {
		var out bytes.Buffer
		if err := Run(context.Background(), []string{cmd}, &out, io.Discard, "v1.2.3"); err != nil {
			t.Fatal(err)
		}
		if cmd == "version" && !strings.Contains(out.String(), "v1.2.3") {
			t.Fatal("missing version")
		}
	}
}

func TestLocalLogoutRepairsCorruptCredentials(t *testing.T) {
	s := store{dir: t.TempDir()}
	if err := os.Chmod(s.dir, 0700); err != nil {
		t.Fatal(err)
	}
	const panel = "https://panel.example"
	if err := os.WriteFile(s.path(panel), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Run(context.Background(), []string{"logout", "--local", "--panel", panel, "--config-dir", s.dir}, &out, io.Discard, "dev"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.path(panel)); !os.IsNotExist(err) {
		t.Fatal("corrupt credentials retained")
	}
	if !strings.Contains(out.String(), "not revoked") {
		t.Fatal("missing revocation disclosure")
	}
}

func TestDeployCommitSHA(t *testing.T) {
	for _, ref := range []string{"abcdef0", strings.Repeat("a", 40), "main", "v1.0.0", "ABCDEF0", "abcdef", strings.Repeat("a", 41)} {
		t.Run(ref, func(t *testing.T) {
			valid := ref == "abcdef0" || ref == strings.Repeat("a", 40)
			called := false
			server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
				called = true
				var payload map[string]string
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
				}
				if payload["ref"] != ref {
					t.Errorf("ref = %q", payload["ref"])
				}
				io.WriteString(w, `{}`)
			})
			s := store{dir: t.TempDir()}
			seed(t, s, server.URL, false)
			err := Run(context.Background(), []string{"deploy", "--org", "org_test", "--service", "svc_test", "--env", "env_test", "--ref", ref, "--panel", server.URL, "--config-dir", s.dir}, io.Discard, io.Discard, "test")
			if valid && err != nil {
				t.Fatal(err)
			}
			if !valid && (err == nil || !strings.Contains(err.Error(), "commit SHA")) {
				t.Fatalf("validation: %v", err)
			}
			if called != valid {
				t.Fatalf("API called = %v", called)
			}
		})
	}
}

func TestStructuredAPIErrors(t *testing.T) {
	cases := []struct {
		name, contentType, body, want string
		status                        int
	}{
		{"validation", "application/json", `{"error":{"code":"invalid","message":"ref must be a commit SHA","field":"ref"}}`, "field: ref", 422},
		{"scope", "application/json; charset=utf-8", `{"error":{"code":"forbidden","message":"missing scope","required_scope":"deploy"}}`, "run berth login --scopes deploy and tick it on the sign-in page", 403},
		{"conflict", "application/json", `{"error":{"code":"conflict","message":"environment must be resumed before deploying"}}`, "environment must be resumed", 409},
		{"proxy", "text/html", `<html>access-secret</html>`, "API returned HTTP 502", 502},
		{"unknown", "application/json", `{"error":{"code":"proxy_error","message":"access-secret"}}`, "API returned HTTP 502", 502},
		{"malformed", "application/json", `{"error":`, "API returned HTTP 502", 502},
		{"reflected-token", "application/json", `{"error":{"code":"invalid","message":"access-secret"}}`, "[redacted]", 422},
		{"terminal-escape", "application/json", `{"error":{"code":"invalid","message":"bad\u001b[2J"}}`, `\x1b`, 422},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", c.contentType)
				w.WriteHeader(c.status)
				io.WriteString(w, c.body)
			})
			s := store{dir: t.TempDir()}
			seed(t, s, server.URL, false)
			err := request(context.Background(), s, server.URL, transport(), "GET", "/me", nil, io.Discard)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want %q", err, c.want)
			}
			if strings.Contains(err.Error(), "access-secret") || strings.ContainsRune(err.Error(), '\x1b') {
				t.Fatalf("unsafe error: %v", err)
			}
		})
	}
}
