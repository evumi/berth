package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/dataplane"
	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agent/vip"
	"github.com/evumi/berth/internal/agent/vipdns"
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
			ctx := t.Context()
			if err := Enroll(ctx, addr, "join-123", fingerprint(ca.cert.Raw), dir, "h1"); err != nil {
				t.Fatal(err)
			}
			events := make(chan *agentpb.ContainerEvent, 4)
			ep := &fakeForwarderProxies{on: on}
			go func() {
				_ = Run(ctx, Config{PanelAddr: addr, DataDir: dir, Version: "test",
					Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
					HeartbeatInterval: 30 * time.Millisecond, ReconnectMin: 20 * time.Millisecond, ReconnectMax: 100 * time.Millisecond,
				}, Deps{Runtime: &fakeRuntime{events: events}, Builder: fakeBuilder{}, MeshExec: noTailscale{}, EnvProxies: ep})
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

// A Podman node reports the forwarder like a Docker node: Hello.db_forwarder follows whether the
// east-west manager forwards, and the off reason (which the panel shows) is never the old
// "not available on Podman" text.
func TestHelloDBForwarderOnPodman(t *testing.T) {
	prev := forwarderOff.Load()
	t.Cleanup(func() { forwarderOff.Store(prev) })
	podman := Config{Engine: engine.Config{Kind: engine.Podman}}
	on := &agent{cfg: podman, envProxies: &fakeForwarderProxies{on: true}}
	if !on.dbForwarder() || on.dbForwarderOffReason() != "" {
		t.Fatalf("running forwarder: db_forwarder %v, reason %q", on.dbForwarder(), on.dbForwarderOffReason())
	}
	why := NotRootForwarder
	forwarderOff.Store(&why)
	off := &agent{cfg: podman, envProxies: &fakeForwarderProxies{}}
	if off.dbForwarder() || off.dbForwarderOffReason() != NotRootForwarder || strings.Contains(off.dbForwarderOffReason(), "Podman") {
		t.Fatalf("stopped forwarder: db_forwarder %v, reason %q", off.dbForwarder(), off.dbForwarderOffReason())
	}
}

func TestNewForwarderOffReasons(t *testing.T) {
	prev := forwarderHostPrefixes
	t.Cleanup(func() { forwarderHostPrefixes = prev })
	forwarderHostPrefixes = func() ([]netip.Prefix, error) { return nil, nil }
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
		}{name: "not root", cfg: Config{}, why: NotRootForwarder}, struct {
			name    string
			cfg     Config
			why     string
			wantErr bool
		}{name: "podman is not refused for its engine", cfg: Config{Engine: engine.Config{Kind: engine.Podman}, VIPRange: "192.0.2.0/24"}, why: NotRootForwarder})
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

