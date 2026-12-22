package configsrv

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
)

const (
	probeUser = "berth-probe"
	probePass = "probe-pw"
)

// roleRedis is one member of a replicated Redis (a copy of netfwd's fakeRedis): AUTH, ROLE,
// PING, ECHO, plus WHOAMI and GET answering the member's name, so a test sees where a
// connection landed. Its role can be switched at run time. Passwords lists what AUTH accepts.
type roleRedis struct {
	name     string
	ln       net.Listener
	role     atomic.Value // string
	pass     map[string]bool
	mu       sync.Mutex
	clients  map[net.Conn]bool
	accepted atomic.Int64
	probes   atomic.Int64
}

func newRoleRedis(t *testing.T, name, role string, passwords ...string) *roleRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &roleRedis{name: name, ln: ln, pass: map[string]bool{}, clients: map[net.Conn]bool{}}
	for _, p := range passwords {
		f.pass[p] = true
	}
	f.role.Store(role)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.accepted.Add(1)
			f.mu.Lock()
			f.clients[c] = true
			f.mu.Unlock()
			go f.serve(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		f.mu.Lock()
		for c := range f.clients {
			_ = c.Close()
		}
		f.mu.Unlock()
	})
	return f
}

func (f *roleRedis) addr() string { return f.ln.Addr().String() }

func (f *roleRedis) serve(c net.Conn) {
	defer func() {
		f.mu.Lock()
		delete(f.clients, c)
		f.mu.Unlock()
		_ = c.Close()
	}()
	r := bufio.NewReader(c)
	authed := len(f.pass) == 0
	for {
		args, err := readRESP(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		var out string
		switch cmd := strings.ToUpper(args[0]); {
		case cmd == "AUTH":
			if f.pass[args[len(args)-1]] {
				authed, out = true, "+OK\r\n"
			} else {
				out = "-WRONGPASS invalid username-password pair\r\n"
			}
		case !authed:
			out = "-NOAUTH Authentication required.\r\n"
		case cmd == "ROLE":
			f.probes.Add(1)
			role := f.role.Load().(string)
			out = fmt.Sprintf("*3\r\n$%d\r\n%s\r\n:0\r\n*0\r\n", len(role), role)
		case cmd == "PING":
			out = "+PONG\r\n"
		case cmd == "ECHO" && len(args) == 2:
			out = fmt.Sprintf("$%d\r\n%s\r\n", len(args[1]), args[1])
		case cmd == "WHOAMI", cmd == "GET":
			out = fmt.Sprintf("$%d\r\n%s\r\n", len(f.name), f.name)
		default:
			out = "-ERR unknown\r\n"
		}
		if _, err := io.WriteString(c, out); err != nil {
			return
		}
	}
}

// readRESP reads one command, as a RESP array or an inline line.
func readRESP(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, n)
	for range n {
		h, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		l, err := strconv.Atoi(strings.TrimSpace(h[1:]))
		if err != nil {
			return nil, err
		}
		b := make([]byte, l+2)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, err
		}
		out = append(out, string(b[:l]))
	}
	return out, nil
}

var fastProbes = netfwd.Timing{ProbeInterval: 20 * time.Millisecond, ProbeTimeout: time.Second, Hold: 2 * time.Second}

func members(node string, fs ...*roleRedis) []*agentpb.DatabaseBackend {
	var out []*agentpb.DatabaseBackend
	for _, f := range fs {
		out = append(out, &agentpb.DatabaseBackend{Addr: f.addr(), NodeId: node})
	}
	return out
}

