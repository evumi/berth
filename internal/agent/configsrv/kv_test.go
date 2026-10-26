package configsrv

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/configdoc"
)

// fakeValkey is a tiny RESP server: AUTH user pass, PING, GET, SET [EX n], DEL. Like Valkey's
// ACL, a user may only touch keys under its prefix (users maps user -> password, prefix).
type fakeValkey struct {
	ln    net.Listener
	users map[string][2]string
	mu    sync.Mutex
	data  map[string]string
	cmds  []string
	conns int
}

func newFakeValkey(t *testing.T, users map[string][2]string) *fakeValkey {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeValkey{ln: ln, users: users, data: map[string]string{}}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.conns++
			f.mu.Unlock()
			go f.serve(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeValkey) addr() string { return f.ln.Addr().String() }

func (f *fakeValkey) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	prefix := ""
	authed := false
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		var args []string
		if strings.HasPrefix(line, "*") {
			n, _ := strconv.Atoi(strings.TrimSpace(line[1:]))
			for range n {
				l, _ := r.ReadString('\n')
				size, _ := strconv.Atoi(strings.TrimSpace(l[1:]))
				buf := make([]byte, size+2)
				if _, err := io.ReadFull(r, buf); err != nil {
					return
				}
				args = append(args, string(buf[:size]))
			}
		} else {
			args = strings.Fields(line)
		}
		f.mu.Lock()
		f.cmds = append(f.cmds, strings.Join(args, " "))
		f.mu.Unlock()
		reply := func(s string) { _, _ = io.WriteString(c, s) }
		switch strings.ToUpper(args[0]) {
		case "PING":
			reply("+PONG\r\n")
			continue
		case "AUTH":
			u, ok := f.users[args[1]]
			if len(args) == 3 && ok && u[0] == args[2] {
				prefix, authed = u[1], true
				reply("+OK\r\n")
			} else {
				reply("-WRONGPASS invalid username-password pair\r\n")
			}
			continue
		}
		if !authed {
			reply("-NOAUTH Authentication required.\r\n")
			continue
		}
		if len(args) < 2 || !strings.HasPrefix(args[1], prefix) {
			reply("-NOPERM No permissions to access a key\r\n")
			continue
		}
		f.mu.Lock()
		switch strings.ToUpper(args[0]) {
		case "GET":
			if v, ok := f.data[args[1]]; ok {
				reply(fmt.Sprintf("$%d\r\n%s\r\n", len(v), v))
			} else {
				reply("$-1\r\n")
			}
		case "SET":
			if args[2] == "full" {
				reply("-OOM command not allowed when used memory > 'maxmemory'.\r\n")
				break
			}
			f.data[args[1]] = args[2]
			reply("+OK\r\n")
		case "DEL":
			_, ok := f.data[args[1]]
			delete(f.data, args[1])
			if ok {
				reply(":1\r\n")
			} else {
				reply(":0\r\n")
			}
		default:
			reply("-ERR unknown command\r\n")
		}
		f.mu.Unlock()
	}
}

func (f *fakeValkey) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cmds...)
}

func kvEnv(env, tok string, kv *agentpb.EnvKV) *agentpb.EnvConfig {
	e := envCfg(env, `{}`, 1, th(tok, time.Time{}))
	e.Kv = kv
	return e
}

