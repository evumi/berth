//go:build docker

package netfwd

// Regression tests against real Redis and the old HAProxy proxy, on this host's Docker.
//
// Topology (all containers and networks labelled berth.test=1, named berth-fwdtest-reg-*):
//
//	"node B" = network db:  members m0 (master) and m1 (replicaof m0), each published on db's
//	                        gateway address (what a node does on its mesh address); the OLD
//	                        HAProxy Redis proxy (haproxyRedisTemplate, timeouts cut to 3 s),
//	                        published the same way.
//	"node A" = network app: the NEW forwarder runs in this test process (the agent runs in the
//	                        host network namespace too) and listens on app's gateway address;
//	                        client containers for the dead-peer case sit on app.
//
// The forwarder has two routes: "local" dials members at their container addresses (a member
// on the forwarder's own node, Config.Rewrite in production) and "remote" dials them at the
// published ports on db's gateway, so every packet of that leg crosses the host's routing and
// DNAT the way a mesh hop to another node does (minus WireGuard, which is the same for the old
// and the new path). Running the forwarder in a container of its own would add a hop the agent
// does not have; a docker:dind pair (eastwest_docker_test.go) would put both "nodes" on the same
// kernel and veth path as well, so it would not measure anything the published-port hop does
// not, and the in-process forwarder keeps the test to plain netfwd.New/Apply.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/tools/fwdbench/lab"
)

const (
	regPassword = "reg-pw-0c1d"
	regProbePW  = "reg-probe-pw-77"
	// oldTimeout replaces HAProxy's 1 h timeout client/server.
	oldTimeout = 3 * time.Second
)

var regTiming = Timing{
	KeepAliveIdle: time.Second, KeepAliveInterval: time.Second, KeepAliveCount: 2,
	UserTimeout: 4 * time.Second, ProbeInterval: 100 * time.Millisecond,
}

type regEnv struct {
	l      *lab.Lab
	db     lab.Net
	app    lab.Net
	cl     *lab.Cluster
	old    *lab.Ctr // HAProxy Redis proxy
	f      *Forwarder
	routes map[string]netip.AddrPort // route name -> listen address
}

func setupRegression(ctx context.Context, t *testing.T) *regEnv {
	t.Helper()
	l, err := lab.New(ctx, "reg")
	if err != nil {
		t.Skipf("docker: %v", err)
	}
	t.Cleanup(l.Close)
	for _, img := range []string{lab.RedisImage, "redis:7-alpine", lab.HAProxyImage} {
		if err := l.Pull(ctx, img); err != nil {
			t.Skip(err)
		}
	}
	e := &regEnv{l: l, routes: map[string]netip.AddrPort{}}
	if e.db, err = l.Network(ctx, "db"); err != nil {
		t.Fatal(err)
	}
	if e.app, err = l.Network(ctx, "app"); err != nil {
		t.Fatal(err)
	}
	if e.cl, err = l.StartCluster(ctx, e.db, "reg", 2, regPassword, regProbePW); err != nil {
		t.Fatal(err)
	}
	if e.old, err = l.StartRedisProxy(ctx, e.db, "proxy", e.cl, fmt.Sprintf("%ds", int(oldTimeout.Seconds())), 0, 0); err != nil {
		t.Fatal(err)
	}
	e.f = New(Config{Timing: regTiming})
	t.Cleanup(e.f.Close)
	var local, remote []netip.AddrPort
	for _, m := range e.cl.Members {
		local = append(local, m.Addr(6379))
		remote = append(remote, m.Published())
	}
	var specs []RouteSpec
	for name, members := range map[string][]netip.AddrPort{"local": local, "remote": remote} {
		ln := regFreeAddr(t, e.app.Gateway)
		e.routes[name] = ln
		specs = append(specs, RouteSpec{
			Key: "env|reg-" + name + "|6379", Env: "env", Listen: ln,
			Redis: &RedisSpec{Members: members, User: lab.ProbeUser, Password: regProbePW, Primary: members[0]},
		})
	}
	if err := e.f.Apply(specs); err != nil {
		t.Fatal(err)
	}
	for name, a := range e.routes {
		if err := lab.WaitRole(ctx, a.String(), regPassword, "master"); err != nil {
			t.Fatalf("route %s: %v", name, err)
		}
	}
	return e
}

func regFreeAddr(t *testing.T, ip netip.Addr) netip.AddrPort {
	t.Helper()
	ln, err := net.Listen("tcp", netip.AddrPortFrom(ip, 0).String())
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).AddrPort()
}

