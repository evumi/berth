package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func runPanelCLI(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := Run(context.Background(), args, &out, io.Discard, "test"); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestPanelMigrationAndPersistentSwitch(t *testing.T) {
	t.Setenv("BERTH_PANEL", "")
	s := store{dir: t.TempDir()}
	t.Setenv("BERTH_CONFIG_DIR", s.dir)
	calls := [2]int{}
	panels := make([]string, 2)
	for i := range panels {
		server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
			calls[i]++
			io.WriteString(w, `{}`)
		})
		panels[i] = server.URL
	}
	seed(t, s, panels[0], false)
	runPanelCLI(t, "whoami")
	data, err := os.ReadFile(filepath.Join(s.dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg localConfig
	if json.Unmarshal(data, &cfg) != nil || cfg.CurrentPanel != panels[0] || bytes.Contains(data, []byte("secret")) {
		t.Fatalf("invalid migrated config: %s", data)
	}
	info, err := os.Stat(filepath.Join(s.dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("config permissions = %v", info.Mode())
	}
	seed(t, s, panels[1], false)
	runPanelCLI(t, "whoami")
	if calls != [2]int{2, 0} {
		t.Fatalf("adding another login changed default: %v", calls)
	}
	runPanelCLI(t, "panel", "use", panels[1]+"/", "--config-dir", s.dir)
	if got := strings.TrimSpace(runPanelCLI(t, "panel", "current")); got != panels[1] {
		t.Fatalf("current = %q", got)
	}
	runPanelCLI(t, "whoami")
	if calls != [2]int{2, 1} {
		t.Fatalf("switch did not persist: %v", calls)
	}
	var listed []struct {
		Panel    string `json:"panel"`
		Current  bool   `json:"current"`
		SignedIn bool   `json:"signed_in"`
	}
	if err := json.Unmarshal([]byte(runPanelCLI(t, "panel", "list")), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 {
		t.Fatalf("panels = %v", listed)
	}
	for _, p := range listed {
		if !p.SignedIn || p.Current != (p.Panel == panels[1]) {
			t.Fatalf("incorrect panel status: %+v", p)
		}
	}
	runPanelCLI(t, "logout", "--local")
	if err := Run(context.Background(), []string{"whoami"}, io.Discard, io.Discard, "test"); err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Fatalf("signed-out default fell back to another login: %v", err)
	}
	if got := strings.TrimSpace(runPanelCLI(t, "panel", "current")); got != panels[1] {
		t.Fatalf("logout changed current panel: %q", got)
	}
	runPanelCLI(t, "panel", "use", "--config-dir", s.dir, panels[0])
	runPanelCLI(t, "whoami")
	if calls != [2]int{3, 1} {
		t.Fatalf("switch back failed: %v", calls)
	}
}

func TestPanelSelectionRecoveryAndEnvironmentWarning(t *testing.T) {
	s := store{dir: t.TempDir()}
	t.Setenv("BERTH_CONFIG_DIR", s.dir)
	t.Setenv("BERTH_PANEL", "https://override.example")
	seed(t, s, "https://one.example", false)
	seed(t, s, "https://two.example", false)
	if err := os.WriteFile(filepath.Join(s.dir, "config.json"), []byte("private-corrupt-content"), 0600); err != nil {
		t.Fatal(err)
	}
	err := Run(context.Background(), []string{"panel", "current"}, io.Discard, io.Discard, "test")
	if err == nil || !strings.Contains(err.Error(), "invalid local config") || strings.Contains(err.Error(), "private-corrupt") {
		t.Fatalf("corrupt config: %v", err)
	}
	var warning bytes.Buffer
	if err := Run(context.Background(), []string{"panel", "use", "https://two.example"}, io.Discard, &warning, "test"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warning.String(), "BERTH_PANEL") {
		t.Fatal("missing environment override warning")
	}
	if got := strings.TrimSpace(runPanelCLI(t, "panel", "current")); got != "https://two.example" {
		t.Fatalf("current obeyed environment instead of saved selection: %q", got)
	}
	err = Run(context.Background(), []string{"panel", "use", "https://unknown.example"}, io.Discard, io.Discard, "test")
	if err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Fatalf("selected unsaved panel: %v", err)
	}
	if panel, _ := s.configuredPanel(); panel != "https://two.example" {
		t.Fatal("failed selection changed default")
	}
}

func TestLoginPreservesDefault(t *testing.T) {
	for _, existing := range []string{"none", "legacy-single", "legacy-multiple", "configured"} {
		t.Run(existing, func(t *testing.T) {
			t.Setenv("BERTH_PANEL", "")
			s := store{dir: filepath.Join(t.TempDir(), "config")}
			t.Setenv("BERTH_CONFIG_DIR", s.dir)
			if existing != "none" {
				if err := os.Mkdir(s.dir, 0700); err != nil {
					t.Fatal(err)
				}
				seed(t, s, "https://existing.example", false)
			}
			if existing == "legacy-multiple" {
				seed(t, s, "https://another.example", false)
			}
			if existing == "configured" {
				if err := s.savePanel("https://existing.example"); err != nil {
					t.Fatal(err)
				}
			}
			server := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/oauth/device_authorization":
					json.NewEncoder(w).Encode(map[string]any{"device_code": "test-device", "user_code": "TEST", "verification_uri": "http://" + r.Host + "/verify", "expires_in": 60, "interval": 1})
				case "/oauth/token":
					io.WriteString(w, `{"access_token":"access-secret","refresh_token":"refresh-secret","token_type":"Bearer","expires_in":3600}`)
				default:
					http.NotFound(w, r)
				}
			})
			runPanelCLI(t, "login", "--device", "--panel", server.URL)
			want := "https://existing.example"
			if existing == "none" {
				want = server.URL
			} else if existing == "legacy-multiple" {
				want = ""
			}
			if panel, err := s.configuredPanel(); err != nil || panel != want {
				t.Fatalf("default = %q, want %q, err = %v", panel, want, err)
			}
			if _, err := s.read(server.URL); err != nil {
				t.Fatal("new login not saved:", err)
			}
		})
	}
}

