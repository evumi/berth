package databases

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runReseedPart runs a member script's data-directory steps on the host with its data
// directory moved to dir: the script up to cut, with every dataPath replaced.
func runReseedPart(t *testing.T, script, dataPath, dir, cut string, env map[string]string) string {
	t.Helper()
	i := strings.Index(script, cut)
	if i < 0 {
		t.Fatalf("script has no %q", cut)
	}
	s := strings.ReplaceAll(script[:i], dataPath, dir)
	// MySQL's token watcher runs on in the background; it must not outlive the test.
	s = strings.ReplaceAll(s, "do sleep 1; done", `do [ -d "`+dir+`" ] || exit 0; sleep 0.05; done`)
	cmd := exec.Command("sh", "-c", s)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 200 * time.Millisecond // the watcher keeps the pipe open
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("%v:\n%s", err, out.String())
	}
	return out.String()
}

// BERTH_RESEED wipes a replica once per container: a Docker restart of the same container (same
// token) keeps the data, which may be a primary's by then.
func TestReseedIsOneShot(t *testing.T) {
	scripts := []struct {
		name, script, data, cut string
		initialized             string // a file the image creates, so MySQL's token watcher ends
	}{
		{"mysql", mysqlMemberScript, "/var/lib/mysql", "ro=ON", "mysql"},
		{"redis", redisMemberScript, "/data", "printf 'appendonly", ""},
		{"valkey", valkeyMemberScript, "/data", "printf 'appendonly", ""},
		{"mongodb", mongoMemberScript, "/data/db", "umask 077\nprintf", ""},
	}
	for _, sc := range scripts {
		t.Run(sc.name, func(t *testing.T) {
			dir := t.TempDir()
			live := filepath.Join(dir, "live-data")
			if err := os.WriteFile(live, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if sc.initialized != "" {
				if err := os.Mkdir(filepath.Join(dir, sc.initialized), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			env := map[string]string{"BERTH_ROLE": "replica", "BERTH_RESEED": "1", "BERTH_START_TOKEN": "tok-1"}
			// The panel's start: wipes, records the token.
			out := runReseedPart(t, sc.script, sc.data, dir, sc.cut, env)
			if _, err := os.Stat(live); !os.IsNotExist(err) || !strings.Contains(out, "discarding this replica's data") {
				t.Fatalf("first start did not reseed:\n%s", out)
			}
			if sc.initialized != "" { // the image initializes the empty directory; the watcher records the token
				if err := os.Mkdir(filepath.Join(dir, sc.initialized), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			waitToken(t, filepath.Join(dir, "berth-start-token"), "tok-1")
			// Data written since (it may have been promoted); Docker restarts the same container.
			if err := os.WriteFile(live, []byte("y"), 0o600); err != nil {
				t.Fatal(err)
			}
			out = runReseedPart(t, sc.script, sc.data, dir, sc.cut, env)
			if _, err := os.Stat(live); err != nil || !strings.Contains(out, "keeping the data") {
				t.Fatalf("a restart wiped the data:\n%s", out)
			}
			// A new start the panel asks for (a new container) reseeds again.
			env["BERTH_START_TOKEN"] = "tok-2"
			runReseedPart(t, sc.script, sc.data, dir, sc.cut, env)
			if _, err := os.Stat(live); !os.IsNotExist(err) {
				t.Fatal("a new start did not reseed")
			}
			// A primary never wipes, whatever the environment says.
			if err := os.WriteFile(live, []byte("z"), 0o600); err != nil {
				t.Fatal(err)
			}
			runReseedPart(t, sc.script, sc.data, dir, sc.cut, map[string]string{"BERTH_ROLE": "primary", "BERTH_RESEED": "1", "BERTH_START_TOKEN": "tok-3"})
			if _, err := os.Stat(live); err != nil {
				t.Fatal("a primary wiped its data")
			}
		})
	}
}

func waitToken(t *testing.T, file, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, _ := os.ReadFile(file)
		if strings.TrimSpace(string(b)) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("token %q, want %q", b, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
