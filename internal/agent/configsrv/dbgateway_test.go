package configsrv

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// 127.0.0.1 and ::1 stand in for two bridges' gateways (they need no loopback aliases).
func newDBServer(t *testing.T, onListen func()) (*Server, *fakeDocker) {
	t.Helper()
	if l, err := net.Listen("tcp", "[::1]:0"); err != nil {
		t.Skip("no IPv6 loopback:", err)
	} else {
		l.Close()
	}
	d := &fakeDocker{nets: map[string]Net{
		"berth-pra": {Name: "berth-pra", Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		"berth-prb": {Name: "berth-prb", Gateways: []netip.Addr{netip.MustParseAddr("::1")}},
	}}
	cfg := Config{Port: freePort(t), Docker: d, NodeID: "node1"}
	if onListen != nil {
		cfg.OnListen = func(context.Context) error { onListen(); return nil }
	}
	s := New(cfg)
	t.Cleanup(s.Close)
	must(t, s.Reconcile(context.Background()))
	return s, d
}

func dbEnv(env string, dbs ...*agentpb.EnvDatabase) *agentpb.EnvConfig {
	e := envCfg(env, `{}`, 1)
	e.Databases = dbs
	return e
}

func dbRouteTo(port int, scope string, backends ...string) *agentpb.EnvDatabase {
	d := &agentpb.EnvDatabase{ServiceId: "svc_pg", Port: int32(port), ResourceEnvironmentId: scope}
	for _, b := range backends {
		d.Backends = append(d.Backends, &agentpb.DatabaseBackend{Addr: b, NodeId: "node1"})
	}
	return d
}

func redisDial(t *testing.T, gw string, port int) (net.Conn, *bufio.Reader, error) {
	t.Helper()
	c, err := net.DialTimeout("tcp", net.JoinHostPort(gw, strconv.Itoa(port)), time.Second)
	if err != nil {
		return nil, nil, err
	}
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	t.Cleanup(func() { c.Close() })
	return c, bufio.NewReader(c), nil
}

func redisCmd(c net.Conn, r *bufio.Reader, cmd string) (string, error) {
	if _, err := io.WriteString(c, cmd+"\r\n"); err != nil {
		return "", err
	}
	l, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(l, "$") && l != "$-1\r\n" {
		v, err := r.ReadString('\n')
		return strings.TrimSpace(v), err
	}
	return strings.TrimSpace(l), nil
}

// Two previews of one project share the scope's database: what one writes through its own
// gateway, the other reads through its own. Each authenticates with the scope's credentials.
func TestDatabaseGatewaySharedAcrossPreviews(t *testing.T) {
	ctx := context.Background()
	db := newFakeValkey(t, map[string][2]string{"scope": {"scope-pass", ""}})
	refreshed := 0
	s, _ := newDBServer(t, func() { refreshed++ })
	port := freePort(t)
	before := refreshed
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{
		dbEnv("pra", dbRouteTo(port, "env_resources_prj", db.addr())),
		dbEnv("prb", dbRouteTo(port, "env_resources_prj", db.addr())),
	}}))
	if refreshed == before {
		t.Fatal("isolation rules were not refreshed for the new gateway ports")
	}
	ports := s.DatabasePorts()
	if len(ports["berth-pra"]) != 1 || ports["berth-pra"][0] != port || len(ports["berth-prb"]) != 1 {
		t.Fatalf("DatabasePorts %v", ports)
	}
	if !s.Status().GetDatabaseGateway() {
		t.Fatal("Hello does not report the database gateway")
	}
	if g := s.Gateway("berth-pra"); g != "127.0.0.1" {
		t.Fatalf("gateway %q", g)
	}
	a, ar, err := redisDial(t, "127.0.0.1", port)
	must(t, err)
	b, br, err := redisDial(t, "::1", port)
	must(t, err)
	for _, x := range []struct {
		c net.Conn
		r *bufio.Reader
	}{{a, ar}, {b, br}} {
		if l, err := redisCmd(x.c, x.r, "AUTH scope scope-pass"); err != nil || l != "+OK" {
			t.Fatalf("auth through the gateway: %q %v", l, err)
		}
	}
	if l, err := redisCmd(a, ar, "SET shared:k from-pr-a"); err != nil || l != "+OK" {
		t.Fatalf("set: %q %v", l, err)
	}
	if v, err := redisCmd(b, br, "GET shared:k"); err != nil || v != "from-pr-a" {
		t.Fatalf("preview B does not see preview A's write: %q %v", v, err)
	}
	if l, err := redisCmd(b, br, "SET shared:k from-pr-b"); err != nil || l != "+OK" {
		t.Fatalf("set: %q %v", l, err)
	}
	if v, err := redisCmd(a, ar, "GET shared:k"); err != nil || v != "from-pr-b" {
		t.Fatalf("preview A does not see preview B's write: %q %v", v, err)
	}
	// Wrong credentials are still refused by the database itself.
	c, cr, err := redisDial(t, "127.0.0.1", port)
	must(t, err)
	if l, _ := redisCmd(c, cr, "AUTH scope production-pass"); !strings.HasPrefix(l, "-WRONGPASS") {
		t.Fatalf("bad password: %q", l)
	}
}

