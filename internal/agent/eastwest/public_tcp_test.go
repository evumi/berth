package eastwest

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agentpb"
)

type fakeRouteApplier struct {
	specs []netfwd.RouteSpec
	err   error
}

func (f *fakeRouteApplier) Apply(specs []netfwd.RouteSpec) error {
	if f.err != nil {
		return f.err
	}
	f.specs = append([]netfwd.RouteSpec(nil), specs...)
	return nil
}

func TestApplyPublicTCPProxy(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	fe := &fakeExec{}
	ap := &fakeRouteApplier{}
	state := filepath.Join(t.TempDir(), "state.json")

	m := New(Config{
		Docker:    fd,
		Isolator:  &Isolator{Exec: fe},
		PublicTCP: ap,
		StateFile: state,
		Log:       quiet(),
		HostAddrs: hosts,
	})
	m.spawn = func(f func()) { f() }
	m.Init(ctx)

	if !m.PublicTCPForwarder() {
		t.Fatal("PublicTCPForwarder should be true")
	}

	req := &agentpb.ApplyPublicTCPProxy{
		Version: "1-000001",
		Listeners: []*agentpb.PublicTCPProxyListener{{
			Id:            "pp_mqtt",
			Port:          21883,
			Backends:      []string{"100.64.0.2:41883", "100.64.0.3:41883"},
			NearBackends:  []string{"100.64.0.2:41883"},
			AllowCidrs:    []string{"203.0.113.0/24"},
			ProxyProtocol: true,
			MaxConns:      5000,
		}},
	}
	st, err := m.ApplyPublicTCPProxy(ctx, req)
	if err != nil {
		t.Fatalf("ApplyPublicTCPProxy: %v", err)
	}
	if len(st.GetListeners()) != 1 || st.GetListeners()[0].GetState() != IngressServing {
		t.Fatalf("status = %+v, want serving", st)
	}
	if len(ap.specs) != 1 {
		t.Fatalf("applied specs = %+v", ap.specs)
	}
	sp := ap.specs[0]
	if sp.Balance != "least_conn" || !sp.ProxyProtocolV2 || sp.MaxConns != 5000 || sp.TLS != nil {
		t.Fatalf("unexpected RouteSpec: %+v", sp)
	}
	if len(sp.Backends) != 2 || len(sp.Near) != 1 {
		t.Fatalf("backends=%v near=%v", sp.Backends, sp.Near)
	}
	// Verify BERTH-EXTERNAL-INPUT has the host allowlist rule.
	doc := restored(fe, "iptables-restore")
	for _, want := range []string{
		"-A BERTH-EXTERNAL-INPUT -s 203.0.113.0/24 ! -i lo -p tcp --dport 21883 -j ACCEPT",
		"-A BERTH-EXTERNAL-INPUT ! -i lo -p tcp --dport 21883 -j DROP",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("missing iptables rule %q in:\n%s", want, doc)
		}
	}

	// Reload across agent restart restores the listener from state.json.public_tcp.
	ap2 := &fakeRouteApplier{}
	m2 := New(Config{
		Docker:    fd,
		Isolator:  &Isolator{Exec: fe},
		PublicTCP: ap2,
		StateFile: state,
		Log:       quiet(),
		HostAddrs: hosts,
	})
	m2.spawn = func(f func()) { f() }
	m2.Init(ctx)
	if len(ap2.specs) != 1 || ap2.specs[0].Listen.Port() != 21883 {
		t.Fatalf("restored specs = %+v", ap2.specs)
	}
}

func TestPublicTCPProxyFailClosedWithoutFirewall(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	ap := &fakeRouteApplier{}

	// No Isolator -> allowlists cannot be enforced -> restricted listener MUST be withheld!
	var spawned []func()
	m := New(Config{
		Docker:    fd,
		PublicTCP: ap,
		Log:       quiet(),
		HostAddrs: hosts,
	})
	m.spawn = func(f func()) { spawned = append(spawned, f) }
	m.Init(ctx)

	st, err := m.ApplyPublicTCPProxy(ctx, &agentpb.ApplyPublicTCPProxy{
		Version: "1-000001",
		Listeners: []*agentpb.PublicTCPProxyListener{{
			Id:         "pp_restricted",
			Port:       21883,
			Backends:   []string{"100.64.0.2:41883"},
			AllowCidrs: []string{"203.0.113.0/24"},
		}},
	})
	if err == nil {
		t.Fatal("expected error when allowlist cannot be enforced")
	}
	if len(ap.specs) != 0 {
		t.Fatalf("restricted listener opened without firewall: %+v", ap.specs)
	}
	if len(st.GetListeners()) != 1 || st.GetListeners()[0].GetState() != IngressWithheld {
		t.Fatalf("status = %+v, want withheld", st)
	}
}