// waitMaster waits until the tracker named key reports want ("" for none).
func waitMaster(t *testing.T, s *Server, key, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		s.mu.RLock()
		mt := s.trackers[key]
		s.mu.RUnlock()
		got := ""
		if mt != nil {
			if a, ok := mt.rt.Master(); ok {
				got = a.String()
			}
		}
		if mt != nil && got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("tracker %s: master %q, want %q", key, got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitClosed asserts that the peer closes c within a few seconds.
func waitClosed(t *testing.T, c net.Conn, r *bufio.Reader, what string) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := r.ReadString('\n'); err == nil {
		t.Fatalf("%s: connection still open", what)
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("%s: connection still open after 3 s", what)
	}
}

// The entry is the share: a preview of the database's project reaches it, an environment
// without an entry (another project, production) has no listener, sharing adds the entry and
// unsharing removes it and closes the connections that were open.
func TestDatabaseGatewayShareLifecycle(t *testing.T) {
	ctx := context.Background()
	db := newFakeValkey(t, map[string][2]string{"scope": {"p", ""}})
	s, _ := newDBServer(t, nil)
	port := freePort(t)
	route := func() *agentpb.EnvDatabase { return dbRouteTo(port, "env_resources_prj", db.addr()) }
	apply := func(envs ...*agentpb.EnvConfig) {
		must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: envs}))
	}
	apply(dbEnv("pra", route()), dbEnv("prb"))
	a, ar, err := redisDial(t, "127.0.0.1", port)
	must(t, err)
	if l, _ := redisCmd(a, ar, "PING"); l != "+PONG" {
		t.Fatalf("same-project preview: %q", l)
	}
	if _, _, err := redisDial(t, "::1", port); err == nil {
		t.Fatal("an environment without an entry reached the gateway")
	}
	apply(dbEnv("pra", route()), dbEnv("prb", route())) // shared with prb's project
	b, br, err := redisDial(t, "::1", port)
	must(t, err)
	if l, _ := redisCmd(b, br, "PING"); l != "+PONG" {
		t.Fatalf("after the share: %q", l)
	}
	apply(dbEnv("pra", route()), dbEnv("prb")) // unshared
	waitClosed(t, b, br, "unshared environment's connection")
	if _, _, err := redisDial(t, "::1", port); err == nil {
		t.Fatal("an unshared environment still reaches the gateway")
	}
	if l, err := redisCmd(a, ar, "PING"); err != nil || l != "+PONG" {
		t.Fatalf("the owning project's preview lost its connection: %q %v", l, err)
	}
}

func redisRoute(port int, probe bool, fs ...*roleRedis) *agentpb.EnvDatabase {
	d := &agentpb.EnvDatabase{ServiceId: "svc_redis", Port: int32(port), ResourceEnvironmentId: "env_resources_prj",
		Backends: members("node1", fs...)}
	if probe {
		d.RedisProbe = &agentpb.RedisProbe{User: probeUser, Password: probePass}
	}
	return d
}

func newRedisDBServer(t *testing.T) *Server {
	s, _ := newDBServer(t, nil)
	s.cfg.RedisTiming = fastProbes
	return s
}

