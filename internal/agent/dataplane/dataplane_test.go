package dataplane

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agent/vipdns"
	"golang.org/x/sys/unix"
)

// echoServer answers every line with the same line.
type echoServer struct {
	ln       net.Listener
	accepted atomic.Int64
}

func newEcho(t *testing.T) *echoServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e := &echoServer{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			e.accepted.Add(1)
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					l, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if _, err := io.WriteString(c, l); err != nil {
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return e
}

func (e *echoServer) addr() netip.AddrPort { return netip.MustParseAddrPort(e.ln.Addr().String()) }

// fakeRedis answers AUTH, ROLE (master) and PING, and counts successful AUTHs.
type fakeRedis struct {
	ln      net.Listener
	pass    string
	authN   atomic.Int64
	badN    atomic.Int64
	noauthN atomic.Int64
}

func newFakeRedis(t *testing.T, pass string) *fakeRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRedis{ln: ln, pass: pass}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeRedis) addr() netip.AddrPort { return netip.MustParseAddrPort(f.ln.Addr().String()) }

func (f *fakeRedis) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	authed := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		if !strings.HasPrefix(line, "*") {
			// An inline command from a test client: echo it.
			_, _ = io.WriteString(c, line)
			continue
		}
		var n int
		fmt.Sscanf(line, "*%d", &n)
		args := make([]string, 0, n)
		for i := 0; i < n; i++ {
			if _, err := r.ReadString('\n'); err != nil {
				return
			}
			v, err := r.ReadString('\n')
			if err != nil {
				return
			}
			args = append(args, strings.TrimRight(v, "\r\n"))
		}
		switch strings.ToUpper(args[0]) {
		case "AUTH":
			if args[len(args)-1] == f.pass {
				authed = true
				f.authN.Add(1)
				_, _ = io.WriteString(c, "+OK\r\n")
			} else {
				f.badN.Add(1)
				_, _ = io.WriteString(c, "-WRONGPASS invalid\r\n")
			}
		case "ROLE":
			if !authed {
				f.noauthN.Add(1)
				_, _ = io.WriteString(c, "-NOAUTH Authentication required.\r\n")
				continue
			}
			_, _ = io.WriteString(c, "*3\r\n$6\r\nmaster\r\n:0\r\n*0\r\n")
		default:
			_, _ = io.WriteString(c, "+PONG\r\n")
		}
	}
}

func freeAddr(t *testing.T) netip.AddrPort {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return netip.MustParseAddrPort(ln.Addr().String())
}

func roundTrip(c net.Conn, msg string) error {
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(c, msg+"\n"); err != nil {
		return err
	}
	l, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return err
	}
	if l != msg+"\n" {
		return fmt.Errorf("got %q", l)
	}
	return nil
}

var fast = netfwd.Timing{ProbeInterval: 20 * time.Millisecond, ProbeTimeout: 500 * time.Millisecond, Hold: 500 * time.Millisecond, DialTimeout: 500 * time.Millisecond}

// rig runs a Server on a socket in a temp dir.
type rig struct {
	t    *testing.T
	sock string
	srv  *Server
	ln   *net.UnixListener
	done chan struct{}
}

func shortDir(t *testing.T) string {
	// Unix socket paths are limited to about 100 bytes; t.TempDir can be longer.
	d, err := os.MkdirTemp("", "dp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func startRig(t *testing.T, sock string) *rig {
	t.Helper()
	srv := NewServer(ServerConfig{Version: "test", Timing: fast, DNS: vipdns.Config{Port: int(freeAddr(t).Port())}})
	return serveRig(t, sock, srv)
}

func serveRig(t *testing.T, sock string, srv *Server) *rig {
	t.Helper()
	ln, err := ListenSocket(sock)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, sock: sock, srv: srv, ln: ln, done: make(chan struct{})}
	go func() { _ = srv.Serve(ln); close(r.done) }()
	t.Cleanup(r.stop)
	return r
}

