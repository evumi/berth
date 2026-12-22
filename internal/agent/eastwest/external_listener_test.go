package eastwest

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agentpb"
)

// The dataplane's external TLS listener (RedisRoute.external): its allowlist is written into
// BERTH-EXTERNAL-INPUT (accepting allowed sources from outside Berth's bridges) before it is
// served, it listens on every host address, a restricted one is withheld while the rules are
// not enforced, and its key never reaches the state file.
func TestExternalListener(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	ext := &fakeRoutes{}
	h.m.cfg.Forward.External = ext
	h.m.Init(ctx)
	r := redisSvc("cache", 6379, "100.64.0.3:32010", "100.64.0.3:32010", "100.64.0.2:32011")
	r.Redis.External = &agentpb.ExternalTLSListener{Port: 26380, AllowCidrs: []string{"203.0.113.0/24", "2001:db8::/32"},
		CertPem: []byte("CERT"), KeyPem: []byte("KEY-SECRET")}
	h.apply(t, "1", env("env_a", r))

	got := ext.byKey()
	sp, ok := got["ext|env_a|cache|26380"]
	if !ok || len(got) != 1 {
		t.Fatalf("external routes %v", got)
	}
	if sp.Listen.String() != "[::]:26380" || sp.Device != "" || sp.Redis == nil || len(sp.Redis.Members) != 2 || sp.Redis.Password != "s3cret-probe" ||
		sp.TLS == nil || string(sp.TLS.KeyPEM) != "KEY-SECRET" {
		t.Fatalf("external route %+v", sp)
	}
	v4 := restored(h.fe, "iptables-restore")
	for _, want := range []string{
		"-A BERTH-EXTERNAL-INPUT -i bth-+ -p tcp --dport 26380 -j RETURN",
		"-A BERTH-EXTERNAL-INPUT -s 203.0.113.0/24 ! -i lo -p tcp --dport 26380 -j ACCEPT",
		"-A BERTH-EXTERNAL-INPUT ! -i lo -p tcp --dport 26380 -j DROP",
	} {
		if !strings.Contains(v4, want) {
			t.Fatalf("missing %q in\n%s", want, v4)
		}
	}
	if strings.Contains(v4, "2001:db8::/32") {
		t.Fatal("an IPv6 range in the IPv4 rules")
	}
	if v6 := restored(h.fe, "ip6tables-restore"); !strings.Contains(v6, "-A BERTH-EXTERNAL-INPUT -s 2001:db8::/32 ! -i lo -p tcp --dport 26380 -j ACCEPT") {
		t.Fatalf("IPv6 rules:\n%s", v6)
	}
	if ok, _, n := h.m.ExternalAllowlist(); !ok || n != 1 {
		t.Fatalf("allowlist %v %d", ok, n)
	}
	b, err := os.ReadFile(h.state)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "KEY-SECRET") || strings.Contains(string(b), "s3cret-probe") {
		t.Fatal("secrets in the state file")
	}

	// A periodic rewrite that fails leaves the rules the kernel has: the port keeps serving.
	failRules := func(fail func(string) bool) {
		h.fe.mu.Lock()
		h.fe.fail = fail
		h.fe.mu.Unlock()
	}
	restoreFails := func(cmd string) bool { return strings.HasPrefix(cmd, "iptables-restore") }
	failRules(restoreFails)
	h.m.cfg.Isolator.Invalidate()
	if err := h.m.Refresh(ctx); err == nil {
		t.Fatal("the failed rewrite was not reported")
	}
	if len(ext.byKey()) != 1 {
		t.Fatalf("a filtered port closed on a failed rewrite: %v", ext.byKey())
	}
	failRules(nil)

	// An open port (empty allowlist) is accepted from every address but Berth's bridges.
	r.Redis.External.AllowCidrs = nil
	h.apply(t, "2", env("env_a", r))
	if v4 := restored(h.fe, "iptables-restore"); !strings.Contains(v4, "-A BERTH-EXTERNAL-INPUT ! -i lo -p tcp --dport 26380 -j ACCEPT") ||
		strings.Contains(v4, "--dport 26380 -j DROP") {
		t.Fatalf("open port rules:\n%s", v4)
	}

	// The rules cannot be written: an open port that was just restricted closes instead of
	// staying open to everyone, and a new restricted one is not opened.
	r.Redis.External.AllowCidrs = []string{"203.0.113.0/24"}
	failRules(restoreFails)
	if _, _, err := h.m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "3", Envs: []*agentpb.EnvProxy{env("env_a", r)}}); err == nil {
		t.Fatal("apply with unenforced rules reported success")
	}
	if len(ext.byKey()) != 0 {
		t.Fatalf("a restricted port still serves without its allowlist: %v", ext.byKey())
	}
	r2 := redisSvc("queue", 6379, "100.64.0.4:32020", "100.64.0.4:32020")
	r2.Redis.External = &agentpb.ExternalTLSListener{Port: 26381, AllowCidrs: []string{"203.0.113.0/24"}, CertPem: []byte("C"), KeyPem: []byte("K")}
	if _, _, err := h.m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "3a", Envs: []*agentpb.EnvProxy{env("env_a", r, r2)}}); err == nil ||
		!strings.Contains(err.Error(), "26381 not served") {
		t.Fatalf("new restricted port with unenforced rules: %v", err)
	}
	if _, ok := ext.byKey()["ext|env_a|queue|26381"]; ok {
		t.Fatal("a restricted external port was opened without its allowlist")
	}
	// A restarted agent that cannot enforce the rules leaves the dataplane's external routes
	// as they are (it does not know what is served).
	h2 := h.build(DefaultReplaceGrace)
	ext2 := &fakeRoutes{specs: []netfwd.RouteSpec{{Key: "ext|env_a|cache|26380"}}}
	h2.cfg.Forward.External = ext2
	h2.Init(ctx)
	if len(ext2.byKey()) != 1 {
		t.Fatalf("a restarted agent emptied the external routes: %v", ext2.byKey())
	}
	// Once the rules are in place it serves again.
	failRules(nil)
	h.apply(t, "3b", env("env_a", r))
	if _, ok := ext.byKey()["ext|env_a|cache|26380"]; !ok {
		t.Fatalf("not served after the rules were written: %v", ext.byKey())
	}

	// A closed port is never served; removing the listing removes the route and its rules.
	r.Redis.External.Closed = true
	h.apply(t, "4", env("env_a", r))
	if len(ext.byKey()) != 0 {
		t.Fatal("closed port served")
	}
	r.Redis.External = nil
	h.apply(t, "5", env("env_a", r))
	if v4 := restored(h.fe, "iptables-restore"); strings.Contains(v4, "26380") {
		t.Fatalf("rules left:\n%s", v4)
	}
}