// A replicated Redis entry follows the master: a demotion closes the old master's sessions and
// new connections land on the new master; reordering the same members changes nothing.
func TestDatabaseGatewayRedisFollowsMaster(t *testing.T) {
	ctx := context.Background()
	ra := newRoleRedis(t, "a", "master", "pw", probePass)
	rb := newRoleRedis(t, "b", "slave", "pw", probePass)
	s := newRedisDBServer(t)
	port := freePort(t)
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{dbEnv("pra", redisRoute(port, true, ra, rb))}}))
	key := dbTrackerKey("pra", port)
	waitMaster(t, s, key, ra.addr())
	// Master can initially return the panel's unprobed fallback. A second ROLE request
	// proves each first result was consumed before testing a stable member reorder.
	deadline := time.Now().Add(3 * time.Second)
	for ra.probes.Load() < 2 || rb.probes.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("initial Redis role probes did not complete")
		}
		time.Sleep(time.Millisecond)
	}
	c, r, err := redisDial(t, "127.0.0.1", port)
	must(t, err)
	if l, _ := redisCmd(c, r, "AUTH pw"); l != "+OK" {
		t.Fatalf("auth %q", l)
	}
	if v, _ := redisCmd(c, r, "WHOAMI"); v != "a" {
		t.Fatalf("landed on %q", v)
	}
	// The panel records the new order of the same members (and rotates the probe password):
	// the session stays.
	reordered := redisRoute(port, true, rb, ra)
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{dbEnv("pra", reordered)}}))
	if v, err := redisCmd(c, r, "WHOAMI"); err != nil || v != "a" {
		t.Fatalf("an unchanged member set closed the session: %q %v", v, err)
	}
	// FAILOVER: a becomes a replica, b the master.
	ra.role.Store("slave")
	rb.role.Store("master")
	waitClosed(t, c, r, "the demoted master's session")
	waitMaster(t, s, key, rb.addr())
	c2, r2, err := redisDial(t, "127.0.0.1", port)
	must(t, err)
	if l, _ := redisCmd(c2, r2, "AUTH pw"); l != "+OK" {
		t.Fatalf("auth %q", l)
	}
	if v, _ := redisCmd(c2, r2, "WHOAMI"); v != "b" {
		t.Fatalf("new connection landed on %q", v)
	}
	// Removing the entry stops the tracker.
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{dbEnv("pra")}}))
	s.mu.RLock()
	n := len(s.trackers)
	s.mu.RUnlock()
	if n != 0 {
		t.Fatalf("%d trackers left", n)
	}
	waitClosed(t, c2, r2, "session of a removed entry")
}

// With no master a new connection waits for the hold and is then closed; one that appears in
// the meantime gets it.
func TestDatabaseGatewayRedisNoMaster(t *testing.T) {
	ctx := context.Background()
	ra := newRoleRedis(t, "a", "slave", "pw", probePass)
	rb := newRoleRedis(t, "b", "slave", "pw", probePass)
	s := newRedisDBServer(t)
	s.cfg.RedisTiming.Hold = 600 * time.Millisecond
	port := freePort(t)
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{dbEnv("pra", redisRoute(port, true, ra, rb))}}))
	key := dbTrackerKey("pra", port)
	waitMaster(t, s, key, "")
	before := ra.accepted.Load() + rb.accepted.Load()
	c, r, err := redisDial(t, "127.0.0.1", port)
	must(t, err)
	start := time.Now()
	waitClosed(t, c, r, "a connection without a master")
	if d := time.Since(start); d < 500*time.Millisecond {
		t.Fatalf("closed after %v, before the hold", d)
	}
	if n := ra.accepted.Load() + rb.accepted.Load(); n != before {
		t.Fatalf("a replica got %d client connections", n-before)
	}
	// An election during the hold: the waiting connection goes to the new master.
	c2, r2, err := redisDial(t, "127.0.0.1", port)
	must(t, err)
	time.Sleep(100 * time.Millisecond)
	rb.role.Store("master")
	if l, err := redisCmd(c2, r2, "AUTH pw"); err != nil || l != "+OK" {
		t.Fatalf("auth after the election: %q %v", l, err)
	}
	if v, err := redisCmd(c2, r2, "WHOAMI"); err != nil || v != "b" {
		t.Fatalf("after the election: %q %v", v, err)
	}
}