func (r *rig) stop() {
	select {
	case <-r.done:
		return
	default:
	}
	_ = r.ln.Close()
	r.srv.CloseConns()
	<-r.done
	r.srv.Close()
}

func TestSocketMode(t *testing.T) {
	sock := filepath.Join(shortDir(t), SocketName)
	startRig(t, sock)
	fi, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode %v", fi.Mode().Perm())
	}
	if _, err := ListenSocket(sock); err == nil {
		t.Fatal("a second dataplane listened on a socket that answers")
	}
}

// The configuration and its forwarded connections outlive the agent's connection, and a new
// agent process that pushes the same routes without probe credentials keeps the credentials.
func TestAgentGoneKeepsForwarding(t *testing.T) {
	sock := filepath.Join(shortDir(t), SocketName)
	startRig(t, sock)
	be := newEcho(t)
	redis := newFakeRedis(t, "secret")
	l1, l2 := freeAddr(t), freeAddr(t)
	ctx := context.Background()

	c1 := NewClient(ClientConfig{Socket: sock})
	if _, err := c1.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	routes := []netfwd.RouteSpec{
		{Key: "e|svc|80", Listen: l1, Backends: []netip.AddrPort{be.addr()}},
		{Key: "e|redis|6379", Listen: l2, Redis: &netfwd.RedisSpec{Members: []netip.AddrPort{redis.addr()}, Primary: redis.addr(), User: "berth-probe", Password: "secret"}},
	}
	if err := c1.ApplyRoutes(routes); err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", l1.String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := roundTrip(conn, "before"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "probe authenticated", 2*time.Second, func() bool { return redis.authN.Load() > 0 })

	// The agent goes away (crash, restart): nothing changes for the session.
	c1.Close()
	time.Sleep(100 * time.Millisecond)
	if err := roundTrip(conn, "agent-down"); err != nil {
		t.Fatalf("session after the agent left: %v", err)
	}
	if c, err := net.Dial("tcp", l1.String()); err != nil {
		t.Fatalf("new connection while the agent is down: %v", err)
	} else {
		c.Close()
	}

	// A new agent process restores its stripped state: no probe password.
	c2 := NewClient(ClientConfig{Socket: sock})
	if _, err := c2.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	stripped := append([]netfwd.RouteSpec(nil), routes...)
	stripped[1].Redis = &netfwd.RedisSpec{Members: routes[1].Redis.Members, Primary: routes[1].Redis.Primary}
	if err := c2.ApplyRoutes(stripped); err != nil {
		t.Fatal(err)
	}
	authed := redis.authN.Load()
	time.Sleep(200 * time.Millisecond)
	if redis.badN.Load() != 0 || redis.noauthN.Load() != 0 || redis.authN.Load() != authed {
		t.Fatalf("the probes lost their credentials (auth %d->%d, bad %d, noauth %d)", authed, redis.authN.Load(), redis.badN.Load(), redis.noauthN.Load())
	}
	if err := roundTrip(conn, "after"); err != nil {
		t.Fatalf("session after the new agent's push: %v", err)
	}
	st := c2State(t, c2)
	if st.Routes != 2 || st.Sessions < 1 {
		t.Fatalf("status %+v", st)
	}
}

func c2State(t *testing.T, c *Client) Status {
	t.Helper()
	c.refreshStatus()
	s := c.State()
	if s.Status == nil {
		t.Fatalf("no status: %+v", s)
	}
	return *s.Status
}