// A served listener that is removed (access turned off) keeps a DROP rule until it has closed:
// its port is never open without its rule. The next reconcile removes the rule.
func TestExternalListenerClosesBeforeItsRuleGoes(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	ext := &fakeRoutes{}
	h.m.cfg.Forward.External = ext
	h.m.Init(ctx)
	r := redisSvc("cache", 6379, "100.64.0.3:32010", "100.64.0.3:32010")
	r.Redis.External = &agentpb.ExternalTLSListener{Port: 26380, CertPem: []byte("C"), KeyPem: []byte("K")}
	h.apply(t, "1", env("env_a", r))
	if len(ext.byKey()) != 1 {
		t.Fatalf("not served: %v", ext.byKey())
	}
	var spawned []func()
	h.m.spawn = func(f func()) { spawned = append(spawned, f) }
	r.Redis.External = nil
	h.apply(t, "2", env("env_a", r))
	if len(ext.byKey()) != 0 {
		t.Fatal("listener still served")
	}
	if v4 := restored(h.fe, "iptables-restore"); !strings.Contains(v4, "! -i lo -p tcp --dport 26380 -j DROP") || strings.Contains(v4, "--dport 26380 -j ACCEPT") {
		t.Fatalf("the port's rule went before its listener closed:\n%s", v4)
	}
	if len(spawned) == 0 {
		t.Fatal("no reconcile queued to remove the rule")
	}
	for _, f := range spawned {
		f()
	}
	if v4 := restored(h.fe, "iptables-restore"); strings.Contains(v4, "26380") {
		t.Fatalf("rule left after the listener closed:\n%s", v4)
	}
}

