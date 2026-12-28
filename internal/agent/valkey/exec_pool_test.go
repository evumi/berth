package valkey

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

type fakeInspector struct {
	mu      sync.Mutex
	resp    container.InspectResponse
	inspect int
}

func (f *fakeInspector) ContainerInspect(_ context.Context, _ string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inspect++
	return client.ContainerInspectResult{Container: f.resp}, nil
}

func startPoolValkeyServer(t *testing.T, password string, failCmd string) (string, *atomic.Int32, *atomic.Int32, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var accepts atomic.Int32
	var auths atomic.Int32
	done := make(chan struct{})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				select {
				case <-done:
					return
				default:
					return
				}
			}
			accepts.Add(1)
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				for {
					cmd, err := readCommand(r)
					if err != nil {
						return
					}
					if len(cmd) == 0 {
						return
					}
					switch cmd[0] {
					case "AUTH":
						auths.Add(1)
						if len(cmd) >= 2 && cmd[len(cmd)-1] == password {
							_, _ = io.WriteString(conn, "+OK\r\n")
						} else {
							_, _ = io.WriteString(conn, "-WRONGPASS bad\r\n")
						}
					case failCmd:
						// Abruptly close the connection to simulate a broken socket.
						return
					default:
						_, _ = io.WriteString(conn, "+PONG\r\n")
					}
				}
			}(c)
		}
	}()
	cleanup := func() {
		close(done)
		_ = ln.Close()
	}
	t.Cleanup(cleanup)
	return ln.Addr().String(), &accepts, &auths, cleanup
}

func inspectForAddr(addr, pw string) container.InspectResponse {
	_, portStr, _ := net.SplitHostPort(addr)
	port, _ := network.PortFrom(Port, network.TCP)
	return container.InspectResponse{
		Config: &container.Config{
			Labels: map[string]string{LabelInstance: "ins_pool", LabelPlatform: Platform},
			Env:    []string{PasswordEnv + "=" + pw},
		},
		State: &container.State{Running: true},
		NetworkSettings: &container.NetworkSettings{
			Ports: network.PortMap{port: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: portStr}}},
		},
	}
}

func pingReq(ctr string, cmd string) *agentpb.ValkeyExec {
	return &agentpb.ValkeyExec{
		ContainerId: ctr,
		Commands:    []*agentpb.ValkeyCommand{{Args: [][]byte{[]byte(cmd)}}},
	}
}

func TestRunnerConnectionPoolReuseTTLAndEviction(t *testing.T) {
	addr, accepts, auths, _ := startPoolValkeyServer(t, "secret-pw", "DROP")
	ins := &fakeInspector{resp: inspectForAddr(addr, "secret-pw")}
	now := time.Unix(1700000000, 0)
	r := &Runner{Docker: ins, now: func() time.Time { return now }}
	t.Cleanup(r.Close)

	ctx := context.Background()
	for range 5 {
		res, err := r.Exec(ctx, pingReq("ctr-1", "PING"))
		if err != nil || string(res.GetReplies()[0].GetStr()) != "PONG" {
			t.Fatalf("exec failed: res=%v err=%v", res, err)
		}
	}
	if accepts.Load() != 1 || auths.Load() != 1 {
		t.Fatalf("expected 1 TCP dial and 1 AUTH across 5 sequential requests, got accepts=%d auths=%d", accepts.Load(), auths.Load())
	}

	// Advancing past the 30s idle TTL must evict the idle connection and dial a fresh one.
	now = now.Add(poolIdleTTL + time.Second)
	res, err := r.Exec(ctx, pingReq("ctr-1", "PING"))
	if err != nil || string(res.GetReplies()[0].GetStr()) != "PONG" {
		t.Fatalf("post-TTL exec failed: res=%v err=%v", res, err)
	}
	if accepts.Load() != 2 || auths.Load() != 2 {
		t.Fatalf("expected fresh dial after TTL expiry, got accepts=%d auths=%d", accepts.Load(), auths.Load())
	}

	// An error on a pooled connection evicts it; the next request dials a fresh connection.
	if _, err := r.Exec(ctx, pingReq("ctr-1", "DROP")); err == nil {
		t.Fatal("expected error from DROP")
	}
	res, err = r.Exec(ctx, pingReq("ctr-1", "PING"))
	if err != nil || string(res.GetReplies()[0].GetStr()) != "PONG" {
		t.Fatalf("post-error exec failed: res=%v err=%v", res, err)
	}
	if accepts.Load() != 3 || auths.Load() != 3 {
		t.Fatalf("expected fresh dial after error eviction, got accepts=%d auths=%d", accepts.Load(), auths.Load())
	}
}

func TestRunnerConnectionPoolMaxIdleCap(t *testing.T) {
	addr, accepts, _, _ := startPoolValkeyServer(t, "pw2", "DROP")
	ins := &fakeInspector{resp: inspectForAddr(addr, "pw2")}
	r := &Runner{Docker: ins}
	t.Cleanup(r.Close)

	// Run 8 concurrent requests; pool must cap idle connections to poolMaxIdlePerContainer (4).
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := r.Exec(context.Background(), pingReq("ctr-cap", "PING-"+strconv.Itoa(i)))
			if err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	r.mu.Lock()
	idle := len(r.pool["ctr-cap"])
	r.mu.Unlock()
	if idle > poolMaxIdlePerContainer || idle == 0 {
		t.Fatalf("idle connections = %d, want 1..%d (accepts=%d)", idle, poolMaxIdlePerContainer, accepts.Load())
	}
}