// P1-1: Tightening allow_cidrs on an already-serving open-to-all listener while the firewall
// is NOT enforced must fail closed and withdraw the listener immediately.
func TestPublicTCPProxyTightenAllowlistFailsClosed(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	ap := &fakeRouteApplier{}

	// No Isolator -> ExternalAllowlist() is false.
	var spawned []func()
	m := New(Config{
		Docker:    fd,
		PublicTCP: ap,
		Log:       quiet(),
		HostAddrs: hosts,
	})
	m.spawn = func(f func()) { spawned = append(spawned, f) }
	m.Init(ctx)

	// Start open-to-all -> served even without firewall.
	st, err := m.ApplyPublicTCPProxy(ctx, &agentpb.ApplyPublicTCPProxy{
		Version: "1-000001",
		Listeners: []*agentpb.PublicTCPProxyListener{{
			Id:       "pp_1",
			Port:     21883,
			Backends: []string{"100.64.0.2:41883"},
		}},
	})
	if err != nil {
		t.Fatalf("open-to-all apply: %v", err)
	}
	if len(ap.specs) != 1 || st.GetListeners()[0].GetState() != IngressServing {
		t.Fatalf("expected open-to-all serving: specs=%d st=%+v", len(ap.specs), st)
	}

	// Tighten allow_cidrs -> MUST withdraw listener instead of leaving it unfiltered!
	st, err = m.ApplyPublicTCPProxy(ctx, &agentpb.ApplyPublicTCPProxy{
		Version: "1-000002",
		Listeners: []*agentpb.PublicTCPProxyListener{{
			Id:         "pp_1",
			Port:       21883,
			Backends:   []string{"100.64.0.2:41883"},
			AllowCidrs: []string{"203.0.113.0/24"},
		}},
	})
	if err == nil {
		t.Fatal("expected ErrAllowlistNotEnforced when tightening allow_cidrs without firewall")
	}
	if len(ap.specs) != 0 {
		t.Fatalf("expected listener closed when tightening allow_cidrs without firewall, got specs=%+v", ap.specs)
	}
	if st.GetListeners()[0].GetState() != IngressWithheld || st.GetListeners()[0].GetReason() != "allowlist_not_enforced" {
		t.Fatalf("status = %+v, want withheld/allowlist_not_enforced", st.GetListeners()[0])
	}
	for _, fn := range spawned {
		fn()
	}
}

type partialFailApplier struct {
	failKey string
	active  []netfwd.RouteSpec
}

func (p *partialFailApplier) Apply(specs []netfwd.RouteSpec) error {
	var next []netfwd.RouteSpec
	var err error
	for _, s := range specs {
		if s.Key == p.failKey {
			err = fmt.Errorf("netfwd: route %s: listen %s: address already in use", s.Key, s.Listen)
			continue
		}
		next = append(next, s)
	}
	p.active = next
	return err
}

// P1-6: Partial Apply failure must still update m.pubTCP.served accurately for active/failed
// routes and fire reconcileLater to clear closing DROP rules for removed ports.
func TestPublicTCPProxyPartialApplyErrorTracksServed(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	fe := &fakeExec{}
	ap := &partialFailApplier{}

	var spawned []func()
	m := New(Config{
		Docker:    fd,
		Isolator:  &Isolator{Exec: fe},
		PublicTCP: ap,
		Log:       quiet(),
		HostAddrs: hosts,
	})
	m.spawn = func(f func()) { spawned = append(spawned, f) }
	m.Init(ctx)

	// Start serving A (21883) and C (21885).
	_, err := m.ApplyPublicTCPProxy(ctx, &agentpb.ApplyPublicTCPProxy{
		Version: "1-000001",
		Listeners: []*agentpb.PublicTCPProxyListener{
			{Id: "pp_a", Port: 21883, Backends: []string{"100.64.0.2:41883"}},
			{Id: "pp_c", Port: 21885, Backends: []string{"100.64.0.2:41885"}},
		},
	})
	if err != nil {
		t.Fatalf("initial apply: %v", err)
	}

	// Remove C and add B (21884) which fails to bind; A must remain serving, B listen_failed, C closed.
	ap.failKey = "pubtcp|pp_b|21884"
	st, err := m.ApplyPublicTCPProxy(ctx, &agentpb.ApplyPublicTCPProxy{
		Version: "1-000002",
		Listeners: []*agentpb.PublicTCPProxyListener{
			{Id: "pp_a", Port: 21883, Backends: []string{"100.64.0.2:41883"}},
			{Id: "pp_b", Port: 21884, Backends: []string{"100.64.0.2:41884"}},
		},
	})
	if err == nil {
		t.Fatal("expected partial listen error for pp_b")
	}
	byID := map[string]*agentpb.PublicTCPProxyListenerStatus{}
	for _, ls := range st.GetListeners() {
		byID[ls.GetId()] = ls
	}
	if byID["pp_a"].GetState() != IngressServing {
		t.Fatalf("pp_a state = %+v, want serving", byID["pp_a"])
	}
	if byID["pp_b"].GetState() != IngressWithheld || byID["pp_b"].GetReason() != "listen_failed" {
		t.Fatalf("pp_b state = %+v, want withheld/listen_failed", byID["pp_b"])
	}
	if len(spawned) == 0 {
		t.Fatal("expected reconcileLater spawned after partial Apply error removed port 21885")
	}
	for _, fn := range spawned {
		fn()
	}
	if doc := restored(fe, "iptables-restore"); strings.Contains(doc, "--dport 21885 -j DROP") {
		t.Fatalf("closing DROP rule for removed port 21885 was not cleaned up:\n%s", doc)
	}
}
