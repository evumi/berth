package cli

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandsUseSavedPanel(t *testing.T) {
	t.Setenv("BERTH_PANEL", "")
	var gotPath string
	server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.Header.Get("Authorization") != "Bearer access-secret" {
			t.Error("missing saved access token")
		}
		io.WriteString(w, `[]`)
	})
	s := store{dir: t.TempDir()}
	seed(t, s, server.URL, false)
	t.Setenv("BERTH_CONFIG_DIR", s.dir)
	for _, tc := range []struct {
		args []string
		path string
	}{
		{[]string{"whoami"}, "/api/v1/me"},
		{[]string{"deployment", "list", "--org", "org_test", "--service", "svc_test"}, "/api/v1/orgs/org_test/services/svc_test/deployments"},
		{[]string{"api", "--path", "/me"}, "/api/v1/me"},
	} {
		if err := Run(context.Background(), tc.args, io.Discard, io.Discard, "test"); err != nil {
			t.Fatal(err)
		}
		if gotPath != tc.path {
			t.Fatalf("path = %q, want %q", gotPath, tc.path)
		}
	}
	if err := Run(context.Background(), []string{"logout", "--local"}, io.Discard, io.Discard, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.path(server.URL)); !os.IsNotExist(err) {
		t.Fatal("saved credentials were not removed")
	}
	if _, err := s.savedPanel(); err == nil || !strings.Contains(err.Error(), "no saved panel") {
		t.Fatalf("logout left saved credentials: %v", err)
	}
	if panel, err := s.defaultPanel(context.Background()); err != nil || panel != server.URL {
		t.Fatalf("logout changed default: %q, %v", panel, err)
	}
}

func TestPanelSelectionPrecedence(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "environment", true: "flag"}[explicit], func(t *testing.T) {
			called := false
			server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
				called = true
				io.WriteString(w, `{}`)
			})
			s := store{dir: t.TempDir()}
			seed(t, s, server.URL, false)
			seed(t, s, "https://other.example", false)
			if err := s.savePanel("https://saved.example"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BERTH_CONFIG_DIR", filepath.Join(t.TempDir(), "unused"))
			t.Setenv("BERTH_PANEL", server.URL)
			args := []string{"whoami", "--config-dir", s.dir}
			if explicit {
				t.Setenv("BERTH_PANEL", "https://other.example")
				args = append(args, "--panel", server.URL)
			}
			if err := Run(context.Background(), args, io.Discard, io.Discard, "test"); err != nil {
				t.Fatal(err)
			}
			if !called {
				t.Fatal("selected panel was not called")
			}
			if panel, err := s.configuredPanel(); err != nil || panel != "https://saved.example" {
				t.Fatalf("override changed saved default: %q, %v", panel, err)
			}
		})
	}
}

func TestSavedPanelFailures(t *testing.T) {
	t.Setenv("BERTH_PANEL", "")
	for _, name := range []string{"missing", "empty", "multiple", "corrupt", "mismatched"} {
		t.Run(name, func(t *testing.T) {
			s := store{dir: t.TempDir()}
			if err := os.Chmod(s.dir, 0700); err != nil {
				t.Fatal(err)
			}
			want := "no saved panel"
			switch name {
			case "missing":
				s.dir = filepath.Join(s.dir, "missing")
			case "empty":
				for _, name := range []string{"settings.json", ".credentials-temp", strings.Repeat("a", 64) + ".json.lock"} {
					if err := os.WriteFile(filepath.Join(s.dir, name), []byte("ignored"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			case "multiple":
				seed(t, s, "https://one.example", false)
				seed(t, s, "https://two.example", false)
				want = "multiple saved panels"
			case "corrupt":
				if err := os.WriteFile(s.path("https://one.example"), []byte("secret-invalid-json"), 0600); err != nil {
					t.Fatal(err)
				}
				want = "cannot read saved panel"
			case "mismatched":
				seed(t, s, "https://one.example", false)
				if err := os.Rename(s.path("https://one.example"), s.path("https://two.example")); err != nil {
					t.Fatal(err)
				}
				want = "invalid saved panel"
			}
			err := Run(context.Background(), []string{"whoami", "--config-dir", s.dir}, io.Discard, io.Discard, "test")
			if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("error = %v, want %q without secrets", err, want)
			}
		})
	}
}
