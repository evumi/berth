package eastwest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agentpb"
	"google.golang.org/protobuf/proto"
)

func ingressCert(t *testing.T, host string, notAfter time.Time) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalECPrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd})
}

func pgListener(id string, port int32, cert, key []byte, cidrs ...string) *agentpb.DBIngressListener {
	return &agentpb.DBIngressListener{Id: id, Kind: "postgres", Port: port, AllowCidrs: cidrs, CertPem: cert, KeyPem: key,
		Backends: []string{"100.64.0.3:32010", "100.64.0.4:32010"}, Host: "acme-pg.db.example.com"}
}

func redisListener(id string, port int32, cert, key []byte, cidrs ...string) *agentpb.DBIngressListener {
	return &agentpb.DBIngressListener{Id: id, Kind: "redis", Port: port, AllowCidrs: cidrs, CertPem: cert, KeyPem: key, Host: "acme-cache.db.example.com",
		Redis: &agentpb.RedisRoute{Members: []string{"100.64.0.3:32011", "100.64.0.4:32011"}, Primary: "100.64.0.3:32011",
			Probe: &agentpb.RedisProbe{User: probeUser, Password: "s3cret-probe"}}}
}

func ingressHarness(t *testing.T) (*fwdHarness, *fakeRoutes) {
	t.Helper()
	h := newFwdHarness(t, DefaultReplaceGrace)
	ext := &fakeRoutes{}
	h.m.cfg.Forward.External = ext
	h.m.Init(context.Background())
	return h, ext
}

func TestIngressApplyServesListenersWithAllowlist(t *testing.T) {
	ctx := context.Background()
	h, ext := ingressHarness(t)
	cert, key := ingressCert(t, "acme-pg.db.example.com", time.Now().Add(time.Hour))
	pg := pgListener("svc_pg", 25432, cert, key, "203.0.113.0/24", "2001:db8::/32")
	rd := redisListener("svc_rd", 26380, cert, key)
	st, err := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "1", Listeners: []*agentpb.DBIngressListener{pg, rd}})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.GetListeners()) != 2 {
		t.Fatalf("status %v", st)
	}
	got := ext.byKey()
	p, ok := got["ingress|svc_pg|25432"]
	if !ok || p.Listen.String() != "[::]:25432" || p.TLS == nil || !p.TLS.Postgres || len(p.Backends) != 2 || p.Redis != nil {
		t.Fatalf("postgres route %+v", p)
	}
	r, ok := got["ingress|svc_rd|26380"]
	if !ok || r.TLS == nil || r.TLS.Postgres || r.Redis == nil || len(r.Redis.Members) != 2 || r.Redis.Password != "s3cret-probe" {
		t.Fatalf("redis route %+v", r)
	}
	// The allowlist is checked on the client's address in INPUT, for both families, and the
	// open port accepts everything from outside Berth's bridges.
	v4 := restored(h.fe, "iptables-restore")
	for _, want := range []string{
		"-A BERTH-EXTERNAL-INPUT -s 203.0.113.0/24 ! -i lo -p tcp --dport 25432 -j ACCEPT",
		"-A BERTH-EXTERNAL-INPUT ! -i lo -p tcp --dport 25432 -j DROP",
		"-A BERTH-EXTERNAL-INPUT ! -i lo -p tcp --dport 26380 -j ACCEPT",
	} {
		if !strings.Contains(v4, want) {
			t.Fatalf("missing %q in\n%s", want, v4)
		}
	}
	if v6 := restored(h.fe, "ip6tables-restore"); !strings.Contains(v6, "-A BERTH-EXTERNAL-INPUT -s 2001:db8::/32 ! -i lo -p tcp --dport 25432 -j ACCEPT") {
		t.Fatalf("IPv6 rules:\n%s", v6)
	}
	// Listening, not serving: no end-to-end check has passed yet.
	for _, l := range st.GetListeners() {
		if l.GetState() != IngressListening {
			t.Fatalf("listener %s is %s before any check", l.GetId(), l.GetState())
		}
	}
	// Keys and probe passwords never reach the state files.
	for _, f := range []string{h.m.ingressFile()} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "EC PRIVATE KEY") || strings.Contains(string(b), "s3cret-probe") {
			t.Fatalf("secrets in %s", f)
		}
	}
	// A restarted agent restores the listeners (without keys) and the dataplane keeps serving.
	h2 := h.build(DefaultReplaceGrace)
	ext2 := &fakeRoutes{}
	h2.cfg.Forward.External = ext2
	h2.Init(ctx)
	if len(ext2.byKey()) != 2 {
		t.Fatalf("restart lost the ingress routes: %v", ext2.byKey())
	}
	if k := ext2.byKey()["ingress|svc_pg|25432"]; len(k.TLS.KeyPEM) != 0 {
		t.Fatal("key restored from disk")
	}
}

