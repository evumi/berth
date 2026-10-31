package main

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// Only an online, connected ingress node's mesh address is a trusted proxy: a worker, a node
// that lost its stream, an offline node or a loopback backend never is.
func TestIngressProxies(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	for _, n := range []core.Node{
		{ID: "in1", Ingress: true, Worker: true, Status: core.NodeOnline, BackendIP: "100.64.0.2"},
		{ID: "in2", Ingress: true, Status: core.NodeOnline, BackendIP: "100.64.0.3"}, // not connected
		{ID: "wrk", Worker: true, Status: core.NodeOnline, BackendIP: "100.64.0.4"},
		{ID: "off", Ingress: true, Status: core.NodeOffline, BackendIP: "100.64.0.5"},
		{ID: "ctl", Ingress: true, Status: core.NodeOnline, BackendIP: "127.0.0.1"},
		{ID: "in6", Ingress: true, Status: core.NodeOnline, BackendIP: "fd7a:115c:a1e0::6"},
	} {
		if err := st.System().UpsertNode(ctx, &n); err != nil {
			t.Fatal(err)
		}
	}
	connected := map[string]bool{"in1": true, "wrk": true, "off": true, "ctl": true, "in6": true}
	now := time.Unix(1000, 0)
	p := &ingressProxies{nodes: st.System(), connected: func(id string) bool { return connected[id] }, now: func() time.Time { return now }}
	want := []netip.Prefix{netip.MustParsePrefix("100.64.0.2/32"), netip.MustParsePrefix("fd7a:115c:a1e0::6/128")}
	got := p.Prefixes()
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("prefixes %v, want %v", got, want)
	}
	// Cached within the TTL, refreshed after it.
	connected["in2"] = true
	if got := p.Prefixes(); len(got) != 2 {
		t.Fatalf("set changed inside the TTL: %v", got)
	}
	now = now.Add(ingressProxyTTL)
	if got := p.Prefixes(); len(got) != 3 || got[1] != netip.MustParsePrefix("100.64.0.3/32") {
		t.Fatalf("set after the TTL: %v", got)
	}
	if ingressProxySource("none", st.System(), nil) != nil {
		t.Fatal("--trusted-proxy none must not be overridden by ingress nodes")
	}
	if ingressProxySource("", st.System(), nil) == nil {
		t.Fatal("default must resolve ingress nodes")
	}
}
