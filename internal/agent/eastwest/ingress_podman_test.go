package eastwest

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agentpb"
)

// podmanIngressHarness is a node without the forwarder (a Podman node where it is off: not root,
// a --vip-range conflict) that serves database ingress listeners through the dataplane's external routes only.
func podmanIngressHarness(t *testing.T) (*Manager, *fakeExec, *fakeRoutes) {
	t.Helper()
	table, hook := engine.Podman.FirewallHook()
	fe, ext := &fakeExec{}, &fakeRoutes{}
	m := New(Config{Docker: newFakeDocker("berth-env_a"), Isolator: &Isolator{Exec: fe, Table: table, Hook: hook},
		StateFile: filepath.Join(t.TempDir(), "state.json"), HostAddrs: hosts, Log: quiet(), Ingress: ext})
	m.spawn = func(f func()) { f() }
	m.Init(context.Background())
	return m, fe, ext
}

func TestPodmanIngressServesListenersWithoutForwarder(t *testing.T) {
	ctx := context.Background()
	m, fe, ext := podmanIngressHarness(t)
	if !m.Ingress() || m.Forwarder() {
		t.Fatalf("ingress %v forwarder %v: want ingress without the forwarder", m.Ingress(), m.Forwarder())
	}
	cert, key := ingressCert(t, "acme-pg.db.example.com", time.Now().Add(time.Hour))
	pg := pgListener("svc_pg", 25432, cert, key, "203.0.113.0/24")
	rd := redisListener("svc_rd", 26380, cert, key)
	st, err := m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "1", Listeners: []*agentpb.DBIngressListener{pg, rd}})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.GetListeners()) != 2 {
		t.Fatalf("status %v", st)
	}
	got := ext.byKey()
	if p, ok := got["ingress|svc_pg|25432"]; !ok || p.Listen.String() != "[::]:25432" || p.TLS == nil || !p.TLS.Postgres || len(p.Backends) != 2 {
		t.Fatalf("postgres route %+v", p)
	}
	if r, ok := got["ingress|svc_rd|26380"]; !ok || r.Redis == nil || len(r.Redis.Members) != 2 {
		t.Fatalf("redis route %+v", r)
	}
	// The allowlist is the same INPUT chain as for a container's external port, in the filter
	// table (the mangle table only carries the forwarded-traffic chains on Podman).
	v4 := restored(fe, "iptables-restore")
	for _, want := range []string{
		"-A BERTH-EXTERNAL-INPUT -s 203.0.113.0/24 ! -i lo -p tcp --dport 25432 -j ACCEPT",
		"-A BERTH-EXTERNAL-INPUT ! -i lo -p tcp --dport 25432 -j DROP",
		"-A BERTH-EXTERNAL-INPUT ! -i lo -p tcp --dport 26380 -j ACCEPT",
	} {
		if !strings.Contains(v4, want) {
			t.Fatalf("missing %q in\n%s", want, v4)
		}
	}
	// No virtual IPs, no VIP NAT and no DNS gateway rules: those are the forwarder's.
	for line := range strings.SplitSeq(v4, "\n") {
		if strings.HasPrefix(line, "-A "+ChainSandboxFwd+" ") {
			continue // BERTH-SBX-FWD statically drops RFC 2544 (198.18.0.0/15)
		}
		for _, bad := range []string{"BERTH-VIP-DNAT", "198.18."} {
			if strings.Contains(line, bad) {
				t.Fatalf("forwarder rule %q on a node without the forwarder:\n%s", bad, v4)
			}
		}
	}
	if ok, _, n := m.ExternalAllowlist(); !ok || n != 2 {
		t.Fatalf("allowlist enforced=%v ports=%d", ok, n)
	}
	if hb := m.DBIngressStatus(); hb == nil || len(hb.GetListeners()) != 2 {
		t.Fatalf("heartbeat status %v", hb)
	}
}

func TestPodmanIngressClosesAndWithholds(t *testing.T) {
	ctx := context.Background()
	m, fe, ext := podmanIngressHarness(t)
	cert, key := ingressCert(t, "h", time.Now().Add(time.Hour))
	pg := pgListener("a", 25432, cert, key, "203.0.113.0/24")
	if _, err := m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "1", Listeners: []*agentpb.DBIngressListener{pg}}); err != nil {
		t.Fatal(err)
	}
	// Removed: the listener closes first, then its rule goes with the next pass.
	var spawned []func()
	m.spawn = func(f func()) { spawned = append(spawned, f) }
	if _, err := m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "2"}); err != nil {
		t.Fatal(err)
	}
	if len(ext.byKey()) != 0 {
		t.Fatal("removed listener still served")
	}
	if v4 := restored(fe, "iptables-restore"); !strings.Contains(v4, "--dport 25432 -j DROP") {
		t.Fatalf("the rule went before the listener closed:\n%s", v4)
	}
	for _, f := range spawned {
		f()
	}
	if v4 := restored(fe, "iptables-restore"); strings.Contains(v4, "25432") {
		t.Fatalf("rule left:\n%s", v4)
	}
	m.spawn = func(f func()) {}

	// A restricted listener is not opened while the allowlist cannot be enforced.
	fe.mu.Lock()
	fe.fail = func(cmd string) bool { return strings.HasPrefix(cmd, "iptables-restore") }
	fe.mu.Unlock()
	st, _ := m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "3", Listeners: []*agentpb.DBIngressListener{pg}})
	if len(ext.byKey()) != 0 {
		t.Fatalf("a restricted listener opened without its rules: %v", ext.byKey())
	}
	if l := st.GetListeners()[0]; l.GetState() != IngressWithheld || l.GetReason() != "allowlist_not_enforced" {
		t.Fatalf("status %v", l)
	}
}

func TestIngressNeedsTheDataplane(t *testing.T) {
	m := New(Config{Docker: newFakeDocker(), Isolator: &Isolator{Exec: &fakeExec{}}, HostAddrs: hosts, Log: quiet()})
	if m.Ingress() {
		t.Fatal("a node without a dataplane connection reports ingress")
	}
	if _, err := m.ApplyDBIngress(context.Background(), &agentpb.ApplyDBIngress{Version: "1"}); err == nil {
		t.Fatal("ingress applied without a dataplane")
	}
}

// With the forwarder the listener-only connection is not used: its dataplane client is the one.
func TestForwarderWinsOverIngressOnly(t *testing.T) {
	h := newFwdHarness(t, DefaultReplaceGrace)
	fwdExt, only := &fakeRoutes{}, &fakeRoutes{}
	h.m.cfg.Forward.External, h.m.cfg.Ingress = fwdExt, only
	h.m.Init(context.Background())
	cert, key := ingressCert(t, "h", time.Now().Add(time.Hour))
	if _, err := h.m.ApplyDBIngress(context.Background(), &agentpb.ApplyDBIngress{Version: "1", Listeners: []*agentpb.DBIngressListener{pgListener("a", 25432, cert, key)}}); err != nil {
		t.Fatal(err)
	}
	if len(fwdExt.byKey()) != 1 || len(only.byKey()) != 0 {
		t.Fatalf("forwarder %v, listener-only %v", fwdExt.byKey(), only.byKey())
	}
}