// Production (and any environment without entries: another project's preview, an ordinary app's
// environment) has no gateway at all, even on the same port; another project's preview with its
// own entry on the same port reaches only its own scope's database.
func TestDatabaseGatewayIsolation(t *testing.T) {
	ctx := context.Background()
	dbA := newFakeValkey(t, map[string][2]string{"scope": {"pa", ""}})
	dbB := newFakeValkey(t, map[string][2]string{"scope": {"pb", ""}})
	s, _ := newDBServer(t, nil)
	port := freePort(t)
	// berth-prb is production of the same project: no databases in its config.
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{
		dbEnv("pra", dbRouteTo(port, "env_resources_prj", dbA.addr())),
		dbEnv("prb"),
	}}))
	if _, _, err := redisDial(t, "::1", port); err == nil {
		t.Fatal("production reached a database gateway")
	}
	// Now berth-prb is another project's preview on the same port: its own backend only.
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{
		dbEnv("pra", dbRouteTo(port, "env_resources_prj", dbA.addr())),
		dbEnv("prb", dbRouteTo(port, "env_resources_other", dbB.addr())),
	}}))
	c, r, err := redisDial(t, "::1", port)
	must(t, err)
	if l, _ := redisCmd(c, r, "AUTH scope pa"); !strings.HasPrefix(l, "-WRONGPASS") {
		t.Fatalf("other project reached project A's database: %q", l)
	}
	if l, _ := redisCmd(c, r, "AUTH scope pb"); l != "+OK" {
		t.Fatalf("other project's own database: %q", l)
	}
	// An environment that is not cached (a network the panel pushed nothing for) gets nothing.
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{
		dbEnv("pra", dbRouteTo(port, "env_resources_prj", dbA.addr())),
	}}))
	if _, _, err := redisDial(t, "::1", port); err == nil {
		t.Fatal("an uncached environment kept its gateway")
	}
}

// A loopback backend on another node is never dialled; a dead backend fails over to the next.
func TestDatabaseGatewayBackendSelection(t *testing.T) {
	ctx := context.Background()
	db := newFakeValkey(t, map[string][2]string{"scope": {"p", ""}})
	var dialled []string
	var dialMu sync.Mutex
	s, _ := newDBServer(t, nil)
	s.cfg.DBDial = func(ctx context.Context, addr string) (net.Conn, error) {
		dialMu.Lock()
		dialled = append(dialled, addr)
		dialMu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
	dead := "127.0.0.1:" + strconv.Itoa(freePort(t))
	port := freePort(t)
	route := &agentpb.EnvDatabase{ServiceId: "svc_pg", Port: int32(port), ResourceEnvironmentId: "env_resources_prj",
		Backends: []*agentpb.DatabaseBackend{
			{Addr: "127.0.0.1:1", NodeId: "node2"}, // another node's loopback: not reachable from here
			{Addr: dead, NodeId: "node1"},
			{Addr: db.addr(), NodeId: "node1"},
		}}
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{dbEnv("pra", route)}}))
	c, r, err := redisDial(t, "127.0.0.1", port)
	must(t, err)
	if l, err := redisCmd(c, r, "PING"); err != nil || l != "+PONG" {
		t.Fatalf("failover: %q %v", l, err)
	}
	dialMu.Lock()
	defer dialMu.Unlock()
	for _, a := range dialled {
		if a == "127.0.0.1:1" {
			t.Fatal("dialled another node's loopback backend")
		}
	}
	if len(dialled) != 2 || dialled[0] != dead {
		t.Fatalf("dial order %v", dialled)
	}
}