// A Podman node has no forwarder but still serves database ingress listeners through the
// dataplane: newIngressDataplane connects to it and hands the manager its external routes only.
func TestNewIngressDataplane(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	prevEUID, prevSup := geteuid, dpSup.Load()
	t.Cleanup(func() { geteuid = prevEUID; dpSup.Store(prevSup); dpCtl.Store(nil) })

	t.Run("flag off", func(t *testing.T) {
		dpSup.Store(&dataplaneSup{log: log})
		if r, c, why := newIngressDataplane(t.Context(), Config{ForwarderOff: true}); r != nil || c != nil || !strings.Contains(why, "--forwarder off") {
			t.Fatalf("%v %v %q", r, c != nil, why)
		}
	})
	t.Run("not root", func(t *testing.T) {
		dpSup.Store(&dataplaneSup{log: log})
		geteuid = func() int { return 1000 }
		if r, c, why := newIngressDataplane(t.Context(), Config{}); r != nil || c != nil || why != NotRootForwarder {
			t.Fatalf("%v %v %q", r, c != nil, why)
		}
	})
	geteuid = func() int { return 0 }

	var srv *dataplane.Server
	serve := func(t *testing.T, cfg dataplane.ServerConfig) string {
		t.Helper()
		dir, err := os.MkdirTemp("", "dp") // Unix socket paths are short
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		sock := filepath.Join(dir, dataplane.SocketName)
		ln, err := dataplane.ListenSocket(sock)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Version, cfg.DNS = "test", vipdns.Config{Port: 1}
		srv = dataplane.NewServer(cfg)
		s := srv
		go func() { _ = s.Serve(ln) }()
		t.Cleanup(func() { _ = ln.Close(); s.Close() })
		dpSup.Store(&dataplaneSup{sup: &dataplane.Supervisor{Mode: dataplane.ModeSpawn, Socket: sock, DataDir: dir, Log: log}, socket: sock, log: log, dataDir: dir})
		return sock
	}

	t.Run("dataplane cannot serve", func(t *testing.T) {
		skipWithoutPeerCredentials(t)
		serve(t, dataplane.ServerConfig{NotReady: "DNS on port 53: in use"})
		if r, c, why := newIngressDataplane(t.Context(), Config{}); r != nil || c != nil || !strings.Contains(why, "DNS on port 53") {
			t.Fatalf("%v %v %q", r, c != nil, why)
		}
	})
	t.Run("serving", func(t *testing.T) {
		skipWithoutPeerCredentials(t)
		serve(t, dataplane.ServerConfig{})
		r, closeFn, why := newIngressDataplane(t.Context(), Config{})
		if r == nil || closeFn == nil || why != "" {
			t.Fatalf("%v %q", r, why)
		}
		t.Cleanup(closeFn)
		// The heartbeat reports the dataplane, and an empty external set is accepted.
		if st := dataplaneStatus(); st == nil || !st.GetUp() {
			t.Fatalf("dataplane status %v", st)
		}
		if err := r.Apply(nil); err != nil {
			t.Fatal(err)
		}
	})
	// A dataplane that outlived a Docker install of this data dir still serves its east-west
	// routes; the node (Podman now) never will, so they go, while the external listeners stay.
	t.Run("leftover routes are cleared", func(t *testing.T) {
		skipWithoutPeerCredentials(t)
		sock := serve(t, dataplane.ServerConfig{})
		old := dataplane.NewClient(dataplane.ClientConfig{Socket: sock, Log: log})
		if _, err := old.Connect(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(old.Close)
		free := func() netip.AddrPort {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			return netip.MustParseAddrPort(l.Addr().String())
		}
		be := netip.MustParseAddrPort("127.0.0.1:9")
		if err := old.ApplyRoutes([]netfwd.RouteSpec{{Key: "e|svc|5432", Listen: free(), Backends: []netip.AddrPort{be}}}); err != nil {
			t.Fatal(err)
		}
		cert, key := testCert(t)
		if err := old.ApplyExternal([]netfwd.RouteSpec{{Key: "ingress|svc|25432", Listen: free(), Backends: []netip.AddrPort{be},
			TLS: &netfwd.TLSSpec{CertPEM: cert, KeyPEM: key}}}); err != nil {
			t.Fatal(err)
		}
		if got := srv.RouteKeys(); len(got) != 2 {
			t.Fatalf("seeded routes: %v", got)
		}
		_, closeFn, why := newIngressDataplane(t.Context(), Config{})
		if closeFn == nil || why != "" {
			t.Fatalf("%q", why)
		}
		t.Cleanup(closeFn)
		if got := srv.RouteKeys(); len(got) != 1 || got[0] != "ingress|svc|25432" {
			t.Fatalf("after connecting: %v, want only the external listener", got)
		}
	})
}

// The dataplane's control socket checks SO_PEERCRED, which only Linux has.
func skipWithoutPeerCredentials(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the dataplane control socket is Linux only")
	}
}

func testCert(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "db.example.com"}, DNSNames: []string{"db.example.com"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalECPrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd})
}