func TestIngressStaleVersionAndValidation(t *testing.T) {
	ctx := context.Background()
	h, ext := ingressHarness(t)
	cert, key := ingressCert(t, "h", time.Now().Add(time.Hour))
	if _, err := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "5", Listeners: []*agentpb.DBIngressListener{pgListener("a", 25432, cert, key)}}); err != nil {
		t.Fatal(err)
	}
	st, err := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "4", Listeners: nil})
	if err != nil || st.GetVersion() != "5" || len(ext.byKey()) != 1 {
		t.Fatalf("stale set applied: %v %v %v", st, err, ext.byKey())
	}
	bad := map[string]*agentpb.DBIngressListener{
		"reserved port":   pgListener("a", 80, cert, key),
		"ephemeral port":  pgListener("a", 40000, cert, key),
		"bad cidr":        pgListener("a", 25432, cert, key, "10.0.0.1/8"),
		"no backends":     {Id: "a", Kind: "postgres", Port: 25432},
		"unspecified":     {Id: "a", Kind: "postgres", Port: 25432, Backends: []string{"0.0.0.0:5432"}},
		"unknown kind":    {Id: "a", Kind: "mysql", Port: 25432, Backends: []string{"10.0.0.1:1"}},
		"no redis member": {Id: "a", Kind: "redis", Port: 25432},
		"empty id":        pgListener("", 25432, cert, key),
	}
	for name, l := range bad {
		if _, err := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "9", Listeners: []*agentpb.DBIngressListener{l}}); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "9", Listeners: []*agentpb.DBIngressListener{pgListener("a", 25432, cert, key), pgListener("b", 25432, cert, key)}}); err == nil {
		t.Error("duplicate port accepted")
	}
	if len(ext.byKey()) != 1 {
		t.Fatalf("a refused set changed the listeners: %v", ext.byKey())
	}
}

// Revocation fails closed: a closed listener is not served and its port drops every source; a
// listener removed from the set closes before its rule goes.
func TestIngressClosedAndRemoved(t *testing.T) {
	ctx := context.Background()
	h, ext := ingressHarness(t)
	cert, key := ingressCert(t, "h", time.Now().Add(time.Hour))
	pg := pgListener("a", 25432, cert, key, "203.0.113.0/24")
	if _, err := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "1", Listeners: []*agentpb.DBIngressListener{pg}}); err != nil {
		t.Fatal(err)
	}
	pg.Closed = true
	st, err := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "2", Listeners: []*agentpb.DBIngressListener{pg}})
	if err != nil {
		t.Fatal(err)
	}
	if len(ext.byKey()) != 0 || st.GetListeners()[0].GetState() != IngressClosed {
		t.Fatalf("closed listener served: %v %v", ext.byKey(), st)
	}
	v4 := restored(h.fe, "iptables-restore")
	if !strings.Contains(v4, "! -i lo -p tcp --dport 25432 -j DROP") || strings.Contains(v4, "--dport 25432 -j ACCEPT") {
		t.Fatalf("closed port rules:\n%s", v4)
	}
	// Removed: no route; the rule disappears with the next reconcile.
	pg.Closed = false
	if _, err := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "3", Listeners: []*agentpb.DBIngressListener{pg}}); err != nil {
		t.Fatal(err)
	}
	var spawned []func()
	h.m.spawn = func(f func()) { spawned = append(spawned, f) }
	if _, err := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "4"}); err != nil {
		t.Fatal(err)
	}
	if len(ext.byKey()) != 0 {
		t.Fatal("removed listener still served")
	}
	if v4 := restored(h.fe, "iptables-restore"); !strings.Contains(v4, "--dport 25432 -j DROP") {
		t.Fatalf("the rule went before the listener closed:\n%s", v4)
	}
	for _, f := range spawned {
		f()
	}
	if v4 := restored(h.fe, "iptables-restore"); strings.Contains(v4, "25432") {
		t.Fatalf("rule left:\n%s", v4)
	}
}

