package dbcontrol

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
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

// fakeRedis answers RESP commands on loopback: AUTH with the password, then reply(args).
type fakeRedis struct {
	mu   sync.Mutex
	cmds [][]string
	addr string
}

func newFakeRedis(t *testing.T, password string, reply func(args []string) string) *fakeRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	f := &fakeRedis{addr: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					args, err := readCommand(br)
					if err != nil {
						return
					}
					f.mu.Lock()
					f.cmds = append(f.cmds, args)
					f.mu.Unlock()
					out := ""
					if strings.EqualFold(args[0], "AUTH") {
						out = "+OK\r\n"
						if args[len(args)-1] != password {
							out = "-WRONGPASS invalid password\r\n"
						}
					} else {
						out = reply(args)
					}
					if out == "" {
						continue // never answers: the deadline must end the call
					}
					if _, err := io.WriteString(c, out); err != nil {
						return
					}
				}
			}()
		}
	}()
	return f
}

func readCommand(br *bufio.Reader) ([]string, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	n, _ := strconv.Atoi(strings.TrimSpace(line[1:]))
	args := make([]string, 0, n)
	for range n {
		if _, err := br.ReadString('\n'); err != nil { // $len
			return nil, err
		}
		v, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		args = append(args, strings.TrimSuffix(v, "\r\n"))
	}
	return args, nil
}

func memberWithBackend(t *testing.T, addr string) container.InspectResponse {
	t.Helper()
	ap := netip.MustParseAddrPort(addr)
	port, _ := network.PortFrom(6379, network.TCP)
	return container.InspectResponse{NetworkSettings: &container.NetworkSettings{Ports: network.PortMap{
		port: {{HostIP: ap.Addr(), HostPort: strconv.Itoa(int(ap.Port()))}},
	}}}
}

func bulk(s string) string { return "$" + strconv.Itoa(len(s)) + "\r\n" + s + "\r\n" }

// Redis member steps go over RESP to the member's backend binding, so no client runs in a
// container whose redis-server PID 1 would keep BusyBox timeout's watcher as a zombie.
func TestRedisStepsUseRESPInsteadOfExec(t *testing.T) {
	const pw = "s3cret"
	f := newFakeRedis(t, pw, func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "INFO":
			return bulk("# Replication\r\nrole:slave\r\nmaster_link_status:up\r\nslave_repl_offset:42\r\n")
		case "ACL", "REPLICAOF":
			return "+OK\r\n"
		case "FAILOVER":
			return "-ERR FAILOVER is not possible\r\n"
		case "SLOW":
			return ""
		}
		return "-ERR unknown\r\n"
	})
	ins := memberWithBackend(t, f.addr)
	r := &Runner{} // no Docker client: an exec would panic
	env := map[string]string{"REDIS_PASSWORD": pw}
	ctx := context.Background()

	p, err := planRedis(&agentpb.DatabaseControl{Kind: "redis", Op: "status"}, env)
	if err != nil {
		t.Fatal(err)
	}
	out, err := r.run(ctx, "ctr", ins, env, p.steps[0])
	if err != nil {
		t.Fatal(err)
	}
	if res, err := p.parse(out); err != nil || res.GetRole() != "replica" || !res.GetReady() || res.GetPosition() != "42" {
		t.Fatalf("status %+v %v", res, err)
	}

	p, _ = planRedis(&agentpb.DatabaseControl{Kind: "redis", Op: "probe_user"}, env)
	s := p.steps[0]
	if out, err = r.run(ctx, "ctr", ins, env, s); err != nil || s.check(out) != nil {
		t.Fatalf("probe_user: %q %v", out, err)
	}

	p, _ = planRedis(&agentpb.DatabaseControl{Kind: "redis", Op: "handover", Target: "rd--m1"}, env)
	if _, err = r.run(ctx, "ctr", ins, env, p.steps[0]); err == nil || strings.Contains(err.Error(), "FAILOVER") {
		t.Fatalf("an error reply must fail without its text, got %v", err)
	}

	slow := redisCLI(env, 300*time.Millisecond, "SLOW")
	start := time.Now()
	if _, err = r.run(ctx, "ctr", ins, env, slow); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("an unanswered command took %s: %v", time.Since(start), err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cmds {
		if strings.EqualFold(c[0], "AUTH") && c[len(c)-1] != pw {
			t.Errorf("AUTH with %q", c)
		}
	}
}

// Without a backend binding the step falls back to the client in the container.
func TestRedisBackendNeedsASpecificBinding(t *testing.T) {
	port, _ := network.PortFrom(6379, network.TCP)
	for _, ins := range []container.InspectResponse{
		{},
		{NetworkSettings: &container.NetworkSettings{Ports: network.PortMap{port: {{HostIP: netip.IPv4Unspecified(), HostPort: "31000"}}}}},
	} {
		if got := redisBackend(ins); got != "" {
			t.Errorf("redisBackend = %q, want none", got)
		}
	}
	if got := redisBackend(memberWithBackend(t, "100.64.0.7:31000")); got != "100.64.0.7:31000" {
		t.Errorf("redisBackend = %q", got)
	}
}