// regSubscriber opens a SUBSCRIBE ch session through addr.
func regSubscriber(ctx context.Context, t *testing.T, addr, ch string) *lab.Conn {
	t.Helper()
	c, err := lab.DialAuth(ctx, addr, regPassword, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.C.SetDeadline(time.Now().Add(2 * time.Second))
	v, err := c.Do("SUBSCRIBE", ch)
	if err != nil || len(v.Arr) != 3 || v.Arr[0].Str != "subscribe" {
		t.Fatalf("SUBSCRIBE via %s: %v %+v", addr, err, v)
	}
	_ = c.C.SetDeadline(time.Time{})
	return c
}

// regBlocker sends BLPOP key 0 through addr and leaves the reply unread.
func regBlocker(ctx context.Context, t *testing.T, addr, key string) *lab.Conn {
	t.Helper()
	c, err := lab.DialAuth(ctx, addr, regPassword, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.Send("BLPOP", key, "0"); err != nil {
		t.Fatal(err)
	}
	return c
}

// regClosedAfter reads c until it fails and returns how long that took and the error.
func regClosedAfter(c *lab.Conn, start time.Time, limit time.Duration) (time.Duration, error) {
	_ = c.C.SetReadDeadline(start.Add(limit))
	for {
		if _, err := c.Read(); err != nil {
			return time.Since(start), err
		}
	}
}

func regIsTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func TestRegressionDocker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	e := setupRegression(ctx, t)
	master := e.cl.Members[0]

	// (1) and (2) run side by side: the old proxy's idle timeout versus the forwarder.
	t.Run("Idle", func(t *testing.T) {
		t.Run("OldHAProxyDropsIdleSessions", func(t *testing.T) {
			t.Parallel()
			addr := e.old.Published().String()
			for name, open := range map[string]func() *lab.Conn{
				"SUBSCRIBE": func() *lab.Conn { return regSubscriber(ctx, t, addr, "old-ch") },
				"BLPOP":     func() *lab.Conn { return regBlocker(ctx, t, addr, "old-k") },
			} {
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					// On a loaded host HAProxy's 200 ms checks occasionally time out twice in a
					// row and close every session (shutdown-sessions) long before the idle
					// timeout; that is not what is measured here, so such an early close is retried.
					for attempt := 1; ; attempt++ {
						c := open()
						start := time.Now()
						d, err := regClosedAfter(c, start, 20*time.Second)
						t.Logf("old path: idle %s closed after %v (%v)", name, d.Round(10*time.Millisecond), err)
						if regIsTimeout(err) {
							t.Fatalf("old path: idle %s still open after 20s; expected EOF at ~%v", name, oldTimeout)
						}
						if d < oldTimeout-500*time.Millisecond && attempt < 3 {
							continue
						}
						if d < oldTimeout-500*time.Millisecond || d > oldTimeout+3*time.Second {
							t.Fatalf("old path: idle %s closed after %v, expected ~%v", name, d, oldTimeout)
						}
						return
					}
				})
			}
		})
		t.Run("ForwarderKeepsIdleSessions", func(t *testing.T) {
			t.Parallel()
			idle := 3*oldTimeout + time.Second
			type pair struct{ sub, blp *lab.Conn }
			ps := map[string]pair{}
			for name, a := range e.routes {
				ps[name] = pair{regSubscriber(ctx, t, a.String(), "new-ch-"+name), regBlocker(ctx, t, a.String(), "new-k-"+name)}
			}
			time.Sleep(idle)
			for name, p := range ps {
				if _, err := e.cl.Do(ctx, master, "PUBLISH", "new-ch-"+name, "hello"); err != nil {
					t.Fatal(err)
				}
				if _, err := e.cl.Do(ctx, master, "LPUSH", "new-k-"+name, "v"); err != nil {
					t.Fatal(err)
				}
				_ = p.sub.C.SetReadDeadline(time.Now().Add(3 * time.Second))
				v, err := p.sub.Read()
				if err != nil || len(v.Arr) != 3 || v.Arr[2].Str != "hello" {
					t.Errorf("route %s: subscriber idle for %v got %+v, %v; want the message", name, idle, v, err)
				}
				_ = p.blp.C.SetReadDeadline(time.Now().Add(3 * time.Second))
				v, err = p.blp.Read()
				if err != nil || len(v.Arr) != 2 || v.Arr[1].Str != "v" {
					t.Errorf("route %s: BLPOP idle for %v got %+v, %v; want the pushed value", name, idle, v, err)
				}
				t.Logf("new path (%s route): SUBSCRIBE and BLPOP 0 idle for %v, then received the PUBLISH and the LPUSH", name, idle)
			}
		})
	})

	// (3) A subscriber whose path disappears without a FIN: its client container is cut off
	// its network (the interface vanishes, nothing answers, nothing resets). One subscriber
	// stays idle (keepalive finds it), one keeps receiving publishes (TCP_USER_TIMEOUT finds it).
	t.Run("ForwarderReclaimsDeadSubscriber", func(t *testing.T) {
		addr := e.routes["remote"]
		chans := []string{"dead-idle", "dead-busy"}
		var ctrs []*lab.Ctr
		for _, ch := range chans {
			c, err := e.l.Run(ctx, lab.Spec{
				Name: "cli-" + ch, Image: "redis:7-alpine", Net: e.app,
				Cmd: []string{"redis-cli", "-h", addr.Addr().String(), "-p", fmt.Sprint(addr.Port()), "subscribe", ch},
				Env: []string{"REDISCLI_AUTH=" + regPassword},
			})
			if err != nil {
				t.Fatal(err)
			}
			ctrs = append(ctrs, c)
		}
		for _, ch := range chans {
			if err := lab.WaitFor(ctx, 15*time.Second, func() error {
				n, err := e.cl.NumSub(ctx, master, ch)
				if err == nil && n != 1 {
					err = fmt.Errorf("NUMSUB %s = %d", ch, n)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		for _, c := range ctrs {
			if err := e.l.Disconnect(ctx, e.app, c.ID); err != nil {
				t.Fatal(err)
			}
		}
		start := time.Now()
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(200 * time.Millisecond):
					_, _ = e.cl.Do(ctx, master, "PUBLISH", "dead-busy", "x")
				}
			}
		}()
		// keepalive: idle + intvl*cnt = 3 s, bounded by TCP_USER_TIMEOUT 4 s; data: 4 s.
		limit := regTiming.UserTimeout + 3*time.Second
		var wg sync.WaitGroup
		for _, ch := range chans {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := lab.WaitFor(ctx, limit, func() error {
					n, err := e.cl.NumSub(ctx, master, ch)
					if err == nil && n != 0 {
						err = fmt.Errorf("NUMSUB %s = %d", ch, n)
					}
					return err
				})
				if err != nil {
					t.Errorf("%s: subscriber not reclaimed within %v: %v", ch, limit, err)
					return
				}
				t.Logf("new path: %s subscriber cut without FIN; master dropped it after %v", ch, time.Since(start).Round(10*time.Millisecond))
			}()
		}
		wg.Wait()
	})

	// (4) FAILOVER: sessions on the old primary close within about a probe interval, and new
	// connections reach the new master.
	t.Run("ForwarderFollowsFailover", func(t *testing.T) {
		from, to := e.cl.Members[0], e.cl.Members[1]
		newID, err := e.cl.RunID(ctx, to)
		if err != nil {
			t.Fatal(err)
		}
		type sess struct {
			route string
			c     *lab.Conn
		}
		var ss []sess
		for name, a := range e.routes {
			ss = append(ss, sess{name, regSubscriber(ctx, t, a.String(), "fo-"+name)})
			ss = append(ss, sess{name, regBlocker(ctx, t, a.String(), "fo-k-"+name)})
		}
		start := time.Now()
		if err := e.cl.Failover(ctx, from, to); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for _, s := range ss {
			wg.Add(1)
			go func() {
				defer wg.Done()
				d, err := regClosedAfter(s.c, start, 5*time.Second)
				if regIsTimeout(err) {
					t.Errorf("route %s: session on the old primary still open after 5s", s.route)
					return
				}
				t.Logf("route %s: session on the old primary closed after %v", s.route, d.Round(time.Millisecond))
				if d > 1500*time.Millisecond {
					t.Errorf("route %s: closed after %v, want about a probe interval", s.route, d)
				}
			}()
		}
		for name, a := range e.routes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := lab.WaitFor(ctx, 10*time.Second, func() error {
					id, role, err := lab.RunIDVia(ctx, a.String(), regPassword, time.Second)
					if err == nil && (id != newID || role != "master") {
						err = fmt.Errorf("reached %s (%s)", id, role)
					}
					return err
				})
				if err != nil {
					t.Errorf("route %s: no connection to the new master: %v", name, err)
					return
				}
				t.Logf("route %s: first connection to the new master (ROLE master) after %v", name, time.Since(start).Round(time.Millisecond))
			}()
		}
		wg.Wait()
		if err := e.cl.WaitSettled(ctx, to); err != nil {
			t.Fatal(err)
		}
		for name, a := range e.routes {
			if role, err := lab.Role(ctx, a.String(), regPassword); err != nil || role != "master" {
				t.Errorf("route %s after failover: ROLE %q, %v", name, role, err)
			}
		}
	})
}