// A restricted listener is withheld, not opened, while the allowlist cannot be enforced.
func TestIngressWithheldWithoutEnforcement(t *testing.T) {
	ctx := context.Background()
	h, ext := ingressHarness(t)
	h.fe.mu.Lock()
	h.fe.fail = func(cmd string) bool { return strings.HasPrefix(cmd, "iptables-restore") }
	h.fe.mu.Unlock()
	cert, key := ingressCert(t, "h", time.Now().Add(time.Hour))
	st, _ := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "1", Listeners: []*agentpb.DBIngressListener{pgListener("a", 25432, cert, key, "203.0.113.0/24")}})
	if len(ext.byKey()) != 0 {
		t.Fatalf("a restricted listener opened without its rules: %v", ext.byKey())
	}
	if l := st.GetListeners()[0]; l.GetState() != IngressWithheld || l.GetReason() != "allowlist_not_enforced" {
		t.Fatalf("status %v", l)
	}
}

// A pass that fails before the rules are written (host addresses, proxy list) must not leave
// the allowlists marked enforced: a new restricted listener stays closed until a pass succeeds.
func TestIngressWithheldWhenRulesPassFailsEarly(t *testing.T) {
	ctx := context.Background()
	cert, key := ingressCert(t, "h", time.Now().Add(time.Hour))
	for _, tt := range []struct {
		name string
		fail func(h *fwdHarness)
	}{
		{"host addresses", func(h *fwdHarness) {
			h.m.cfg.HostAddrs = func() ([]netip.Addr, error) { return nil, errors.New("no addresses") }
		}},
		{"list proxies", func(h *fwdHarness) {
			// The first listing is the reconcile's own; the one isolateLocked makes fails.
			h.fd.listHook = func(call int) error {
				if call == 2 {
					return errors.New("docker gone")
				}
				return nil
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, ext := ingressHarness(t)
			if _, err := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "1",
				Listeners: []*agentpb.DBIngressListener{pgListener("a", 25432, cert, key, "203.0.113.0/24")}}); err != nil {
				t.Fatal(err)
			}
			if ok, _, _ := h.m.ExternalAllowlist(); !ok || len(ext.byKey()) != 1 {
				t.Fatalf("first pass: enforced=%v routes=%v", ok, ext.byKey())
			}
			tt.fail(h)
			st, _ := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "2",
				Listeners: []*agentpb.DBIngressListener{
					pgListener("a", 25432, cert, key, "203.0.113.0/24"),
					pgListener("b", 25433, cert, key, "198.51.100.0/24")}})
			if ok, why, _ := h.m.ExternalAllowlist(); ok || why == "" {
				t.Fatalf("allowlist reported enforced after a failed pass (why=%q)", why)
			}
			if _, served := ext.byKey()["ingress|b|25433"]; served {
				t.Fatalf("a new restricted listener opened without its rules: %v", ext.byKey())
			}
			if _, served := ext.byKey()["ingress|a|25432"]; !served {
				t.Fatal("an already served listener was closed")
			}
			for _, l := range st.GetListeners() {
				if l.GetId() == "b" && (l.GetState() != IngressWithheld || l.GetReason() != "allowlist_not_enforced") {
					t.Fatalf("status %v", l)
				}
			}
		})
	}
}

// --- end-to-end check ---

type ingressRig struct {
	addr   string
	l      *agentpb.DBIngressListener
	cancel func()
}

// probeRig serves a real netfwd TLS route (as the dataplane does) in front of backend.
func probeRig(t *testing.T, kind string, backend netip.AddrPort, notAfter time.Time) ingressRig {
	t.Helper()
	cert, key := ingressCert(t, "acme.db.example.com", notAfter)
	f := netfwd.New(netfwd.Config{})
	t.Cleanup(f.Close)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listen := netip.MustParseAddrPort(ln.Addr().String())
	_ = ln.Close()
	if err := f.Apply([]netfwd.RouteSpec{{Key: "k", Listen: listen, Backends: []netip.AddrPort{backend},
		TLS: &netfwd.TLSSpec{CertPEM: cert, KeyPEM: key, Postgres: kind == "postgres"}}}); err != nil {
		t.Fatal(err)
	}
	return ingressRig{addr: listen.String(), l: &agentpb.DBIngressListener{Id: "a", Kind: kind, Port: int32(listen.Port()), CertPem: cert, Host: "acme.db.example.com"}}
}

