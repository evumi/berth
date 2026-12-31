package deploy

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/dbcontrol"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// realHold is a single-member PostgreSQL with two PgBouncers and two databases, deployed by the
// orchestrator through the agent's own control code. Real: PostgreSQL, PgBouncer (started by
// Berth's proxy script), every command sent to them, time. Simulated: the container engine (an
// exec runs the command here), the panel's other commands and name resolution.
type realHold struct {
	*tenv
	t       *testing.T
	dir     string
	pgPort  string
	proxies []string          // container ids, in the order the panel uses them
	port    map[string]string // container id -> port
	conf    map[string]string // container id -> /etc/pgbouncer
	runner  *dbcontrol.Runner

	mu     sync.Mutex
	labels map[string]*agentpb.DatabaseControl // container id -> last command, for its labels
	execs  map[string]*localExec
	ops    []string
	before func(op, container string) // called before an operation runs
}

type localExec struct {
	container   string
	Cmd, Env    []string
	AttachStdin bool
	code        int
}

var realHoldEnv = []string{"POSTGRES_USER=app", "POSTGRES_PASSWORD=test-password", "POSTGRES_DB=app"}

func newRealHold(t *testing.T) *realHold {
	for _, bin := range []string{"initdb", "pg_ctl", "psql", "pgbouncer"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	h := &realHold{t: t, port: map[string]string{}, conf: map[string]string{}, labels: map[string]*agentpb.DatabaseControl{}, execs: map[string]*localExec{}}
	// Two members first, so that there are two proxies; then one, whose restart needs a hold.
	h.tenv = newTestEnv(t, 2, func(c *Config) {
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			if d != holdPoll {
				return ctx.Err()
			}
			select {
			case <-time.After(d):
			case <-ctx.Done():
			}
			return ctx.Err()
		}
	})
	svc := pgCluster(h.tenv, "svc_pg", 2)
	h.wait(h.queue("svc_pg", nil).ID, core.DeployLive)
	svc.Replicas = 1
	if err := h.st.Org(h.org).UpdateService(context.Background(), svc); err != nil {
		t.Fatal(err)
	}
	h.wait(h.queue("svc_pg", nil).ID, core.DeployLive)
	live := h.live("svc_pg")
	if len(live[0]) != 1 || len(live[databases.ProxyMember]) != 2 {
		t.Fatalf("want one member and two proxies: %+v", live)
	}

	var err error
	if h.dir, err = os.MkdirTemp("/tmp", "berthhold"); err != nil { // unix socket paths are short
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(h.dir) })
	h.pgPort = freePort(t)
	h.command("initdb", "-D", h.dir+"/data", "-A", "trust", "-U", "app", "--locale=C", "-E", "UTF8")
	h.startPostgres()
	t.Cleanup(func() { _ = exec.Command("pg_ctl", "-D", h.dir+"/data", "-m", "immediate", "stop").Run() })
	for _, db := range []string{"app", "tenant_b"} {
		h.command("psql", "-h", "127.0.0.1", "-p", h.pgPort, "-U", "app", "-d", "postgres", "-c", "CREATE DATABASE "+db)
	}
	for _, p := range live[databases.ProxyMember] {
		h.proxies = append(h.proxies, p.ContainerID)
		h.startProxy(p.ContainerID)
	}

	srv := httptest.NewServer(http.HandlerFunc(h.engine))
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithAPIVersion("1.52"))
	if err != nil {
		t.Fatal(err)
	}
	h.runner = &dbcontrol.Runner{Docker: cli}
	h.agents.setHook(h.agent)
	return h
}

func freePort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
}