func TestLegacyMultiplePanelsChooseOnce(t *testing.T) {
	s := store{dir: t.TempDir()}
	t.Setenv("BERTH_CONFIG_DIR", s.dir)
	t.Setenv("BERTH_PANEL", "")
	seed(t, s, "https://one.example", false)
	seed(t, s, "https://two.example", false)
	listed := runPanelCLI(t, "panel", "list")
	if strings.Contains(listed, `"current": true`) || !strings.Contains(listed, "https://two.example") {
		t.Fatalf("legacy list selected a default: %s", listed)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "config.json")); !os.IsNotExist(err) {
		t.Fatal("ambiguous legacy logins created a default")
	}
	runPanelCLI(t, "panel", "use", "https://two.example")
	if got := strings.TrimSpace(runPanelCLI(t, "panel", "current")); got != "https://two.example" {
		t.Fatalf("selection not persisted: %q", got)
	}
	other := store{dir: t.TempDir()}
	seed(t, other, "https://isolated.example", false)
	if got := strings.TrimSpace(runPanelCLI(t, "panel", "current", "--config-dir", other.dir)); got != "https://isolated.example" {
		t.Fatalf("configuration directories shared defaults: %q", got)
	}
}

func TestConcurrentMigrationAndSelection(t *testing.T) {
	s := store{dir: t.TempDir()}
	seed(t, s, "https://one.example", false)
	t.Setenv("BERTH_CONFIG_DIR", s.dir)
	t.Setenv("BERTH_PANEL", "")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			var err error
			if i%2 == 0 {
				_, err = s.defaultPanel(context.Background())
			} else {
				err = panelCommand(context.Background(), []string{"use", "https://one.example"}, io.Discard, io.Discard)
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if panel, err := s.configuredPanel(); err != nil || panel != "https://one.example" {
		t.Fatalf("concurrent config writes: %q, %v", panel, err)
	}
}
