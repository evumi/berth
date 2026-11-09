package agent

import (
	"context"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/vip"
	"github.com/evumi/berth/internal/agentpb"
)

// fakeForwarderProxies is an EnvProxies with the forwarder's optional methods.
type fakeForwarderProxies struct {
	on      bool
	changed atomic.Int32
}

func (f *fakeForwarderProxies) Apply(context.Context, *agentpb.ApplyEnvProxies) (*agentpb.EnvProxiesResult, string, error) {
	return &agentpb.EnvProxiesResult{}, "", nil
}
func (f *fakeForwarderProxies) Isolation() (bool, string) { return true, "" }
func (f *fakeForwarderProxies) Forwarder() bool           { return f.on }
func (f *fakeForwarderProxies) LegacyResolvers(context.Context) ([]*agentpb.LegacyResolverEnv, bool) {
	if !f.on {
		return nil, true
	}
	return []*agentpb.LegacyResolverEnv{{EnvId: "env_a", InstanceIds: []string{"ins_1"}, Containers: 2}}, true
}
func (f *fakeForwarderProxies) ContainersChanged() { f.changed.Add(1) }

func TestHelloHeartbeatForwarder(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(map[bool]string{true: "on", false: "off"}[on], func(t *testing.T) {
			ca := newTestCA(t)
			p := &fakePanel{t: t, ca: ca, lifetime: [2]time.Duration{-time.Hour, 30 * 24 * time.Hour},
				hellos: make(chan *agentpb.Hello, 10), sessions: make(chan *panelSession, 10)}
			addr := startPanel(t, p)
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := Enroll(ctx, addr, "join-123", fingerprint(ca.cert.Raw), dir, "h1"); err != nil {
				t.Fatal(err)
			}
			events := make(chan *agentpb.ContainerEvent, 4)
			ep := &fakeForwarderProxies{on: on}
			go func() {
				_ = Run(ctx, Config{PanelAddr: addr, DataDir: dir, Version: "test",
					Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
					HeartbeatInterval: 30 * time.Millisecond, ReconnectMin: 20 * time.Millisecond, ReconnectMax: 100 * time.Millisecond,
				}, Deps{Runtime: &fakeRuntime{events: events}, Builder: fakeBuilder{}, EnvProxies: ep})
			}()
			var hello *agentpb.Hello
			select {
			case hello = <-p.hellos:
			case <-time.After(10 * time.Second):
				t.Fatal("no Hello")
			}
			if hello.GetDbForwarder() != on {
				t.Fatalf("db_forwarder = %v", hello.GetDbForwarder())
			}
			s := <-p.sessions
			deadline := time.After(10 * time.Second)
			for {
				var m *agentpb.AgentMessage
				select {
				case m = <-s.in:
				case <-deadline:
					t.Fatal("no heartbeat")
				}
				hb := m.GetHeartbeat()
				if hb == nil {
					continue
				}
				lr := hb.GetLegacyResolvers()
				if on && (len(lr) != 1 || lr[0].GetEnvId() != "env_a" || lr[0].GetContainers() != 2 || lr[0].GetInstanceIds()[0] != "ins_1") {
					t.Fatalf("legacy_resolvers = %v", lr)
				}
				if !on && len(lr) != 0 {
					t.Fatalf("legacy_resolvers while off = %v", lr)
				}
				break
			}
			// Container start/die events drop the local backend map; health events do not.
			events <- &agentpb.ContainerEvent{InstanceId: "i1", Action: "health_status"}
			events <- &agentpb.ContainerEvent{InstanceId: "i1", Action: "die"}
			for i := 0; ep.changed.Load() != 1; i++ {
				if i > 500 {
					t.Fatalf("ContainersChanged calls = %d", ep.changed.Load())
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

func TestNewForwarderOffReasons(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cases := []struct {
		name    string
		cfg     Config
		why     string
		wantErr bool
	}{
		{name: "flag off", cfg: Config{ForwarderOff: true}, why: "disabled (--forwarder off)"},
		{name: "bad range", cfg: Config{VIPRange: "198.18.0.0"}, wantErr: true},
		{name: "range too wide", cfg: Config{VIPRange: "10.0.0.0/4"}, wantErr: true},
	}
	if os.Geteuid() != 0 {
		cases = append(cases, struct {
			name    string
			cfg     Config
			why     string
			wantErr bool
		}{name: "not root", cfg: Config{}, why: NotRootForwarder})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.cfg.DataDir, c.cfg.Logger = t.TempDir(), log
			f, closeFn, why, err := newForwarder(context.Background(), c.cfg)
			if (err != nil) != c.wantErr || f != nil || closeFn != nil || why != c.why {
				t.Fatalf("forward=%v why=%q err=%v", f, why, err)
			}
		})
	}
}

// The default range overlapping a network of the host (a TUN proxy's 198.18.0.1/16) turns the
// forwarder off instead of failing the agent's start; an explicit range still fails.
func TestNewForwarderDefaultRangeTakenByHost(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	prev := forwarderHostPrefixes
	t.Cleanup(func() { forwarderHostPrefixes = prev })
	forwarderHostPrefixes = func() ([]netip.Prefix, error) {
		return []netip.Prefix{netip.MustParsePrefix("198.18.0.1/16"), netip.MustParsePrefix("10.20.0.0/16")}, nil
	}
	for _, rng := range []string{"", vip.DefaultRange} {
		f, closeFn, why, err := newForwarder(context.Background(), Config{VIPRange: rng, DataDir: t.TempDir(), Logger: log})
		if err != nil || f != nil || closeFn != nil || !strings.Contains(why, "198.18.0.0/16") {
			t.Fatalf("range %q: forward=%v why=%q err=%v", rng, f, why, err)
		}
	}
	if _, _, _, err := newForwarder(context.Background(), Config{VIPRange: "10.20.0.0/24", DataDir: t.TempDir(), Logger: log}); err == nil {
		t.Fatal("an explicit range overlapping a host network was accepted")
	}
}

func TestVIPRangeConflict(t *testing.T) {
	ifaces := func() ([]netip.Prefix, error) {
		return []netip.Prefix{netip.MustParsePrefix("10.0.0.7/24"), netip.MustParsePrefix("172.17.0.1/16"), netip.MustParsePrefix("198.18.4.7/32")}, nil
	}
	for _, c := range []struct {
		rng string
		ok  bool
	}{
		{"198.18.0.0/15", true},  // the default; the forwarder's own /32 on berth-vip is fine
		{"100.64.0.0/16", false}, // inside the mesh
		{"10.0.0.0/16", false},   // a host network
		{"172.17.5.0/24", false}, // inside Docker's bridge
		{"192.0.2.0/24", true},
	} {
		err := vipRangeConflict(netip.MustParsePrefix(c.rng), ifaces)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", c.rng, err)
		}
	}
}