func (h *realHold) command(name string, args ...string) {
	h.t.Helper()
	c := exec.Command(name, args...)
	c.Env = append(os.Environ(), "LC_ALL=C")
	if out, err := c.CombinedOutput(); err != nil {
		h.t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

func (h *realHold) startPostgres() {
	h.command("pg_ctl", "-D", h.dir+"/data", "-w", "-l", h.dir+"/pg.log", "-o", "-p "+h.pgPort+" -k "+h.dir+" -c listen_addresses=127.0.0.1", "start")
}

// local rewrites what a container's own network and file system would resolve.
func (h *realHold) local(container, s string) string {
	s = strings.ReplaceAll(s, "/etc/pgbouncer", h.conf[container])
	s = strings.ReplaceAll(s, "/var/lib/postgresql/data", h.dir+"/data")
	s = strings.ReplaceAll(s, "/var/run/postgresql", h.dir)
	s = strings.ReplaceAll(s, "host=pg--m0 port=5432", "host=127.0.0.1 port="+h.pgPort)
	return strings.ReplaceAll(s, "host=%s port=5432", "host=%s port="+h.pgPort)
}

func (h *realHold) startProxy(container string) {
	h.port[container], h.conf[container] = freePort(h.t), filepath.Join(h.dir, container)
	if err := os.MkdirAll(h.conf[container], 0o700); err != nil {
		h.t.Fatal(err)
	}
	script := databases.ProxyCommand("postgres")
	body := h.local(container, script[len(script)-1])
	body = strings.ReplaceAll(body, "listen_port = 5432", "listen_port = "+h.port[container])
	body = strings.ReplaceAll(body, "listen_addr = 0.0.0.0", "listen_addr = 127.0.0.1")
	c := exec.Command("sh", "-c", body)
	c.Env = append(append(os.Environ(), "BERTH_PRIMARY_HOST=127.0.0.1"), realHoldEnv...)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var log bytes.Buffer
	c.Stdout, c.Stderr = &log, &log
	if err := c.Start(); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL); _ = c.Wait() })
	for range 100 {
		if conn, err := net.Dial("tcp", "127.0.0.1:"+h.port[container]); err == nil {
			conn.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	_ = c.Wait()
	h.t.Fatalf("PgBouncer did not start:\n%s", log.String())
}

// agent answers what touches the database for real and leaves the rest to the fake.
func (h *realHold) agent(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
	if q := m.GetDatabaseControl(); q != nil && slices.Contains([]string{"proxy_activity", "proxy_pause", "proxy_resume", "proxy_primary", "status", "unfence"}, q.GetOp()) {
		h.mu.Lock()
		before := h.before
		h.labels[q.GetContainerId()] = q
		if q.GetOp() != "status" && q.GetOp() != "proxy_activity" {
			h.ops = append(h.ops, q.GetOp())
		}
		h.mu.Unlock()
		if before != nil {
			before(q.GetOp(), q.GetContainerId())
		}
		res, err := h.runner.Control(context.Background(), q)
		if err != nil {
			return &agentpb.CommandResult{RequestId: m.RequestId, Error: err.Error()}, nil, true
		}
		return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: res}}, nil, true
	}
	switch {
	case m.GetStop() != nil && !slices.Contains(h.proxies, m.GetStop().GetContainerId()):
		h.note("stop")
		if out, err := exec.Command("pg_ctl", "-D", h.dir+"/data", "-m", "fast", "-w", "stop").CombinedOutput(); err != nil {
			return nil, fmt.Errorf("stop: %w: %s", err, out), true
		}
	case m.GetRun() != nil && m.GetRun().GetImage() != databases.PgBouncerImage:
		h.note("start")
		h.startPostgres()
	}
	return nil, nil, false
}

func (h *realHold) note(op string) {
	h.mu.Lock()
	h.ops = append(h.ops, op)
	h.mu.Unlock()
}

// engine is the part of the Docker API that a control operation uses.
func (h *realHold) engine(w http.ResponseWriter, r *http.Request) {
	part := strings.Split(strings.Trim(r.URL.Path, "/"), "/")[1:] // without the version
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	h.mu.Lock()
	q, x := h.labels[part[1]], h.execs[part[1]]
	h.mu.Unlock()
	switch {
	case part[0] == "containers" && part[2] == "json":
		reply(map[string]any{"Id": part[1], "State": map[string]any{"Running": true}, "Config": map[string]any{"Env": realHoldEnv,
			"Labels": map[string]string{"berth.instance": q.GetInstanceId(), "berth.org": q.GetOrgId(), "berth.service": q.GetServiceId(), "berth.env": q.GetEnvironmentId()}}})
	case part[0] == "containers" && part[2] == "exec":
		n := &localExec{container: part[1]}
		_ = json.NewDecoder(r.Body).Decode(n)
		h.mu.Lock()
		id := fmt.Sprintf("exec%d", len(h.execs))
		h.execs[id] = n
		h.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{"Id": id})
	case part[0] == "exec" && part[2] == "json":
		reply(map[string]any{"ID": part[1], "Running": false, "ExitCode": x.code})
	case part[0] == "exec" && part[2] == "start":
		_, _ = io.Copy(io.Discard, r.Body)
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		x.code = h.exec(x, rw.Reader, conn)
	default:
		http.NotFound(w, r)
	}
}

type frames struct {
	mu     *sync.Mutex
	w      io.Writer
	stream byte
}