// Isolation: the tracker of one environment's entry is never used for another environment.
func TestDatabaseGatewayRedisIsolation(t *testing.T) {
	ctx := context.Background()
	ra := newRoleRedis(t, "a", "master", "pw", probePass)
	rb := newRoleRedis(t, "b", "master", "pw", probePass)
	s := newRedisDBServer(t)
	port := freePort(t)
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{
		dbEnv("pra", redisRoute(port, true, ra)),
		dbEnv("prb", redisRoute(port, true, rb)),
	}}))
	waitMaster(t, s, dbTrackerKey("pra", port), ra.addr())
	waitMaster(t, s, dbTrackerKey("prb", port), rb.addr())
	for gw, want := range map[string]string{"127.0.0.1": "a", "::1": "b"} {
		c, r, err := redisDial(t, gw, port)
		must(t, err)
		if l, _ := redisCmd(c, r, "AUTH pw"); l != "+OK" {
			t.Fatalf("auth %q", l)
		}
		if v, _ := redisCmd(c, r, "WHOAMI"); v != want {
			t.Fatalf("%s landed on %q, want %q", gw, v, want)
		}
	}
	// prb unshared: its bridge has nothing, pra keeps its own.
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{dbEnv("pra", redisRoute(port, true, ra)), dbEnv("prb")}}))
	if _, _, err := redisDial(t, "::1", port); err == nil {
		t.Fatal("prb still reaches a gateway")
	}
}

// A member that is another node's loopback address is never probed.
func TestRedisProbeSpecSkipsForeignLoopback(t *testing.T) {
	p := newRedisProbe([]*agentpb.DatabaseBackend{
		{Addr: "127.0.0.1:6379", NodeId: "node2"},
		{Addr: "100.64.0.2:6379", NodeId: "node2"},
		{Addr: "127.0.0.1:6380", NodeId: "node1"},
	}, &agentpb.RedisProbe{User: probeUser, Password: probePass})
	sp := p.spec("node1", netip.AddrPort{})
	if len(sp.Members) != 2 || sp.Members[0].String() != "100.64.0.2:6379" || sp.Members[1].String() != "127.0.0.1:6380" {
		t.Fatalf("members %v", sp.Members)
	}
	if sp.Primary.String() != "100.64.0.2:6379" {
		t.Fatalf("primary %v", sp.Primary)
	}
}

func newMembersKVServer(t *testing.T) (*Server, int, int) {
	t.Helper()
	port, kvPort := freePort(t), freePort(t)
	d := &fakeDocker{nets: map[string]Net{
		"berth-enva": {Name: "berth-enva", Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
	}}
	s := New(Config{Port: port, KVPort: kvPort, Docker: d, NodeID: "node1", RedisTiming: fastProbes})
	t.Cleanup(s.Close)
	must(t, s.Reconcile(context.Background()))
	return s, port, kvPort
}

// The KV proxy and /v1/kv follow the master of a Valkey with several members.
func TestKVMembersFollowMaster(t *testing.T) {
	ctx := context.Background()
	ra := newRoleRedis(t, "a", "master", "pa", probePass)
	rb := newRoleRedis(t, "b", "slave", "pa", probePass)
	s, port, kvPort := newMembersKVServer(t)
	tok, _ := configdoc.NewToken()
	kv := &agentpb.EnvKV{Backend: ra.addr(), User: "env-enva", Password: "pa", Prefix: "e:enva:",
		Members: members("node1", ra, rb), Probe: &agentpb.RedisProbe{User: probeUser, Password: probePass}}
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, kv)}}))
	waitMaster(t, s, kvTrackerKey("enva"), ra.addr())
	httpGet := func() string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, "http://"+net.JoinHostPort("127.0.0.1", strconv.Itoa(port))+"/v1/kv/k", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		must(t, err)
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/kv: %d %s", res.StatusCode, b)
		}
		return string(b)
	}
	c, r, err := redisDial(t, "127.0.0.1", kvPort)
	must(t, err)
	if l, _ := redisCmd(c, r, "AUTH env-enva pa"); l != "+OK" {
		t.Fatalf("auth %q", l)
	}
	if v, _ := redisCmd(c, r, "WHOAMI"); v != "a" {
		t.Fatalf("proxy landed on %q", v)
	}
	if v := httpGet(); v != "a" {
		t.Fatalf("/v1/kv read %q", v)
	}
	// The panel pushes the new recorded primary after the failover: no second disconnect.
	ra.role.Store("slave")
	rb.role.Store("master")
	waitClosed(t, c, r, "the demoted master's KV session")
	waitMaster(t, s, kvTrackerKey("enva"), rb.addr())
	c2, r2, err := redisDial(t, "127.0.0.1", kvPort)
	must(t, err)
	if l, _ := redisCmd(c2, r2, "AUTH env-enva pa"); l != "+OK" {
		t.Fatalf("auth %q", l)
	}
	kv2 := &agentpb.EnvKV{Backend: rb.addr(), User: "env-enva", Password: "pa", Prefix: "e:enva:",
		Members: members("node1", rb, ra), Probe: &agentpb.RedisProbe{User: probeUser, Password: probePass}}
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, kv2)}}))
	if v, err := redisCmd(c2, r2, "WHOAMI"); err != nil || v != "b" {
		t.Fatalf("after the push: %q %v", v, err)
	}
	if v := httpGet(); v != "b" {
		t.Fatalf("/v1/kv read %q after the failover", v)
	}
	// KV turned off: connections close and the tracker stops.
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, nil)}}))
	waitClosed(t, c2, r2, "KV session after kv off")
	s.mu.RLock()
	n := len(s.trackers)
	s.mu.RUnlock()
	if n != 0 {
		t.Fatalf("%d trackers left", n)
	}
}