func waitFor(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestStaleGenerationIgnored(t *testing.T) {
	sock := filepath.Join(shortDir(t), SocketName)
	startRig(t, sock)
	be := newEcho(t)
	newer := NewClient(ClientConfig{Socket: sock})
	older := NewClient(ClientConfig{Socket: sock})
	older.gen = newer.gen - 1000
	ctx := context.Background()
	for _, c := range []*Client{newer, older} {
		if _, err := c.Connect(ctx); err != nil {
			t.Fatal(err)
		}
	}
	l := freeAddr(t)
	if err := newer.ApplyRoutes([]netfwd.RouteSpec{{Key: "k", Listen: l, Backends: []netip.AddrPort{be.addr()}}}); err != nil {
		t.Fatal(err)
	}
	if err := older.ApplyRoutes(nil); err != nil {
		t.Fatal(err)
	}
	if c, err := net.Dial("tcp", l.String()); err != nil {
		t.Fatal("a stale agent process removed the routes")
	} else {
		c.Close()
	}
}

// A dataplane that restarted (crash) gets the whole configuration again on reconnect.
func TestReconnectPushesEverything(t *testing.T) {
	sock := filepath.Join(shortDir(t), SocketName)
	r := startRig(t, sock)
	be := newEcho(t)
	c := NewClient(ClientConfig{Socket: sock, StatusEvery: 50 * time.Millisecond})
	ctx := t.Context()
	go c.Start(ctx)
	waitFor(t, "connected", 2*time.Second, func() bool { return c.State().Up })
	l := freeAddr(t)
	gw := netip.MustParseAddr("127.0.0.1")
	if err := c.ApplyRoutes([]netfwd.RouteSpec{{Key: "k", Listen: l, Backends: []netip.AddrPort{be.addr()}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplyDNS(map[string]vipdns.Network{"n": {Gateways: []netip.Addr{gw}, Names: map[string]netip.Addr{"svc": l.Addr()}}}); err != nil {
		t.Fatal(err)
	}
	r.stop()
	waitFor(t, "down noticed", 2*time.Second, func() bool { return !c.State().Up })
	if _, err := net.Dial("tcp", l.String()); err == nil {
		t.Fatal("route still served by a stopped dataplane")
	}
	if err := c.ApplyRoutes([]netfwd.RouteSpec{{Key: "k", Listen: l, Backends: []netip.AddrPort{be.addr()}}}); err == nil {
		t.Fatal("apply to a stopped dataplane reported success")
	}
	start := time.Now()
	r2 := startRig(t, sock)
	waitFor(t, "routes back", 3*time.Second, func() bool {
		c, err := net.Dial("tcp", l.String())
		if err == nil {
			c.Close()
		}
		return err == nil
	})
	t.Logf("configuration back %v after the restart", time.Since(start))
	if keys := r2.srv.RouteKeys(); len(keys) != 1 {
		t.Fatalf("routes %v", keys)
	}
	r2.srv.mu.Lock()
	n := len(r2.srv.nets)
	r2.srv.mu.Unlock()
	if n != 1 {
		t.Fatalf("DNS networks %d", n)
	}
}

// The migration from an agent that forwarded in-process: its handed-over listener and
// established session continue in the dataplane, and the release hands them back.
func TestAdoptAndRelease(t *testing.T) {
	sock := filepath.Join(shortDir(t), SocketName)
	startRig(t, sock)
	be := newEcho(t)
	l := freeAddr(t)
	old := netfwd.New(netfwd.Config{Timing: fast})
	spec := netfwd.RouteSpec{Key: "e|svc|80", Listen: l, Backends: []netip.AddrPort{be.addr()}}
	if err := old.Apply([]netfwd.RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := roundTrip(conn, "in-agent"); err != nil {
		t.Fatal(err)
	}
	files, state, err := old.Handoff()
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(ClientConfig{Socket: sock})
	defer c.Close()
	ctx := context.Background()
	if err := c.Adopt(ctx, BundleForwarder, files, state); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		f.Close()
	}
	if err := roundTrip(conn, "in-dataplane"); err != nil {
		t.Fatalf("session after adopt: %v", err)
	}
	if err := c.ApplyRoutes([]netfwd.RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	if err := roundTrip(conn, "after-apply"); err != nil {
		t.Fatalf("session after the agent's first push: %v", err)
	}
	if be.accepted.Load() != 1 {
		t.Fatalf("backend connections %d", be.accepted.Load())
	}
	rel, err := c.Release(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var back *netfwd.Forwarder
	for _, b := range rel {
		if b.Name == BundleForwarder {
			back, err = netfwd.Restore(netfwd.Config{Timing: fast}, b.Files, b.State)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			for _, f := range b.Files {
				if f != nil {
					f.Close()
				}
			}
		}
	}
	if back == nil {
		t.Fatal("nothing released")
	}
	defer back.Close()
	if err := roundTrip(conn, "back-in-agent"); err != nil {
		t.Fatalf("session after release: %v", err)
	}
	if err := c.ApplyRoutes(nil); err == nil {
		t.Fatal("a released dataplane took a configuration")
	}
}

func TestNotReadyRefusesConfiguration(t *testing.T) {
	sock := filepath.Join(shortDir(t), SocketName)
	srv := NewServer(ServerConfig{Version: "test", NotReady: "no root"})
	serveRig(t, sock, srv)
	c := NewClient(ClientConfig{Socket: sock})
	h, err := c.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if h.Ready || h.Reason != "no root" {
		t.Fatalf("hello %+v", h)
	}
	if err := c.ApplyRoutes(nil); err == nil {
		t.Fatal("configuration accepted")
	}
}

// Secrets never come back in answers or errors.
func TestNoSecretsInAnswers(t *testing.T) {
	sock := filepath.Join(shortDir(t), SocketName)
	startRig(t, sock)
	c := NewClient(ClientConfig{Socket: sock})
	if _, err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	// An invalid key: the error names the route, not the material.
	err := c.ApplyExternal([]netfwd.RouteSpec{{Key: "x", Listen: freeAddr(t), Backends: []netip.AddrPort{freeAddr(t)},
		TLS: &netfwd.TLSSpec{CertPEM: []byte("CERT-SECRET"), KeyPEM: []byte("KEY-SECRET")}}})
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("err %v", err)
	}
	st := c2State(t, c)
	b := fmt.Sprintf("%+v", st)
	if strings.Contains(b, "SECRET") {
		t.Fatal("secret in status")
	}
}

func TestConcurrentApplies(t *testing.T) {
	sock := filepath.Join(shortDir(t), SocketName)
	r := startRig(t, sock)
	be := newEcho(t)
	c := NewClient(ClientConfig{Socket: sock})
	if _, err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	ls := make([]netip.AddrPort, 8)
	for i := range ls {
		ls[i] = freeAddr(t)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = c.ApplyRoutes([]netfwd.RouteSpec{{Key: "k", Listen: ls[i], Backends: []netip.AddrPort{be.addr()}}})
			_ = c.ApplyDNS(map[string]vipdns.Network{})
		}(i)
	}
	wg.Wait()
	// The last recorded configuration is the one served.
	c.mu.Lock()
	want := (*c.routes)[0].Listen
	c.mu.Unlock()
	r.srv.mu.Lock()
	got := r.srv.routes["k"].Listen
	r.srv.mu.Unlock()
	if got != want {
		t.Fatalf("served %v, recorded %v", got, want)
	}
}

// Under systemd the supervisor writes the unit only when it is missing (never over the
// installer's), enables and starts it, and a rollback stop removes it again; every call is argv.
func TestSupervisorSystemd(t *testing.T) {
	dir := t.TempDir()
	var calls []string
	sup := &Supervisor{Mode: ModeSystemd, Exe: "/usr/local/bin/berth-agent", DataDir: "/var/lib/berth/agent", UnitDir: dir,
		Run: func(_ context.Context, argv ...string) ([]byte, error) {
			calls = append(calls, strings.Join(argv, " "))
			return nil, nil
		}}
	ctx := context.Background()
	if err := sup.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	unit, err := os.ReadFile(filepath.Join(dir, UnitName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "ExecStart=/usr/local/bin/berth-agent dataplane --data-dir /var/lib/berth/agent\n") ||
		strings.Contains(string(unit), "PartOf") || strings.Contains(string(unit), "BindsTo") || !strings.Contains(string(unit), "Restart=always") {
		t.Fatalf("unit:\n%s", unit)
	}
	if strings.Join(calls, ";") != "daemon-reload;enable --now "+UnitName {
		t.Fatalf("calls %v", calls)
	}
	// An existing unit (the installer's) is left alone.
	if err := os.WriteFile(filepath.Join(dir, UnitName), []byte("# installer\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	calls = nil
	if err := sup.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, UnitName)); string(b) != "# installer\n" || strings.Join(calls, ";") != "enable --now "+UnitName {
		t.Fatalf("existing unit: %q, calls %v", b, calls)
	}
	calls = nil
	if err := sup.Stop(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, UnitName)); !os.IsNotExist(err) || strings.Join(calls, ";") != "disable --now "+UnitName+";daemon-reload" {
		t.Fatalf("stop: %v, calls %v", err, calls)
	}
	// A path systemd would split is refused.
	bad := &Supervisor{Mode: ModeSystemd, Exe: "/opt/my agent/berth-agent", DataDir: "/x", UnitDir: t.TempDir(), Run: sup.Run}
	if err := bad.Ensure(ctx); err == nil {
		t.Fatal("unit written for a path with a space")
	}
}

// The wall clock stepped back between two agent processes: the new process's generations start
// below the ones the dataplane applied, and its configuration must still take effect.
func TestNewClientCatchesUpWithAGenerationFromTheFuture(t *testing.T) {
	sock := filepath.Join(shortDir(t), SocketName)
	startRig(t, sock)
	be := newEcho(t)
	ctx := context.Background()
	ahead := NewClient(ClientConfig{Socket: sock})
	ahead.gen += uint64(time.Hour)
	if _, err := ahead.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	l1, l2 := freeAddr(t), freeAddr(t)
	if err := ahead.ApplyRoutes([]netfwd.RouteSpec{{Key: "old", Listen: l1, Backends: []netip.AddrPort{be.addr()}}}); err != nil {
		t.Fatal(err)
	}
	ahead.Close()
	next := NewClient(ClientConfig{Socket: sock})
	if _, err := next.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if err := next.ApplyRoutes([]netfwd.RouteSpec{{Key: "new", Listen: l2, Backends: []netip.AddrPort{be.addr()}}}); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", l2.String())
	if err != nil {
		t.Fatal("the new agent process's routes were ignored as stale")
	}
	c.Close()
	// The older process, still around, cannot undo them.
	if _, err := ahead.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	if err := ahead.ApplyRoutes(nil); err != nil {
		t.Fatal(err)
	}
	if c, err := net.Dial("tcp", l2.String()); err != nil {
		t.Fatal("an older agent process removed the newer routes")
	} else {
		c.Close()
	}
}

// A dataplane that cannot serve takes no handed-over sockets either: the agent keeps HAProxy
// envproxies there, so they would be served behind its back.
func TestNotReadyRefusesAdopt(t *testing.T) {
	sock := filepath.Join(shortDir(t), SocketName)
	srv := NewServer(ServerConfig{Version: "test", NotReady: "no root", Timing: fast})
	serveRig(t, sock, srv)
	be := newEcho(t)
	l := freeAddr(t)
	old := netfwd.New(netfwd.Config{Timing: fast})
	if err := old.Apply([]netfwd.RouteSpec{{Key: "e|svc|80", Listen: l, Backends: []netip.AddrPort{be.addr()}}}); err != nil {
		t.Fatal(err)
	}
	files, state, err := old.Handoff()
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(ClientConfig{Socket: sock})
	err = c.Adopt(context.Background(), BundleForwarder, files, state)
	for _, f := range files {
		f.Close()
	}
	if err == nil {
		t.Fatal("a dataplane that cannot serve adopted sockets")
	}
	if keys := srv.RouteKeys(); len(keys) != 0 {
		t.Fatalf("routes served: %v", keys)
	}
	if conn, err := net.DialTimeout("tcp", l.String(), time.Second); err == nil {
		conn.Close()
		t.Fatal("the handed-over listener is still open in the dataplane")
	}
}

func TestPeerCredentials(t *testing.T) {
	a, b, err := unixPair()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	defer b.Close()
	raw, err := a.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if uid, err := peerUID(raw); err != nil || uid != os.Geteuid() {
		t.Fatalf("peer UID %d, want %d: %v", uid, os.Geteuid(), err)
	}
	a.Close()
	if _, err := peerUID(raw); err == nil {
		t.Fatal("peer credentials accepted on a closed socket")
	}
}

// Descriptors arrive close-on-exec.
func TestReceivedDescriptorsCloseOnExec(t *testing.T) {
	a, b, err := unixPair()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	defer b.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	f, err := ln.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := sendFiles(a, []*os.File{f}); err != nil {
		t.Fatal(err)
	}
	got, err := recvFiles(b, 1, "t")
	if err != nil {
		t.Fatal(err)
	}
	defer got[0].Close()
	flags, err := unix.FcntlInt(got[0].Fd(), unix.F_GETFD, 0)
	if err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("flags %d %v", flags, err)
	}
}

func unixPair() (*net.UnixConn, *net.UnixConn, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return nil, nil, err
	}
	unix.CloseOnExec(fds[0])
	unix.CloseOnExec(fds[1])
	conv := func(fd int) (*net.UnixConn, error) {
		f := os.NewFile(uintptr(fd), "pair")
		defer f.Close()
		c, err := net.FileConn(f)
		if err != nil {
			return nil, err
		}
		return c.(*net.UnixConn), nil
	}
	a, err := conv(fds[0])
	if err != nil {
		return nil, nil, err
	}
	b, err := conv(fds[1])
	return a, b, err
}

// The DNS networks keep their bridge across the control socket (the dataplane binds the
// gateway listeners to it).
func TestDNSNetsCarryTheBridge(t *testing.T) {
	in := map[string]vipdns.Network{"n": {Gateways: []netip.Addr{netip.MustParseAddr("10.9.0.1")}, Device: "bth-abc", Names: map[string]netip.Addr{"svc": netip.MustParseAddr("198.18.0.5")}}}
	out := toNets(fromNets(in))
	if out["n"].Device != "bth-abc" || out["n"].Names["svc"] != in["n"].Names["svc"] {
		t.Fatalf("round trip: %+v", out["n"])
	}
}

// Start never starts the dataplane once the agent is stopping (Done) or the dataplane was
// released (Retire): a rollback that just disabled and removed the unit must not see it
// written and enabled again by the reconnect loop.
func TestClientStartNoEnsureWhenStoppingOrRetired(t *testing.T) {
	for _, name := range []string{"done", "retired"} {
		t.Run(name, func(t *testing.T) {
			var ensures atomic.Int32
			done := make(chan struct{})
			c := NewClient(ClientConfig{Socket: filepath.Join(t.TempDir(), "none.sock"), Done: done,
				Ensure: func(context.Context) error { ensures.Add(1); return nil }})
			if name == "done" {
				close(done)
			} else {
				c.Retire()
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			c.Start(ctx)
			if n := ensures.Load(); n != 0 {
				t.Fatalf("Ensure called %d times", n)
			}
		})
	}
}

// A dataplane spawned before the agent's in-place self-update is still its child, but the new
// image never waits for it: Adopt reaps it when it ends instead of leaving a zombie.
func TestSupervisorAdoptReapsInheritedChild(t *testing.T) {
	cmd := exec.Command("sleep", "0.2")
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	pid := cmd.Process.Pid
	(&Supervisor{}).Adopt(pid)
	deadline := time.Now().Add(3 * time.Second)
	for {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			return // reaped
		}
		if time.Now().After(deadline) {
			t.Fatalf("child not reaped: %s", b)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