func (f frames) Write(b []byte) (int, error) {
	head := make([]byte, 8)
	head[0] = f.stream
	binary.BigEndian.PutUint32(head[4:], uint32(len(b)))
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.w.Write(append(head, b...)); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (h *realHold) exec(x *localExec, in io.Reader, out io.Writer) int {
	argv, limit := x.Cmd, time.Minute
	if argv[0] == "timeout" { // -s KILL <seconds>
		limit, _ = time.ParseDuration(argv[3] + "s")
		argv = argv[4:]
	}
	port, isProxy := h.port[x.container]
	if !isProxy {
		port = h.pgPort
	}
	argv = slices.Clone(argv)
	for i := range argv {
		if argv[i] = h.local(x.container, argv[i]); i > 0 && argv[i-1] == "-p" && argv[i] == "5432" {
			argv[i] = port
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.Env = append(append(os.Environ(), "PGDATA="+h.dir+"/data"), x.Env...)
	if x.AttachStdin {
		body, _ := io.ReadAll(in)
		c.Stdin = strings.NewReader(h.local(x.container, string(body)))
	}
	var mu sync.Mutex
	c.Stdout, c.Stderr = frames{&mu, out, 1}, frames{&mu, out, 2}
	err := c.Run()
	switch {
	case ctx.Err() != nil:
		return 137
	case err != nil && c.ProcessState != nil && c.ProcessState.ExitCode() > 0:
		return c.ProcessState.ExitCode()
	case err != nil:
		return 1
	}
	return 0
}

func (h *realHold) connect(proxy, db string) *pgx.Conn {
	h.t.Helper()
	conf, err := pgx.ParseConfig(fmt.Sprintf("postgres://app:test-password@127.0.0.1:%s/%s?sslmode=disable", h.port[proxy], db))
	if err != nil {
		h.t.Fatal(err)
	}
	conf.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := pgx.ConnectConfig(ctx, conf)
	if err != nil {
		h.t.Fatalf("connect to %s: %v", db, err)
	}
	h.t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func (h *realHold) number(c *pgx.Conn, sql string) (n int64) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.QueryRow(ctx, sql).Scan(&n); err != nil {
		h.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// lease keeps a transaction with an advisory lock open and its last activity recent, as a
// service that elects its only active instance does. release commits it.
func (h *realHold) lease(proxy, db string) (release func() error) {
	h.t.Helper()
	c := h.connect(proxy, db)
	if _, err := c.Exec(context.Background(), "BEGIN READ ONLY"); err != nil {
		h.t.Fatal(err)
	}
	if h.number(c, "SELECT pg_try_advisory_xact_lock(7, 7)::int") != 1 {
		h.t.Fatal("the lease is taken")
	}
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				_, err := c.Exec(context.Background(), "COMMIT")
				done <- err
				return
			case <-time.After(500 * time.Millisecond):
				if _, err := c.Exec(context.Background(), "SELECT 1"); err != nil {
					done <- fmt.Errorf("the lease was lost: %w", err)
					return
				}
			}
		}
	}()
	return sync.OnceValue(func() error { close(stop); return <-done })
}

type traffic struct {
	count   int
	slowest time.Duration
	err     error
}

// watch sends short transactions through every proxy to both databases, beside idle clients.
func (h *realHold) watch() (finish func() traffic) {
	var mu sync.Mutex
	var total traffic
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for _, p := range h.proxies {
		for _, db := range []string{"app", "tenant_b"} {
			for range 5 {
				h.number(h.connect(p, db), "SELECT 1") // stays connected and idle
			}
			c := h.connect(p, db)
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					case <-time.After(20 * time.Millisecond):
					}
					began := time.Now()
					_, err := c.Exec(context.Background(), "BEGIN; SELECT pg_sleep(0.01); COMMIT")
					mu.Lock()
					total.count++
					total.slowest = max(total.slowest, time.Since(began))
					if err != nil && total.err == nil {
						total.err = fmt.Errorf("%s: %w", db, err)
					}
					mu.Unlock()
					if err != nil {
						return
					}
				}
			})
		}
	}
	return func() traffic { close(stop); wg.Wait(); return total }
}

func (h *realHold) deploy(want core.DeployStatus) *core.Deployment {
	h.t.Helper()
	h.mu.Lock()
	h.ops = nil
	h.mu.Unlock()
	id := h.queue("svc_pg", nil).ID
	for deadline := time.Now().Add(100 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if d := h.dep(id); d.Status.Terminal() || d.Status == core.DeployLive {
			if d.Status != want {
				h.t.Fatalf("deployment %s, want %s: %s\n%s", d.Status, want, d.Error, h.events(id))
			}
			return d
		}
	}
	h.t.Fatalf("the deployment did not end:\n%s", h.events(id))
	return nil
}

func (h *realHold) did() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.ops)
}

