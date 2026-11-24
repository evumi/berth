package databases

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// runPostgresMemberScript runs the member script's data-directory steps on the host against a
// temporary PGDATA: the image's entrypoint is replaced by "echo started", pg_basebackup by a
// copy that writes a fresh PG_VERSION, and ownership changes are skipped.
func runPostgresMemberScript(t *testing.T, pgdata string, env map[string]string) (string, error) {
	t.Helper()
	bin := t.TempDir()
	stub := "#!/bin/sh\nfor a; do case $prev in -D) d=$a;; esac; prev=$a; done\nprintf '17\\n' > \"$d/PG_VERSION\"; : > \"$d/pg_hba.conf\"; echo basebackup >> \"$d/copied\"\n"
	if err := os.WriteFile(filepath.Join(bin, "pg_basebackup"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" { // BSD sed needs a suffix argument after -i
		sed := "#!/bin/sh\nif [ \"$1\" = -i ]; then shift; exec /usr/bin/sed -i '' \"$@\"; fi\nexec /usr/bin/sed \"$@\"\n"
		if err := os.WriteFile(filepath.Join(bin, "sed"), []byte(sed), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := postgresMemberScript
	script = strings.Replace(script, "mkdir -p /docker-entrypoint-initdb.d\n", "", 1)
	script = strings.Replace(script, "> /docker-entrypoint-initdb.d/00-berth-replication.sh", "> /dev/null", 1)
	script = strings.ReplaceAll(script, "chown -R postgres:postgres \"$PGDATA\"", "true")
	script = script[:strings.Index(script, "exec docker-entrypoint.sh")] + "echo started\nprintf 'args:%s\\n' \"$*\"\n"
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin:/usr/sbin:/sbin", "PGDATA=" + pgdata, "POSTGRES_PASSWORD=pw", "POSTGRES_USER=app",
		"BERTH_MEMBER=1", "BERTH_PRIMARY_HOST=pg--m0"}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func dataDir(t *testing.T, files map[string]string) string {
	t.Helper()
	d := t.TempDir()
	for name, body := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(d, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func exists(dir, name string) bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }

func TestPostgresMemberScriptGuardsAPromotedPrimary(t *testing.T) {
	primary := map[string]string{"PG_VERSION": "17\n", "pg_hba.conf": "", "base": "live data", "berth-start-token": "tok-old\n"}
	tests := []struct {
		name      string
		files     map[string]string
		env       map[string]string
		wantErr   bool
		wantData  bool // the live data file is still there
		wantCopy  bool // the primary was copied
		wantSince bool // standby.signal exists afterwards
	}{
		// Docker restarted the promoted member's container: same token, env still says replica.
		{name: "restart of a promoted member", files: primary, env: map[string]string{"BERTH_ROLE": "replica", "BERTH_START_TOKEN": "tok-old"}, wantErr: true, wantData: true},
		{name: "restart with reseed", files: primary, env: map[string]string{"BERTH_ROLE": "replica", "BERTH_RESEED": "1", "BERTH_START_TOKEN": "tok-old"}, wantErr: true, wantData: true},
		{name: "no token at all", files: primary, env: map[string]string{"BERTH_ROLE": "replica", "BERTH_RESEED": "1"}, wantErr: true, wantData: true},
		// The panel demotes a former primary: a new container, a new token.
		{name: "panel demotes the old primary", files: primary, env: map[string]string{"BERTH_ROLE": "replica", "BERTH_START_TOKEN": "tok-new"}, wantData: true, wantSince: true},
		{name: "panel reseeds the old primary", files: primary, env: map[string]string{"BERTH_ROLE": "replica", "BERTH_RESEED": "1", "BERTH_START_TOKEN": "tok-new"}, wantCopy: true, wantSince: true},
		// Reseed is one-shot: a restart of the reseeded replica keeps the copy it made.
		{name: "restart of a reseeded replica", files: map[string]string{"PG_VERSION": "17\n", "standby.signal": "", "pg_hba.conf": "", "base": "live data", "berth-start-token": "tok-r\n"},
			env: map[string]string{"BERTH_ROLE": "replica", "BERTH_RESEED": "1", "BERTH_START_TOKEN": "tok-r"}, wantData: true, wantSince: true},
		// mark_promoted: the panel promoted the member in place and recorded this container's token.
		{name: "restart of a member promoted in place", files: map[string]string{"PG_VERSION": "17\n", "pg_hba.conf": "", "base": "live data", "berth-start-token": "tok-old\n", "berth-promoted": "tok-old\n"},
			env: map[string]string{"BERTH_ROLE": "replica", "BERTH_START_TOKEN": "tok-old"}, wantData: true},
		{name: "a mark of another container is ignored", files: map[string]string{"PG_VERSION": "17\n", "pg_hba.conf": "", "base": "live data", "berth-start-token": "tok-old\n", "berth-promoted": "tok-other\n"},
			env: map[string]string{"BERTH_ROLE": "replica", "BERTH_START_TOKEN": "tok-old"}, wantErr: true, wantData: true},
		{name: "the mark is not a reseed", files: map[string]string{"PG_VERSION": "17\n", "pg_hba.conf": "", "base": "live data", "berth-start-token": "tok-new2\n", "berth-promoted": "tok-old\n"},
			env: map[string]string{"BERTH_ROLE": "replica", "BERTH_RESEED": "1", "BERTH_START_TOKEN": "tok-new"}, wantCopy: true, wantSince: true},
		{name: "primary restarts as primary", files: primary, env: map[string]string{"BERTH_ROLE": "primary", "BERTH_START_TOKEN": "tok-old"}, wantData: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := dataDir(t, tt.files)
			out, err := runPostgresMemberScript(t, d, tt.env)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err %v:\n%s", err, out)
			}
			if tt.wantErr && !strings.Contains(out, "berth: refusing to start as a replica") {
				t.Fatalf("no clear refusal:\n%s", out)
			}
			if exists(d, "base") != tt.wantData || exists(d, "copied") != tt.wantCopy || exists(d, "standby.signal") != tt.wantSince {
				t.Fatalf("data %v copied %v standby %v:\n%s", exists(d, "base"), exists(d, "copied"), exists(d, "standby.signal"), out)
			}
			if !tt.wantErr {
				if b, _ := os.ReadFile(filepath.Join(d, "berth-start-token")); strings.TrimSpace(string(b)) != tt.env["BERTH_START_TOKEN"] {
					t.Fatalf("token not recorded: %q", b)
				}
			}
		})
	}
}

func readFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A restart of the same replica container keeps the primary the agent repointed it at (follow,
// after a switchover or a forced promotion); a new container takes the deployment's primary.
func TestPostgresMemberScriptKeepsTheFollowedPrimaryOnRestart(t *testing.T) {
	followed := "primary_conninfo = 'host=pg--m2 port=5432 user=app application_name=m1'\n"
	replica := func() map[string]string {
		return map[string]string{"PG_VERSION": "17\n", "standby.signal": "", "pg_hba.conf": "", "base": "data", "berth-start-token": "tok-a\n", "postgresql.auto.conf": followed}
	}
	for _, tc := range []struct {
		name, token, want string
	}{
		{"restart of the same container", "tok-a", "host=pg--m2 "},
		{"a new container", "tok-b", "host=pg--m0 "},
	} {
		d := dataDir(t, replica())
		if out, err := runPostgresMemberScript(t, d, map[string]string{"BERTH_ROLE": "replica", "BERTH_START_TOKEN": tc.token}); err != nil {
			t.Fatalf("%s: %v\n%s", tc.name, err, out)
		}
		conf := readFile(t, d, "postgresql.auto.conf")
		if strings.Count(conf, "primary_conninfo") != 1 || !strings.Contains(conf, tc.want) {
			t.Errorf("%s: auto.conf %q", tc.name, conf)
		}
	}
	// A replica that never had one gets the deployment's primary.
	d := dataDir(t, map[string]string{"PG_VERSION": "17\n", "standby.signal": "", "pg_hba.conf": "", "berth-start-token": "tok-a\n"})
	if _, err := runPostgresMemberScript(t, d, map[string]string{"BERTH_ROLE": "replica", "BERTH_START_TOKEN": "tok-a"}); err != nil {
		t.Fatal(err)
	}
	if conf := readFile(t, d, "postgresql.auto.conf"); !strings.Contains(conf, "host=pg--m0 ") {
		t.Errorf("fresh conninfo %q", conf)
	}
}