func newKVServer(t *testing.T) (*Server, int, int) {
	t.Helper()
	port, kvPort := freePort(t), freePort(t)
	d := &fakeDocker{nets: map[string]Net{
		"berth-enva": {Name: "berth-enva", Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.2")}},
		"berth-envb": {Name: "berth-envb", Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.3")}},
		"berth-envc": {Name: "berth-envc", Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.4")}},
	}}
	s := New(Config{Port: port, KVPort: kvPort, Docker: d})
	t.Cleanup(s.Close)
	must(t, s.Reconcile(context.Background()))
	return s, port, kvPort
}

func TestKVProxy(t *testing.T) {
	ctx := context.Background()
	vk := newFakeValkey(t, map[string][2]string{"env-enva": {"pa", "e:enva:"}, "env-envb": {"pb", "e:envb:"}})
	s, _, kvPort := newKVServer(t)
	if got := s.KVURL("berth-enva"); got != "127.0.0.2:"+strconv.Itoa(kvPort) {
		t.Fatalf("KVURL %q", got)
	}
	if s.Status().GetKvPort() != int32(kvPort) {
		t.Fatal("Hello does not report the KV port")
	}
	ta, _ := configdoc.NewToken()
	tc, _ := configdoc.NewToken()
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{
		kvEnv("enva", ta, &agentpb.EnvKV{Backend: vk.addr(), User: "env-enva", Password: "pa", Prefix: "e:enva:"}),
		kvEnv("envc", tc, nil), // kv off for its project
	}}))
	dial := func(gw string) net.Conn {
		t.Helper()
		c, err := net.DialTimeout("tcp", net.JoinHostPort(gw, strconv.Itoa(kvPort)), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		return c
	}
	roundTrip := func(c net.Conn, cmd string) (string, error) {
		if _, err := io.WriteString(c, cmd+"\r\n"); err != nil {
			return "", err
		}
		return bufio.NewReader(c).ReadString('\n')
	}
	c := dial("127.0.0.2")
	if l, err := roundTrip(c, "PING"); err != nil || l != "+PONG\r\n" {
		t.Fatalf("through the proxy: %q %v", l, err)
	}
	// Environments without kv (or not cached at all) get their connection closed.
	for _, gw := range []string{"127.0.0.4", "127.0.0.3"} {
		if l, err := roundTrip(dial(gw), "PING"); err == nil {
			t.Fatalf("%s: proxied without kv: %q", gw, l)
		}
	}
	// Turning kv off (or a new backend) closes the proxied connections of the environment.
	must(t, s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", ta, nil)}}))
	if l, err := roundTrip(c, "PING"); err == nil {
		t.Fatalf("connection survived kv off: %q", l)
	}
	if l, err := roundTrip(dial("127.0.0.2"), "PING"); err == nil {
		t.Fatalf("new connection after kv off: %q", l)
	}
}

func TestKVEntryValidation(t *testing.T) {
	ctx := context.Background()
	s, _, _ := newKVServer(t)
	tok, _ := configdoc.NewToken()
	for name, kv := range map[string]*agentpb.EnvKV{
		"other prefix":     {Backend: "127.0.0.1:1", User: "u", Password: "p", Prefix: "e:envb:"},
		"no prefix":        {Backend: "127.0.0.1:1", User: "u", Password: "p"},
		"hostname backend": {Backend: "valkey:6379", User: "u", Password: "p", Prefix: "e:enva:"},
		"any address":      {Backend: "0.0.0.0:6379", User: "u", Password: "p", Prefix: "e:enva:"},
		"no user":          {Backend: "127.0.0.1:1", Password: "p", Prefix: "e:enva:"},
		"spaced user":      {Backend: "127.0.0.1:1", User: "a b", Password: "p", Prefix: "e:enva:"},
		"no password":      {Backend: "127.0.0.1:1", User: "u", Prefix: "e:enva:"},
	} {
		if err := s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, kv)}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// No backend yet (the Valkey is starting) is fine.
	must(t, s.Apply(ctx, &agentpb.SetConfig{Upsert: []*agentpb.EnvConfig{kvEnv("enva", tok, &agentpb.EnvKV{User: "u", Password: "p", Prefix: "e:enva:"})}}))
}

func TestKVHTTP(t *testing.T) {
	ctx := context.Background()
	vk := newFakeValkey(t, map[string][2]string{"env-enva": {"pa", "e:enva:"}, "env-envb": {"pb", "e:envb:"}})
	s, port, _ := newKVServer(t)
	ta, _ := configdoc.NewToken()
	tb, _ := configdoc.NewToken()
	tc, _ := configdoc.NewToken()
	must(t, s.Apply(ctx, &agentpb.SetConfig{Prune: true, Upsert: []*agentpb.EnvConfig{
		kvEnv("enva", ta, &agentpb.EnvKV{Backend: vk.addr(), User: "env-enva", Password: "pa", Prefix: "e:enva:"}),
		kvEnv("envb", tb, &agentpb.EnvKV{User: "env-envb", Password: "pb", Prefix: "e:envb:"}), // Valkey not running yet
		kvEnv("envc", tc, nil),
	}}))
	do := func(method, gw, tok, path, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://"+net.JoinHostPort(gw, strconv.Itoa(port))+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if c, b := do("PUT", "127.0.0.2", ta, "/v1/kv/user/1?ttl=60", "hello"); c != 204 {
		t.Fatalf("put: %d %s", c, b)
	}
	if c, b := do("GET", "127.0.0.2", ta, "/v1/kv/user/1", ""); c != 200 || b != "hello" {
		t.Fatalf("get: %d %s", c, b)
	}
	if c, _ := do("GET", "127.0.0.2", ta, "/v1/kv/nope", ""); c != 404 {
		t.Fatalf("missing key: %d", c)
	}
	if c, b := do("PUT", "127.0.0.2", ta, "/v1/kv/k", "full"); c != 507 || !strings.Contains(b, "kv_full") {
		t.Fatalf("OOM: %d %s", c, b)
	}
	if c, _ := do("PUT", "127.0.0.2", ta, "/v1/kv/k?ttl=0", "x"); c != 400 {
		t.Fatalf("bad ttl: %d", c)
	}
	// Another environment's token on A's bridge, and A's token on B's: refused.
	if c, _ := do("GET", "127.0.0.2", tb, "/v1/kv/user/1", ""); c != 401 {
		t.Fatalf("B's token on A: %d", c)
	}
	if c, _ := do("GET", "127.0.0.3", ta, "/v1/kv/user/1", ""); c != 401 {
		t.Fatalf("A's token on B: %d", c)
	}
	if c, _ := do("GET", "127.0.0.3", tb, "/v1/kv/user/1", ""); c != 503 {
		t.Fatalf("B before its Valkey runs: %d", c)
	}
	if c, b := do("GET", "127.0.0.4", tc, "/v1/kv/user/1", ""); c != 404 || !strings.Contains(b, "capability_disabled") {
		t.Fatalf("kv off: %d %s", c, b)
	}
	if c, _ := do("DELETE", "127.0.0.2", ta, "/v1/kv/user/1", ""); c != 204 {
		t.Fatalf("delete: %d", c)
	}
	if c, _ := do("POST", "127.0.0.2", ta, "/v1/kv/user/1", ""); c != 405 {
		t.Fatalf("post: %d", c)
	}
	if c, _ := do("GET", "127.0.0.2", "", "/v1/kv/x", ""); c != 401 {
		t.Fatalf("no token: %d", c)
	}
	var sawSetEX bool
	for _, cmd := range vk.commands() {
		if strings.HasPrefix(cmd, "SET ") && !strings.HasPrefix(cmd, "SET e:enva:") {
			t.Fatalf("a key outside the environment's prefix: %q", cmd)
		}
		sawSetEX = sawSetEX || cmd == "SET e:enva:user/1 hello EX 60"
		if strings.HasPrefix(cmd, "AUTH ") && cmd != "AUTH env-enva pa" {
			t.Fatalf("auth as %q", cmd)
		}
	}
	if !sawSetEX {
		t.Fatalf("commands %q", vk.commands())
	}
}