const pgStarted = "SELECT (extract(epoch FROM pg_postmaster_start_time()) * 1000)::bigint"

// A lease held in one database refuses the restart while both databases keep answering; once it
// is released the restart happens, and one client takes the lease again.
func TestHoldAgainstRealServers(t *testing.T) {
	h := newRealHold(t)
	t.Parallel()
	started := h.number(h.connect(h.proxies[0], "app"), pgStarted)
	release := h.lease(h.proxies[0], "tenant_b")

	finish := h.watch()
	d := h.deploy(core.DeployFailed)
	seen := finish()
	t.Logf("while refused: %d transactions, slowest %s", seen.count, seen.slowest)
	if !strings.Contains(d.Error, `database "tenant_b" has 1 open`) || strings.Contains(d.Error, `"app"`) || strings.Contains(d.Error, "test-password") || strings.Contains(d.Error, "SELECT") {
		t.Errorf("error %q", d.Error)
	}
	if ops := h.did(); len(ops) != 0 {
		t.Errorf("a refused restart ran %v", ops)
	}
	if seen.err != nil || seen.count < 1000 || seen.slowest > 2*time.Second {
		t.Errorf("queries were held up: %+v", seen)
	}
	if now := h.number(h.connect(h.proxies[1], "app"), pgStarted); now != started {
		t.Error("the primary restarted")
	}

	if err := release(); err != nil { // it was not disconnected either
		t.Fatal(err)
	}
	finish = h.watch() // idle clients and short transactions hold up nothing
	h.deploy(core.DeployLive)
	seen = finish()
	t.Logf("during the restart: %d transactions, slowest %s, error %v", seen.count, seen.slowest, seen.err)
	if got, want := h.did(), []string{"proxy_pause", "proxy_pause", "stop", "start", "unfence", "proxy_primary", "proxy_resume", "proxy_primary", "proxy_resume"}; !slices.Equal(got, want) {
		t.Errorf("operations %v\nwant %v", got, want)
	}
	if seen.err != nil {
		t.Errorf("a held query failed: %v", seen.err)
	}
	if now := h.number(h.connect(h.proxies[0], "app"), pgStarted); now == started {
		t.Error("the primary did not restart")
	}
	again := h.lease(h.proxies[1], "tenant_b")
	if h.number(h.connect(h.proxies[0], "tenant_b"), "SELECT pg_try_advisory_xact_lock(7, 7)::int") != 0 {
		t.Error("two clients hold the lease")
	}
	for _, p := range h.proxies {
		for _, db := range []string{"app", "tenant_b"} {
			h.number(h.connect(p, db), "SELECT 1")
		}
	}
	if err := again(); err != nil {
		t.Error(err)
	}
}

// A lease taken right after the check and never released: one proxy holds, the other cannot.
// Queries wait for no longer than the shortened PAUSE, both proxies serve again, the primary was
// not touched and the lease was not broken.
func TestHoldRaceAgainstRealServers(t *testing.T) {
	h := newRealHold(t)
	t.Parallel()
	started := h.number(h.connect(h.proxies[0], "app"), pgStarted)
	var release func() error
	var once sync.Once
	h.mu.Lock()
	h.before = func(op, container string) {
		if op == "proxy_pause" { // both proxies wait here until the lease is taken
			once.Do(func() {
				other := h.proxies[0]
				if other == container {
					other = h.proxies[1]
				}
				release = h.lease(other, "tenant_b")
			})
		}
	}
	h.mu.Unlock()
	finish := h.watch()
	d := h.deploy(core.DeployFailed)
	seen := finish()
	t.Logf("race: %d transactions, slowest %s, error %v\n%s", seen.count, seen.slowest, seen.err, d.Error)
	if seen.err != nil || seen.slowest < holdBudget || seen.slowest > holdPause+3*time.Second {
		t.Errorf("queries were held up for %s, error %v", seen.slowest, seen.err)
	}
	if !strings.Contains(d.Error, `database "tenant_b" has 1 open`) || !strings.Contains(d.Error, "queries run again") || strings.Contains(d.Error, "still be paused") {
		t.Errorf("error %q", d.Error)
	}
	if got, want := h.did(), []string{"proxy_pause", "proxy_pause", "proxy_primary", "proxy_resume", "proxy_primary", "proxy_resume"}; !slices.Equal(got, want) {
		t.Errorf("operations %v\nwant %v", got, want)
	}
	for _, p := range h.proxies {
		for _, db := range []string{"app", "tenant_b"} {
			if h.number(h.connect(p, db), pgStarted) != started {
				t.Error("the primary restarted")
			}
		}
	}
	if err := release(); err != nil {
		t.Error(err)
	}
}