// A new backend (failover to a new primary) closes the proxied connections so clients reconnect
// to it; dropping the entry (switch back to per-environment databases) closes the listener.
func TestDatabaseGatewayRouteChange(t *testing.T) {
	ctx := context.Background()
	oldDB := newFakeValkey(t, map[string][2]string{"scope": {"p", ""}})
	newDB := newFakeValkey(t, map[string][2]string{"scope": {"p", ""}})
	s, _ := newDBServer(t, nil)
	port := freePort(t)
	apply := func(dbs ...*agentpb.EnvDatabase) {
		must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{dbEnv("pra", dbs...)}}))
	}
	apply(dbRouteTo(port, "env_resources_prj", oldDB.addr()))
	c, r, err := redisDial(t, "127.0.0.1", port)
	must(t, err)
	if l, _ := redisCmd(c, r, "PING"); l != "+PONG" {
		t.Fatalf("ping %q", l)
	}
	// The same route again keeps the connection.
	apply(dbRouteTo(port, "env_resources_prj", oldDB.addr()))
	if l, err := redisCmd(c, r, "PING"); err != nil || l != "+PONG" {
		t.Fatalf("an unchanged route closed the connection: %q %v", l, err)
	}
	apply(dbRouteTo(port, "env_resources_prj", newDB.addr()))
	if _, err := redisCmd(c, r, "PING"); err == nil {
		t.Fatal("connection to the old primary survived the route change")
	}
	c2, r2, err := redisDial(t, "127.0.0.1", port)
	must(t, err)
	if l, _ := redisCmd(c2, r2, "PING"); l != "+PONG" {
		t.Fatalf("new primary %q", l)
	}
	newDB.mu.Lock()
	conns := newDB.conns
	newDB.mu.Unlock()
	if conns != 1 {
		t.Fatalf("new primary saw %d connections", conns)
	}
	apply()
	if _, _, err := redisDial(t, "127.0.0.1", port); err == nil {
		t.Fatal("listener survived the removed entry")
	}
	if len(s.DatabasePorts()) != 0 {
		t.Fatalf("ports %v", s.DatabasePorts())
	}
}

func TestDatabaseGatewayValidate(t *testing.T) {
	good := func() *agentpb.EnvConfig {
		return dbEnv("pra", dbRouteTo(7310, "env_resources_prj", "100.64.0.2:5432"))
	}
	if err := validateDatabases(good(), 7300, 7301, 7302); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(e *agentpb.EnvConfig){
		"reserved port":  func(e *agentpb.EnvConfig) { e.Databases[0].Port = 7301 },
		"read port":      func(e *agentpb.EnvConfig) { e.Databases[0].Port = 7302 },
		"low port":       func(e *agentpb.EnvConfig) { e.Databases[0].Port = 22 },
		"duplicate port": func(e *agentpb.EnvConfig) { e.Databases = append(e.Databases, e.Databases[0]) },
		"own scope":      func(e *agentpb.EnvConfig) { e.Databases[0].ResourceEnvironmentId = "pra" },
		"bad backend":    func(e *agentpb.EnvConfig) { e.Databases[0].Backends[0].Addr = "db.example:5432" },
		"unspecified":    func(e *agentpb.EnvConfig) { e.Databases[0].Backends[0].Addr = "0.0.0.0:5432" },
		"no node":        func(e *agentpb.EnvConfig) { e.Databases[0].Backends[0].NodeId = "" },
		"bad service":    func(e *agentpb.EnvConfig) { e.Databases[0].ServiceId = "../x" },
	} {
		e := good()
		mut(e)
		if err := validateDatabases(e, 7300, 7301, 7302); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
