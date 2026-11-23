package pitr

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// These tests drive a throwaway PostgreSQL cluster built from locally installed binaries (a
// temporary directory, a random port, stopped when the test ends). They are skipped where the
// binaries are missing; nothing is installed.

func pgBin(t *testing.T, name string) string {
	t.Helper()
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, dir := range []string{"/opt/homebrew/bin", "/usr/lib/postgresql/18/bin", "/usr/lib/postgresql/17/bin", "/usr/lib/postgresql/16/bin", "/usr/lib/postgresql/15/bin"} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	t.Skipf("%s is not installed", name)
	return ""
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

type localPG struct {
	t    *testing.T
	dir  string
	port int
	user string
	pass string
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %v: %v\n%s", filepath.Base(name), args, err, out.String())
	}
	return out.String()
}

// newLocalPG makes a cluster with 1 MB WAL segments (so segments fill quickly) and scram
// passwords, but does not start it.
func newLocalPG(t *testing.T) *localPG {
	t.Helper()
	initdb := pgBin(t, "initdb")
	p := &localPG{t: t, dir: filepath.Join(t.TempDir(), "data"), port: freePort(t), user: "app", pass: "Sup3rSecretPw"}
	pw := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(pw, []byte(p.pass), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, initdb, "-D", p.dir, "-U", p.user, "--pwfile", pw, "--auth=scram-sha-256", "--wal-segsize=1", "-E", "UTF8", "--locale=C", "--no-sync")
	return p
}

func (p *localPG) start(extra ...string) {
	p.t.Helper()
	opts := fmt.Sprintf("-p %d -c listen_addresses=127.0.0.1 -c unix_socket_directories= -c max_slot_wal_keep_size=512MB -c max_wal_senders=10 -c fsync=off", p.port)
	for _, e := range extra {
		opts += " " + e
	}
	run(p.t, pgBin(p.t, "pg_ctl"), "-D", p.dir, "-o", opts, "-w", "-t", "60", "-l", filepath.Join(p.dir, "server.log"), "start")
	p.t.Cleanup(p.stop)
}

func (p *localPG) stop() {
	cmd := exec.Command(pgBin(p.t, "pg_ctl"), "-D", p.dir, "-m", "immediate", "-w", "stop")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	_ = cmd.Run()
}

func (p *localPG) addr() string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(p.port)) }

func (p *localPG) connect(ctx context.Context) *pgconn.PgConn {
	p.t.Helper()
	cfg, err := pgconn.ParseConfig(fmt.Sprintf("host=127.0.0.1 port=%d user=%s password=%s dbname=postgres sslmode=disable", p.port, p.user, p.pass))
	if err != nil {
		p.t.Fatal(err)
	}
	c, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { closeConn(c) })
	return c
}

func (p *localPG) exec(c *pgconn.PgConn, sql string) [][]string {
	p.t.Helper()
	rows, err := query(context.Background(), c, sql)
	if err != nil {
		p.t.Fatalf("%s: %v", sql, err)
	}
	return rows
}

// memObjects is an in-memory object store.
type memObjects struct {
	mu   sync.Mutex
	m    map[string][]byte
	puts int
	// failPut, when set, makes Put fail for keys it returns true for.
	failPut func(key string) bool
}

func newMemObjects() *memObjects { return &memObjects{m: map[string][]byte{}} }

func (o *memObjects) Put(ctx context.Context, key string, body io.Reader, size int64) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.failPut != nil && o.failPut(key) {
		return fmt.Errorf("put %s: storage unavailable", key)
	}
	o.m[key] = b
	o.puts++
	return nil
}

func (o *memObjects) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	b, ok := o.m[key]
	if !ok {
		return nil, fmt.Errorf("no such key %s", key)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (o *memObjects) Remove(ctx context.Context, key string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.m, key)
	return nil
}

func (o *memObjects) keys() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	for k := range o.m {
		out = append(out, k)
	}
	return out
}

func (o *memObjects) has(key string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.m[key]
	return ok
}

func waitFor(t *testing.T, what string, d time.Duration, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// tcpPair is a connected pair of TCP sockets (they support CloseWrite, unlike net.Pipe).
func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	type res struct {
		c   net.Conn
		err error
	}
	ch := make(chan res, 1)
	go func() { c, err := l.Accept(); ch <- res{c, err} }()
	a, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	r := <-ch
	if r.err != nil {
		t.Fatal(r.err)
	}
	return a, r.c
}

func pgconnConnect(ctx context.Context, dsn string) (*pgconn.PgConn, error) {
	cfg, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	return pgconn.ConnectConfig(ctx, cfg)
}