// tcpServer accepts connections; reply (if any) is written after the client's first bytes.
func tcpServer(t *testing.T, reply string) netip.AddrPort {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if reply == "" {
					_, _ = io.Copy(io.Discard, c)
					return
				}
				b := make([]byte, 64)
				if _, err := c.Read(b); err == nil {
					_, _ = c.Write([]byte(reply))
				}
			}()
		}
	}()
	return netip.MustParseAddrPort(ln.Addr().String())
}

func TestProbeIngress(t *testing.T) {
	ctx := context.Background()
	soon := time.Now().Add(time.Hour)
	t.Run("postgres serving", func(t *testing.T) {
		r := probeRig(t, "postgres", tcpServer(t, ""), soon)
		if err := probeIngress(ctx, r.addr, r.l); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("redis serving", func(t *testing.T) {
		r := probeRig(t, "redis", tcpServer(t, "-NOAUTH Authentication required.\r\n"), soon)
		if err := probeIngress(ctx, r.addr, r.l); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("postgres backend down", func(t *testing.T) {
		dead := netip.MustParseAddrPort("127.0.0.1:" + strconv.Itoa(freePort(t)))
		r := probeRig(t, "postgres", dead, soon)
		if err := probeIngress(ctx, r.addr, r.l); probeReason(err) != "backend_unreachable" {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("redis backend silent", func(t *testing.T) {
		r := probeRig(t, "redis", tcpServer(t, ""), soon)
		cctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer cancel()
		if err := probeIngress(cctx, r.addr, r.l); err == nil {
			t.Fatal("a backend that never answered passed")
		}
	})
	t.Run("another certificate", func(t *testing.T) {
		r := probeRig(t, "postgres", tcpServer(t, ""), soon)
		other, _ := ingressCert(t, "x", soon)
		r.l.CertPem = other
		if err := probeIngress(ctx, r.addr, r.l); probeReason(err) != "tls_failed" {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("expired certificate", func(t *testing.T) {
		r := probeRig(t, "postgres", tcpServer(t, ""), time.Now().Add(-time.Minute))
		if err := probeIngress(ctx, r.addr, r.l); probeReason(err) != "certificate_expired" {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("postgres listener without negotiation", func(t *testing.T) {
		// A generic TLS listener (a stale dataplane) does not answer the SSLRequest with 'S'.
		r := probeRig(t, "redis", tcpServer(t, ""), soon)
		r.l.Kind = "postgres"
		if err := probeIngress(ctx, r.addr, r.l); probeReason(err) != "negotiation_failed" {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("nothing listening", func(t *testing.T) {
		l := &agentpb.DBIngressListener{Id: "a", Kind: "postgres", Port: 1}
		if err := probeIngress(ctx, "127.0.0.1:"+strconv.Itoa(freePort(t)), l); probeReason(err) != "listener_unreachable" {
			t.Fatalf("err %v", err)
		}
	})
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// A check that passed marks the listener serving; a changed listener invalidates it.
func TestIngressStatusFollowsProbe(t *testing.T) {
	ctx := context.Background()
	h, _ := ingressHarness(t)
	soon := time.Now().Add(time.Hour)
	rig := probeRig(t, "postgres", tcpServer(t, ""), soon)
	// The agent's own listener is the netfwd rig: point the manager's check at it.
	h.m.cfg.IngressProbeAddr = func(*agentpb.DBIngressListener) string { return rig.addr }
	l := rig.l
	l.Port = 25432
	l.Backends = []string{"100.64.0.3:32010"}
	l.KeyPem = []byte("k")
	st, _ := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "1", Listeners: []*agentpb.DBIngressListener{l}})
	if st.GetListeners()[0].GetState() != IngressListening {
		t.Fatalf("state %v", st)
	}
	h.m.ProbeIngress(ctx)
	got := h.m.DBIngressStatus().GetListeners()[0]
	if got.GetState() != IngressServing || got.GetServingSinceUnix() == 0 {
		t.Fatalf("after a passing check: %v", got)
	}
	// A different certificate (a renewal) is not covered by the old check.
	cert2, _ := ingressCert(t, "acme.db.example.com", soon)
	l2 := proto.Clone(l).(*agentpb.DBIngressListener)
	l2.CertPem = cert2
	if _, err := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "2", Listeners: []*agentpb.DBIngressListener{l2}}); err != nil {
		t.Fatal(err)
	}
	if s := h.m.DBIngressStatus().GetListeners()[0].GetState(); s != IngressListening {
		t.Fatalf("state after a changed listener: %s", s)
	}
}
