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

// The application roles against a real server (skipped without the PostgreSQL binaries): a role
// must not reach the instance's main database, and removing it must work even when it owns a
// large object in a database other than its own (DROP ROLE fails then, and its login survived).
func TestAppDBRoleIsolationAgainstRealServer(t *testing.T) {
	for _, bin := range []string{"initdb", "pg_ctl", "psql"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	data := filepath.Join(t.TempDir(), "data")
	dir, err := os.MkdirTemp("/tmp", "berthpg")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	run := func(name string, args ...string) {
		t.Helper()
		c := exec.Command(name, args...)
		c.Env = append(os.Environ(), "LC_ALL=C")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
	}
	run("initdb", "-D", data, "-A", "trust", "-U", "admin", "--locale=C", "-E", "UTF8")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
	l.Close()
	run("pg_ctl", "-D", data, "-w", "-o", "-p "+port+" -k "+dir+" -c listen_addresses=127.0.0.1", "-l", filepath.Join(dir, "log"), "start")
	defer exec.Command("pg_ctl", "-D", data, "-m", "immediate", "stop").Run()
	run("psql", "-h", dir, "-p", port, "-U", "admin", "-d", "postgres", "-c", "CREATE DATABASE main")

	e := map[string]string{"POSTGRES_USER": "admin", "POSTGRES_PASSWORD": "x", "POSTGRES_DB": "main"}
	psqlAs := func(user, db, sql string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, "psql", "-X", "-h", dir, "-p", port, "-U", user, "-d", db, "-qtA", "--set=ON_ERROR_STOP=1", "-c", sql)
		return c.CombinedOutput()
	}
	// runOp runs a planned operation's steps against the test server (its socket and port).
	runOp := func(q *agentpb.DatabaseControl) error {
		t.Helper()
		p, err := planPostgres(q, e)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range p.steps {
			argv := append([]string(nil), s.argv...)
			for i, a := range argv {
				switch a {
				case "127.0.0.1":
					argv[i] = dir
				case "5432":
					argv[i] = port
				}
			}
			c := exec.Command(argv[0], argv[1:]...)
			c.Env = append(os.Environ(), s.env...)
			c.Stdin = strings.NewReader(s.stdin)
			if out, err := c.CombinedOutput(); err != nil && (s.tolerate == nil || !s.tolerate(string(out))) {
				return fmt.Errorf("%v: %w\n%s", argv[:3], err, out)
			}
		}
		return nil
	}

	// A role someone made by hand and an application's role from before CONNECT was revoked: both
	// reach the main database through PUBLIC.
	const older = "t_older_abc123"
	if out, err := psqlAs("admin", "main", `CREATE ROLE "Reports" LOGIN; CREATE ROLE `+older+` LOGIN`); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	const name = appDBFixture
	if err := runOp(&agentpb.DatabaseControl{Op: "provision_app_db", Target: name, Position: "S3cr3tAppPassw0rd"}); err != nil {
		t.Fatal(err)
	}
	// Twice: a retried provisioning must end the same way.
	if err := runOp(&agentpb.DatabaseControl{Op: "provision_app_db", Target: name, Position: "S3cr3tAppPassw0rd"}); err != nil {
		t.Fatal(err)
	}
	if out, err := psqlAs(name, name, "SELECT 1"); err != nil {
		t.Fatalf("the role cannot use its own database: %v\n%s", err, out)
	}
	if out, err := psqlAs(name, "main", "SELECT count(*) FROM pg_class"); err == nil || !strings.Contains(string(out), "permission denied for database") {
		t.Fatalf("the role reached the main database: %v\n%s", err, out)
	}
	if out, err := psqlAs(older, "main", "SELECT 1"); err == nil || !strings.Contains(string(out), "permission denied for database") {
		t.Fatalf("the role of an application provisioned earlier reached the main database: %v\n%s", err, out)
	}
	for _, user := range []string{"admin", "Reports"} {
		if out, err := psqlAs(user, "main", "SELECT 1"); err != nil {
			t.Fatalf("%s was locked out of the main database: %v\n%s", user, err, out)
		}
	}
	// A large object in postgres (open to everyone) makes DROP ROLE fail.
	if out, err := psqlAs(name, "postgres", "SELECT lo_create(0)"); err != nil {
		t.Fatalf("lo_create: %v\n%s", err, out)
	}
	if err := runOp(&agentpb.DatabaseControl{Op: "deprovision_app_db", Target: name}); err != nil {
		t.Fatalf("deprovision: %v", err)
	}
	out, err := psqlAs("admin", "postgres", "SELECT (SELECT count(*) FROM pg_roles WHERE rolname = '"+name+"') + (SELECT count(*) FROM pg_database WHERE datname = '"+name+"')")
	if err != nil || strings.TrimSpace(string(out)) != "0" {
		t.Fatalf("the role or its database survived the removal: %v %s", err, out)
	}
	// Removing what is gone is not an error.
	if err := runOp(&agentpb.DatabaseControl{Op: "deprovision_app_db", Target: name}); err != nil {
		t.Fatalf("second deprovision: %v", err)
	}
}