// The queue pool keys connections by the resolved master: after a demotion the next command
// dials the new master and the old master's idle connections are dropped.
func TestQueuePoolFollowsMaster(t *testing.T) {
	ctx := context.Background()
	ra := newRoleRedis(t, "a", "master", "pw-enva", probePass)
	rb := newRoleRedis(t, "b", "slave", "pw-enva", probePass)
	s, _, _ := newMembersKVServer(t)
	tok, _ := configdoc.NewToken()
	e := qEnv("enva", tok, ra.addr(), true, false)
	e.Queues.Members = members("node1", ra, rb)
	e.Queues.Probe = &agentpb.RedisProbe{User: probeUser, Password: probePass}
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{e}}))
	waitMaster(t, s, qTrackerKey("enva"), ra.addr())
	s.mu.RLock()
	q := s.envs["enva"].q
	s.mu.RUnlock()
	who := func() string {
		t.Helper()
		r, err := envExec{s, q}.Exec(ctx, valkey.Args("WHOAMI"))
		must(t, err)
		return string(r[0].GetStr())
	}
	if v := who(); v != "a" {
		t.Fatalf("pool used %q", v)
	}
	if v := who(); v != "a" || ra.accepted.Load() > 3 { // probes (one may reconnect) and one pooled client
		t.Fatalf("pool used %q; a accepted %d", v, ra.accepted.Load())
	}
	ra.role.Store("slave")
	rb.role.Store("master")
	waitMaster(t, s, qTrackerKey("enva"), rb.addr())
	if v := who(); v != "b" {
		t.Fatalf("after the demotion the pool used %q", v)
	}
	// Lost runs just after the new master becomes visible: give it a moment.
	deadline := time.Now().Add(2 * time.Second)
	for {
		kept := ""
		s.vpool.mu.Lock()
		for k := range s.vpool.idle {
			if k.backend == ra.addr() {
				kept = k.backend + "|" + k.user
			}
		}
		s.vpool.mu.Unlock()
		if kept == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle connections of the demoted master kept: %s", kept)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The dispatcher sees the entry as ready even before a backend is recorded.
	e.Queues.Backend = ""
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{e}}))
	waitMaster(t, s, qTrackerKey("enva"), rb.addr())
	s.mu.RLock()
	q = s.envs["enva"].q
	s.mu.RUnlock()
	if !q.ready() {
		t.Fatal("an entry with members is not ready")
	}
	if v := who(); v != "b" {
		t.Fatalf("without a recorded backend the pool used %q", v)
	}
}