// Reproduces the 2-step fail-open bug: if tenant 1 opens port A while tenant 2's port B fails in
// ext.Apply (after isolateLocked already wrote wide-open ACCEPT to the kernel), extFiltered[A]
// must already reflect the open kernel state; when tenant 1 later restricts port A back while
// iptables fails, port A must be withheld with ErrAllowlistNotEnforced rather than failing open.
func TestExternalAllowlistCacheUpdatesBeforeDataplaneApply(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	ext := &fakeRoutes{}
	h.m.cfg.Forward.External = ext
	h.m.Init(ctx)

	failRules := func(fail func(string) bool) {
		h.fe.mu.Lock()
		h.fe.fail = fail
		h.fe.mu.Unlock()
	}
	restoreFails := func(cmd string) bool { return strings.HasPrefix(cmd, "iptables-restore") }

	// Step 1: port A is restricted and enforced.
	rA := redisSvc("cache", 6379, "100.64.0.3:32010", "100.64.0.3:32010")
	rA.Redis.External = &agentpb.ExternalTLSListener{
		Port: 26380, AllowCidrs: []string{"203.0.113.0/24"}, CertPem: []byte("C"), KeyPem: []byte("K"),
	}
	h.apply(t, "1", env("env_a", rA))
	if _, ok := ext.byKey()["ext|env_a|cache|26380"]; !ok {
		t.Fatalf("port A not served after step 1: %v", ext.byKey())
	}

	// Step 2: tenant 1 opens port A while tenant 2's port B causes ext.Apply to return an error.
	// isolateLocked succeeds first, so BERTH-EXTERNAL-INPUT is now wide open (ACCEPT) for port A.
	rA.Redis.External.AllowCidrs = nil
	rB := redisSvc("queue", 6379, "100.64.0.4:32020", "100.64.0.4:32020")
	rB.Redis.External = &agentpb.ExternalTLSListener{Port: 26381, CertPem: []byte("C"), KeyPem: []byte("K")}
	ext.mu.Lock()
	ext.err = errors.New("netfwd: route ext|env_a|queue|26381: address already in use")
	ext.mu.Unlock()
	if _, _, err := h.m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "2", Envs: []*agentpb.EnvProxy{env("env_a", rA, rB)}}); err == nil {
		t.Fatal("expected ext.Apply error on step 2")
	}
	if v4 := restored(h.fe, "iptables-restore"); !strings.Contains(v4, "-A BERTH-EXTERNAL-INPUT ! -i lo -p tcp --dport 26380 -j ACCEPT") ||
		strings.Contains(v4, "--dport 26380 -j DROP") {
		t.Fatalf("expected wide-open kernel rule for port A in step 2:\n%s", v4)
	}
	ext.mu.Lock()
	ext.err = nil
	ext.mu.Unlock()

	// Step 3: tenant 1 restricts port A back while iptables fails (kernel is still wide open).
	// Must fail closed: return ErrAllowlistNotEnforced and stop serving port A.
	rA.Redis.External.AllowCidrs = []string{"203.0.113.0/24"}
	failRules(restoreFails)
	_, _, err := h.m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "3", Envs: []*agentpb.EnvProxy{env("env_a", rA)}})
	if !errors.Is(err, ErrAllowlistNotEnforced) {
		t.Fatalf("step 3 err = %v, want ErrAllowlistNotEnforced", err)
	}
	if _, served := ext.byKey()["ext|env_a|cache|26380"]; served {
		t.Fatalf("port A failed OPEN while kernel rule was wide open: %v", ext.byKey())
	}
}

// Reordered or duplicated CIDRs in AllowCidrs represent the same kernel allowlist and must not
// falsely close an already-filtered listener when a periodic iptables rewrite fails.
func TestExternalAllowlistCacheOrderAndDuplicateInvariance(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	ext := &fakeRoutes{}
	h.m.cfg.Forward.External = ext
	h.m.Init(ctx)

	r := redisSvc("cache", 6379, "100.64.0.3:32010", "100.64.0.3:32010")
	r.Redis.External = &agentpb.ExternalTLSListener{
		Port:       26380,
		AllowCidrs: []string{"203.0.113.0/24", "198.51.100.0/24"},
		CertPem:    []byte("C"),
		KeyPem:     []byte("K"),
	}
	h.apply(t, "1", env("env_a", r))
	if len(ext.byKey()) != 1 {
		t.Fatalf("initial serve failed: %v", ext.byKey())
	}

	h.fe.mu.Lock()
	h.fe.fail = func(cmd string) bool { return strings.HasPrefix(cmd, "iptables-restore") }
	h.fe.mu.Unlock()

	// Same allowlist set in different order with a duplicate entry.
	r.Redis.External.AllowCidrs = []string{"198.51.100.0/24", "203.0.113.0/24", "198.51.100.0/24"}
	_, _, err := h.m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "2", Envs: []*agentpb.EnvProxy{env("env_a", r)}})
	if err == nil {
		t.Fatal("expected iptables error")
	}
	if errors.Is(err, ErrAllowlistNotEnforced) {
		t.Fatalf("reordered/duplicated allowlist was treated as changed: %v", err)
	}
	if _, served := ext.byKey()["ext|env_a|cache|26380"]; !served {
		t.Fatalf("filtered port closed on reordered allowlist: %v", ext.byKey())
	}
}
