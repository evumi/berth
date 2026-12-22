package eastwest

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// A periodic rewrite that fails leaves the kernel's rules as they were, so a listener already
// filtered by the same allowlist keeps serving: withdrawing it closes every client session.
func TestPublicTCPProxyKeepsServingThroughAFailedRuleRewrite(t *testing.T) {
	ctx := context.Background()
	fe := &fakeExec{}
	ap := &fakeRouteApplier{}
	m := New(Config{Docker: newFakeDocker("berth-env_a"), Isolator: &Isolator{Exec: fe}, PublicTCP: ap, Log: quiet(), HostAddrs: hosts})
	m.spawn = func(func()) {} // reconciles by hand below
	m.Init(ctx)
	req := func(version, allow string) *agentpb.ApplyPublicTCPProxy {
		return &agentpb.ApplyPublicTCPProxy{Version: version, Listeners: []*agentpb.PublicTCPProxyListener{{
			Id: "pp_1", Port: 21883, Backends: []string{"192.0.2.2:41883"}, AllowCidrs: []string{allow},
		}}}
	}
	if _, err := m.ApplyPublicTCPProxy(ctx, req("1-000001", "203.0.113.0/24")); err != nil {
		t.Fatal(err)
	}

	fe.fail = func(c string) bool { return strings.HasPrefix(c, "iptables-restore") }
	m.cfg.Isolator.Invalidate()
	if err := m.Refresh(ctx); err == nil {
		t.Fatal("the failed rewrite was not reported")
	}
	if len(ap.specs) != 1 {
		t.Fatalf("listener withdrawn after a failed rewrite: %+v", ap.specs)
	}
	if st := m.PublicTCPStatus(); st.GetListeners()[0].GetState() != IngressServing {
		t.Fatalf("status = %+v", st)
	}

	// Another allowlist is not in the kernel: that one must not be served.
	if _, err := m.ApplyPublicTCPProxy(ctx, req("1-000002", "198.51.100.0/24")); err == nil {
		t.Fatal("expected an error")
	}
	if len(ap.specs) != 0 {
		t.Fatalf("served with an allowlist that is not enforced: %+v", ap.specs)
	}
}

func TestPublicTCPProxyAllowlistOrderAndDuplicateInvariance(t *testing.T) {
	ctx := context.Background()
	fe := &fakeExec{}
	ap := &fakeRouteApplier{}
	m := New(Config{Docker: newFakeDocker("berth-env_a"), Isolator: &Isolator{Exec: fe}, PublicTCP: ap, Log: quiet(), HostAddrs: hosts})
	m.spawn = func(func()) {}
	m.Init(ctx)

	makeReq := func(version string, cidrs ...string) *agentpb.ApplyPublicTCPProxy {
		return &agentpb.ApplyPublicTCPProxy{Version: version, Listeners: []*agentpb.PublicTCPProxyListener{{
			Id: "pp_1", Port: 21883, Backends: []string{"192.0.2.2:41883"}, AllowCidrs: cidrs,
		}}}
	}
	if _, err := m.ApplyPublicTCPProxy(ctx, makeReq("1-000001", "203.0.113.0/24", "198.51.100.0/24")); err != nil {
		t.Fatal(err)
	}

	fe.fail = func(c string) bool { return strings.HasPrefix(c, "iptables-restore") }
	if _, err := m.ApplyPublicTCPProxy(ctx, makeReq("1-000002", "198.51.100.0/24", "203.0.113.0/24", "198.51.100.0/24")); err == nil {
		t.Fatal("expected iptables error")
	}
	if len(ap.specs) != 1 {
		t.Fatalf("reordered/duplicated allowlist withdrew listener: %+v", ap.specs)
	}
}