func TestMembersValidation(t *testing.T) {
	ctx := context.Background()
	s, _, _ := newMembersKVServer(t)
	tok, _ := configdoc.NewToken()
	for name, m := range map[string]*agentpb.DatabaseBackend{
		"hostname": {Addr: "valkey:6379", NodeId: "node1"},
		"any":      {Addr: "0.0.0.0:6379", NodeId: "node1"},
		"no node":  {Addr: "100.64.0.2:6379"},
	} {
		kv := &agentpb.EnvKV{User: "u", Password: "p", Prefix: "e:enva:", Members: []*agentpb.DatabaseBackend{m}}
		if err := s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, kv)}}); err == nil {
			t.Errorf("kv %s: accepted", name)
		}
		e := qEnv("enva", tok, "", true, false)
		e.Queues = &agentpb.EnvQueues{User: "u", Password: "p", Prefix: "e:enva:", MessageKey: testKey, SigningSecret: "s",
			Members: []*agentpb.DatabaseBackend{m}}
		if err := s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{e}}); err == nil {
			t.Errorf("queues %s: accepted", name)
		}
	}
	both := dbEnv("enva", redisRoute(7310, true))
	both.Databases[0].WritablePrimaryOnly = true
	if err := validateDatabases(both); err == nil {
		t.Error("a MongoDB and Redis entry at once: accepted")
	}
}

// The panel lists the members in redis_members and only the recorded primary in backends (for
// agents that predate redis_members): the gateway follows the master among the members.
func TestDatabaseGatewayRedisMembersField(t *testing.T) {
	ctx := context.Background()
	ra := newRoleRedis(t, "a", "master", "pw", probePass)
	rb := newRoleRedis(t, "b", "slave", "pw", probePass)
	s := newRedisDBServer(t)
	port := freePort(t)
	d := redisRoute(port, true, rb) // backends: the recorded primary only (stale here: b)
	d.RedisMembers = members("node1", rb, ra)
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{dbEnv("pra", d)}}))
	waitMaster(t, s, dbTrackerKey("pra", port), ra.addr())
	c, r, err := redisDial(t, "127.0.0.1", port)
	must(t, err)
	if l, _ := redisCmd(c, r, "AUTH pw"); l != "+OK" {
		t.Fatalf("auth %q", l)
	}
	if v, _ := redisCmd(c, r, "WHOAMI"); v != "a" {
		t.Fatalf("landed on %q, not the master among redis_members", v)
	}
}

// A connection held for a master gives up as soon as its entry goes: the stopped tracker no
// longer waits, so the hold must not turn into a busy loop until it runs out (the client is
// closed with the entry, but the goroutine dialling for it kept spinning).
func TestDatabaseGatewayRedisHeldConnectionEndsWithEntry(t *testing.T) {
	ctx := context.Background()
	ra := newRoleRedis(t, "a", "slave", "pw", probePass)
	rb := newRoleRedis(t, "b", "slave", "pw", probePass)
	s := newRedisDBServer(t)
	s.cfg.RedisTiming.Hold = 5 * time.Second
	port := freePort(t)
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{dbEnv("pra", redisRoute(port, true, ra, rb))}}))
	waitMaster(t, s, dbTrackerKey("pra", port), "")
	c, r, err := redisDial(t, "127.0.0.1", port)
	must(t, err)
	defer c.Close()
	time.Sleep(100 * time.Millisecond) // held: no master
	if !strings.Contains(goroutines(), "connectMaster") {
		t.Fatal("the connection is not held for a master")
	}
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{dbEnv("pra")}}))
	waitClosed(t, c, r, "held connection of a removed entry")
	deadline := time.Now().Add(time.Second)
	for strings.Contains(goroutines(), "connectMaster") {
		if time.Now().After(deadline) {
			t.Fatal("still waiting for a master 1 s after the entry was removed (the hold is 5 s)")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func goroutines() string {
	buf := make([]byte, 1<<20)
	return string(buf[:runtime.Stack(buf, true)])
}
