package dbcontrol

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// The Postgres fence against a real server (skipped without the PostgreSQL binaries). Two
// mistakes made every switchover fail and leave the primary fenced: the script waited for a
// configuration reload inside one statement (a backend applies it only between statements),
// and its terminate query could pick its own session (WHERE order is not guaranteed).
func TestPostgresFenceAgainstRealServer(t *testing.T) {
	for _, bin := range []string{"initdb", "pg_ctl", "psql"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	data := filepath.Join(t.TempDir(), "data")
	// A short socket directory: a unix socket path is limited to about 100 bytes.
	dir, err := os.MkdirTemp("/tmp", "berthpg")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	run := func(name string, args ...string) {
		t.Helper()
		c := exec.Command(name, args...)
		c.Env = append(os.Environ(), "LC_ALL=C") // macOS: the postmaster refuses an unset locale
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
	}
	run("initdb", "-D", data, "-A", "trust", "-U", "app", "--locale=C", "-E", "UTF8")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
	l.Close()
	run("pg_ctl", "-D", data, "-w", "-o", "-p "+port+" -k "+dir+" -c listen_addresses=127.0.0.1", "-l", filepath.Join(dir, "log"), "start")
	defer exec.Command("pg_ctl", "-D", data, "-m", "immediate", "stop").Run()

	busy := exec.Command("psql", "-h", "127.0.0.1", "-p", port, "-U", "app", "-d", "postgres", "-c", "SELECT pg_sleep(600)")
	if err := busy.Start(); err != nil {
		t.Fatal(err)
	}
	defer busy.Process.Kill()
	time.Sleep(time.Second)

	// runStep runs one planned step against this test's server and returns its output.
	runStep := func(op string) ([]byte, error) {
		t.Helper()
		o, err := planPostgres(&agentpb.DatabaseControl{Op: op}, map[string]string{"POSTGRES_USER": "app", "POSTGRES_DB": "postgres"})
		if err != nil {
			t.Fatal(err)
		}
		s := o.steps[0]
		argv := append([]string(nil), s.argv...)
		for i, a := range argv { // the container's socket and port become this test server's
			if a == "/var/run/postgresql" {
				argv[i] = dir
			}
			if a == "5432" {
				argv[i] = port
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Env = append(os.Environ(), append(s.env, "PGDATA="+data, "PATH="+gnuSedPath(t))...)
		cmd.Stdin = strings.NewReader(s.stdin)
		return cmd.CombinedOutput()
	}
	out, err := runStep("fence")
	if err != nil {
		t.Fatalf("fence failed: %v\n%s", err, out)
	}
	if done := make(chan error, 1); true {
		go func() { done <- busy.Wait() }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the other client session was not terminated")
		}
	}
	if out, err := exec.Command("psql", "-h", "127.0.0.1", "-p", port, "-U", "app", "-d", "postgres", "-Atc", "SELECT 1").CombinedOutput(); err == nil || !strings.Contains(string(out), "rejects connection") {
		t.Fatalf("a new client was not rejected: %v %s", err, out)
	}
	if _, err := parsePgStatus([]byte(lastNonEmpty(string(out)))); err != nil {
		t.Fatalf("status line: %v\n%s", err, out)
	}
	// The agent's own socket session stays open to a fenced member: status, the database list and
	// a second fence (the panel retries one) must still work, or nothing can read or lift it.
	for _, op := range []string{"status", "databases", "fence"} {
		if out, err := runStep(op); err != nil {
			t.Fatalf("%s on a fenced member: %v\n%s", op, err, out)
		}
	}
	if out, err := exec.Command("psql", "-h", "127.0.0.1", "-p", port, "-U", "app", "-d", "postgres", "-Atc", "SELECT 1").CombinedOutput(); err == nil || !strings.Contains(string(out), "rejects connection") {
		t.Fatalf("a TCP client was let in by the repeated fence: %v %s", err, out)
	}
}

func lastNonEmpty(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// gnuSedPath is PATH with a stand-in for GNU sed's "-i '1i TEXT' FILE" (the form the fence's
// shell step uses; database images ship GNU or busybox sed) when this host's sed is BSD's.
func gnuSedPath(t *testing.T) string {
	if exec.Command("sed", "--version").Run() == nil {
		return os.Getenv("PATH")
	}
	bin := t.TempDir()
	shim := "#!/bin/sh\n[ \"$1\" = -i ] || exit 2\ncase \"$2\" in 1i\\ *) text=${2#1i } ;; *) exit 2 ;; esac\n{ printf '%b\\n' \"$text\"; cat \"$3\"; } >\"$3.tmp\" && mv \"$3.tmp\" \"$3\"\n"
	if err := os.WriteFile(filepath.Join(bin, "sed"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin + ":" + os.Getenv("PATH")
}
