package dbcontrol

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/databases"
)

// The write route against a real PostgreSQL primary, a streaming replica and a real PgBouncer
// started by Berth's own proxy script (skipped without the binaries). What is simulated: the
// container (a directory stands for /etc/pgbouncer, a restart that lost it is that directory
// emptied) and name resolution (a member alias is a local port).
func TestProxyRouteAgainstRealServers(t *testing.T) {
	for _, bin := range []string{"initdb", "pg_ctl", "pg_basebackup", "psql", "pgbouncer"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	dir, err := os.MkdirTemp("/tmp", "berthpgb") // unix socket paths are short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	run := func(name string, args ...string) {
		t.Helper()
		c := exec.Command(name, args...)
		c.Env = append(os.Environ(), "LC_ALL=C")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
	}
	port := map[string]string{} // db--m0 is gone: nothing listens on its port
	for _, name := range []string{"db--m0", "db--m1", "db--m2", "proxy"} {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		port[name] = fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
		l.Close()
	}
	start := func(member string) {
		data := filepath.Join(dir, member)
		run("pg_ctl", "-D", data, "-w", "-o", "-p "+port[member]+" -k "+dir+" -c listen_addresses=127.0.0.1", "-l", filepath.Join(dir, member+".log"), "start")
		t.Cleanup(func() { _ = exec.Command("pg_ctl", "-D", data, "-m", "immediate", "stop").Run() })
	}
	run("initdb", "-D", filepath.Join(dir, "db--m1"), "-A", "trust", "-U", "app", "--locale=C", "-E", "UTF8")
	start("db--m1")
	run("psql", "-h", "127.0.0.1", "-p", port["db--m1"], "-U", "app", "-d", "postgres", "-c", "CREATE DATABASE app")
	run("psql", "-h", "127.0.0.1", "-p", port["db--m1"], "-U", "app", "-d", "app", "-c", "CREATE TABLE t (n int)")
	run("pg_basebackup", "-h", "127.0.0.1", "-p", port["db--m1"], "-U", "app", "-D", filepath.Join(dir, "db--m2"), "-R", "-X", "stream", "-c", "fast")
	start("db--m2")

	conf := filepath.Join(dir, "pgbouncer")
	toLocal := func(s string) string {
		s = strings.ReplaceAll(s, "/etc/pgbouncer", conf)
		for _, m := range []string{"db--m0", "db--m1", "db--m2"} {
			s = strings.ReplaceAll(s, "host="+m+" port=5432", "host=127.0.0.1 port="+port[m])
		}
		return s
	}
	script := databases.ProxyCommand("postgres")
	body := toLocal(script[len(script)-1])
	body = strings.ReplaceAll(body, "host=%s port=5432", "host=127.0.0.1 port=%s")
	body = strings.ReplaceAll(body, "listen_port = 5432", "listen_port = "+port["proxy"])
	body = strings.ReplaceAll(body, "listen_addr = 0.0.0.0", "listen_addr = 127.0.0.1")
	env := map[string]string{"POSTGRES_USER": "app", "POSTGRES_PASSWORD": "test-password", "POSTGRES_DB": "app"}
	var proxy *exec.Cmd
	stop := func() {
		if proxy != nil {
			_ = syscall.Kill(-proxy.Process.Pid, syscall.SIGKILL)
			_ = proxy.Wait()
			proxy = nil
		}
	}
	t.Cleanup(stop)
	var logs bytes.Buffer
	// boot starts the proxy with the environment of its creation, when db--m0 was the primary.
	boot := func() {
		t.Helper()
		stop()
		if err := os.RemoveAll(conf); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(conf, 0o700); err != nil {
			t.Fatal(err)
		}
		proxy = exec.Command("sh", "-c", body)
		proxy.Env = append(os.Environ(), "BERTH_PRIMARY_HOST="+port["db--m0"])
		for k, v := range env {
			proxy.Env = append(proxy.Env, k+"="+v)
		}
		proxy.Stdout, proxy.Stderr = &logs, &logs
		proxy.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := proxy.Start(); err != nil {
			t.Fatal(err)
		}
		for range 100 {
			if c, err := net.Dial("tcp", "127.0.0.1:"+port["proxy"]); err == nil {
				c.Close()
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		stop()
		t.Fatalf("PgBouncer did not start:\n%s", logs.String())
	}
	reloads := 0
	inProxy := func(ctx context.Context, s step) ([]byte, error) {
		argv := make([]string, len(s.argv))
		for i, a := range s.argv {
			argv[i] = toLocal(a)
			if i > 0 && s.argv[i-1] == "-p" {
				argv[i] = port["proxy"]
			}
			if a == "RELOAD" {
				reloads++
			}
		}
		ctx, cancel := context.WithTimeout(ctx, s.timeout)
		defer cancel()
		c := exec.CommandContext(ctx, argv[0], argv[1:]...)
		c.Env, c.Stdin = append(os.Environ(), s.env...), strings.NewReader(toLocal(s.stdin))
		var out, stderr bytes.Buffer
		c.Stdout, c.Stderr = &out, &stderr
		err := c.Run()
		text := out.String()
		for _, m := range []string{"db--m0", "db--m1", "db--m2"} {
			text = strings.ReplaceAll(text, "host=127.0.0.1 port="+port[m], "host="+m+" port=5432")
			text = strings.ReplaceAll(text, "127.0.0.1,"+port[m], m+",5432") // SHOW DATABASES
		}
		if err != nil && (s.tolerate == nil || !s.tolerate(stderr.String())) {
			return nil, fmt.Errorf("%w: %s", err, stderr.String())
		}
		return []byte(text), nil
	}
	// query is an application: its own connection through the proxy.
	query := func(db, sql string) (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, "psql", "-X", "-h", "127.0.0.1", "-p", port["proxy"], "-U", "app", "-d", db, "-qtAc", sql)
		c.Env = append(os.Environ(), "PGPASSWORD="+env["POSTGRES_PASSWORD"])
		out, err := c.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	healthy := func() {
		t.Helper()
		if out, err := query("app", "INSERT INTO t VALUES (1) RETURNING pg_is_in_recovery()"); err != nil || out != "f" {
			t.Fatalf("a write through the proxy: %q %v\n%s", out, err, logs.String())
		}
		if out, err := query("app_ro", "SELECT pg_is_in_recovery()"); err != nil || out != "t" {
			t.Fatalf("a read through the read entry: %q %v", out, err)
		}
	}
	route := func(quick bool) string {
		t.Helper()
		q := routeQ("db--m1")
		if quick {
			q.Position = proxyRouteQuick
		}
		res, err := proxyRoute(t.Context(), q, env, inProxy)
		if err != nil || !res.GetReady() {
			t.Fatalf("proxy_route: %+v %v\n%s", res, err, logs.String())
		}
		return res.GetPosition()
	}

	for _, round := range []string{"first start", "restarted with its files lost"} {
		boot()
		read := readQ("postgres", "db--m2")
		read.Target, read.Position = "db--m1", "app"
		if _, err := proxyRead(t.Context(), read, env, inProxy); err != nil {
			t.Fatalf("%s: proxy_read: %v", round, err)
		}
		// The incident: the read entry is right, the default route leads to a member that is gone.
		if out, err := query("app_ro", "SELECT pg_is_in_recovery()"); err != nil || out != "t" {
			t.Fatalf("%s: read entry: %q %v", round, out, err)
		}
		if out, err := query("app", "SELECT 1"); err == nil {
			t.Fatalf("%s: the stale write route worked: %q", round, out)
		}
		if got := route(true); got != "changed" {
			t.Fatalf("%s: the route was not corrected: %q", round, got)
		}
		healthy()
		before := reloads
		if a, b := route(true), route(false); a != "" || b != "" || reloads != before {
			t.Fatalf("%s: an unchanged route was corrected (%q %q) or reloaded", round, a, b)
		}
		healthy()
	}

	// The file is right and the process still has the old route: a RELOAD that never happened.
	if err := os.WriteFile(filepath.Join(conf, "berth-primary.ini"), []byte(toLocal(pgPrimaryLine("db--m2"))), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := inProxy(t.Context(), pgbouncerAdmin(env, "RELOAD", 5*time.Second, nil)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(conf, "berth-primary.ini"), []byte(toLocal(pgPrimaryLine("db--m1"))), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := route(false); got != "changed" {
		t.Fatalf("the loaded route was not corrected: %q", got)
	}
	healthy()

	// A member that takes no writes is never reported as the primary.
	q := routeQ("db--m2")
	if _, err := proxyRoute(t.Context(), q, env, inProxy); err == nil {
		t.Fatal("a replica was accepted as the write route")
	}
}
