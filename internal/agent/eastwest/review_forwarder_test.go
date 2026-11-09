package eastwest

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/evumi/berth/internal/agentpb"
)

// A transient failure to list Docker's networks does not create a container without the agent
// resolver (it would stay legacy for good): the listing is retried, and a network already
// served keeps its known gateway.
func TestContainerResolverSurvivesListingFailure(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	h.m.Init(ctx)
	h.apply(t, "1", env("env_a", svc("db", 5432, "100.64.0.2:32001")))
	h.fd.mu.Lock()
	h.fd.netErrs = 2
	h.fd.mu.Unlock()
	if rc := h.m.ContainerResolver(ctx, "berth-env_a"); rc == nil || rc.Servers[0] != netip.MustParseAddr("10.9.0.1") {
		t.Fatalf("resolver after two failed listings: %+v", rc)
	}
	h.fd.mu.Lock()
	h.fd.netErrs = 1000
	h.fd.mu.Unlock()
	if rc := h.m.ContainerResolver(ctx, "berth-env_a"); rc == nil || rc.Servers[0] != netip.MustParseAddr("10.9.0.1") {
		t.Fatalf("resolver while listing keeps failing: %+v", rc)
	}
}

// A new network that reuses a gone network's gateway address never serves that network's
// names, not even until the next reconcile.
func TestReusedGatewayDropsStaleNames(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	h.m.Init(ctx)
	h.apply(t, "1", env("env_a", svc("db", 5432, "100.64.0.2:32001")))
	if n, ok := h.dns.get("berth-env_a"); !ok || !n.Names["db"].IsValid() {
		t.Fatalf("env_a not served: %+v", n)
	}
	// env_a's network goes, env_c's comes with the same gateway; the reconcile this asks for
	// runs later (in the background in production).
	h.m.spawn = func(func()) {}
	h.fd.mu.Lock()
	h.fd.nets = []NetInfo{{Name: "berth-env_c", Bridge: "bth-00000000009", Gateways: []netip.Addr{netip.MustParseAddr("10.9.0.1")}}}
	h.fd.mu.Unlock()
	if rc := h.m.ContainerResolver(ctx, "berth-env_c"); rc == nil {
		t.Fatal("no resolver for the new network")
	}
	if _, ok := h.dns.get("berth-env_a"); ok {
		t.Fatal("the gone network's names are still served on the reused gateway")
	}
}

// fakeFlakyLink fails Add while failing is set.
type fakeFlakyLink struct {
	*fakeLink
	failing bool
}

func (l *fakeFlakyLink) Add(a netip.Addr) error {
	if l.failing && !l.has(a) {
		return errors.New("netlink: resource temporarily unavailable")
	}
	if l.failing {
		return errors.New("netlink: resource temporarily unavailable")
	}
	return l.fakeLink.Add(a)
}

// A transient netlink failure on a route's address keeps the route (and its sessions) as it
// was instead of tearing it down.
func TestTransientLinkFailureKeepsRoute(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	fl := &fakeFlakyLink{fakeLink: h.link}
	h.m.cfg.Forward.Link = fl
	h.m.Init(ctx)
	h.apply(t, "1", env("env_a", svc("db", 5432, "100.64.0.2:32001")))
	if _, ok := h.routes.byKey()["env_a|db|5432"]; !ok {
		t.Fatal("route missing")
	}
	fl.failing = true
	_ = h.m.Refresh(ctx)
	if _, ok := h.routes.byKey()["env_a|db|5432"]; !ok {
		t.Fatal("a transient netlink failure removed a live route")
	}
	vip, _ := h.alloc.Lookup("env_a|db")
	if !h.link.has(vip) {
		t.Fatal("the route's address was removed")
	}
}

// listHook runs during a listing (a container event racing a reconcile).
type listHook struct {
	*fakeContainers
	during func()
}

func (l *listHook) BerthContainers(ctx context.Context) ([]BerthContainer, error) {
	cs, err := l.fakeContainers.BerthContainers(ctx)
	if f := l.during; f != nil {
		l.during = nil
		f()
	}
	return cs, err
}

// A reconcile that listed containers before a container event does not put the stale local
// backend map back after the event dropped it.
func TestObserveDoesNotRestoreStaleLocalBackends(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	c := userContainer("env_a", "ins_db", true)
	c.Ports = []PortBinding{{HostIP: netip.MustParseAddr("100.64.0.9"), HostPort: 32001, ContainerPort: 5432}}
	h.cs.set(c)
	lh := &listHook{fakeContainers: h.cs}
	h.m.cfg.Containers = lh
	h.m.Init(ctx)
	published := netip.MustParseAddrPort("100.64.0.9:32001")
	if got := h.m.cfg.Forward.Local.Rewrite(published); got == published {
		t.Fatal("no local mapping to start with")
	}
	// The container stops right after the next reconcile listed it: the event drops the map.
	lh.during = func() {
		h.cs.set()
		h.m.ContainersChanged()
	}
	_ = h.m.Refresh(ctx)
	if got := h.m.cfg.Forward.Local.Rewrite(published); got != published {
		t.Fatalf("a stale local mapping came back: %s", got)
	}
}

// Addresses on berth-vip outside the configured range (a changed --vip-range) are removed: the
// interface is the forwarder's alone.
func TestAddressesOutsideRangeRemoved(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	old := netip.MustParseAddr("10.250.0.5")
	_ = h.link.Add(old)
	h.m.Init(ctx)
	h.apply(t, "1", env("env_a", svc("db", 5432, "100.64.0.2:32001")))
	if h.link.has(old) {
		t.Fatal("an address of the previous range stayed on berth-vip")
	}
}

// A failed container listing is reported as unknown, never as "no legacy containers" (which
// would let the panel retire proxies the containers still use).
func TestLegacyResolversUnknownOnListingFailure(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	h.m.Init(ctx)
	h.cs.set(userContainer("env_a", "ins_old", false))
	if got, known := h.m.LegacyResolvers(ctx); !known || len(got) != 1 {
		t.Fatalf("legacy %v known %v", got, known)
	}
	h.cs.mu.Lock()
	h.cs.err = errors.New("docker: connection refused")
	h.cs.mu.Unlock()
	if got, known := h.m.LegacyResolvers(ctx); known || len(got) != 0 {
		t.Fatalf("a failed listing reported as known: %v", got)
	}
}

// A rollback to the in-process forwarder: its state file loses RedisRoute.external (which that
// agent rejects as unknown, starting with an empty set); everything else stays.
func TestDowngradeStateFile(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	h.m.cfg.Forward.External = &fakeRoutes{}
	h.m.Init(ctx)
	r := redisSvc("cache", 6379, "100.64.0.3:32010", "100.64.0.3:32010")
	r.Redis.External = &agentpb.ExternalTLSListener{Port: 26380, CertPem: []byte("C"), KeyPem: []byte("K")}
	h.apply(t, "7", env("env_a", r, svc("db", 5432, "100.64.0.2:32001")))
	if err := DowngradeStateFile(h.state); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(h.state)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "external") || !strings.Contains(string(b), "100.64.0.3:32010") || !strings.Contains(string(b), "100.64.0.2:32001") {
		t.Fatalf("state %s", b)
	}
	// A strict reader (the older agent's protojson.Unmarshal) accepts it.
	var st stateFile
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	if err := protojson.Unmarshal(st.Request, &agentpb.ApplyEnvProxies{}); err != nil {
		t.Fatal(err)
	}
}

// The state file's request carries no ProxiedService.redis: an agent from before the forwarder
// (v0.1.12, an agent-only downgrade) reads it with a strict protojson and would otherwise start
// with an empty set, removing every envproxy. This agent still restores its Redis routes.
func TestStateFileRequestReadableByOlderAgents(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	h.m.Init(ctx)
	h.apply(t, "7", env("env_a", svc("db", 5432, "100.64.0.2:32001"), redisSvc("cache", 6379, "100.64.0.3:32010", "100.64.0.3:32010", "100.64.0.2:32011")))
	b, err := os.ReadFile(h.state)
	if err != nil {
		t.Fatal(err)
	}
	var st stateFile
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(st.Request), `"redis"`) {
		t.Fatalf("the request an older agent reads has a Redis route:\n%s", st.Request)
	}
	if !strings.Contains(string(b), "100.64.0.2:32011") {
		t.Fatalf("Redis route missing from the state file:\n%s", b)
	}
	// A restarted agent gets the route back from the state file before the panel pushes.
	h.routes = &fakeRoutes{link: h.link}
	m2 := h.build(DefaultReplaceGrace)
	m2.Init(ctx)
	if got := m2.req.GetEnvs()[0].GetServices()[1].GetRedis(); got == nil || len(got.GetMembers()) != 2 || got.GetPrimary() != "100.64.0.3:32010" {
		t.Fatalf("Redis route after a restart: %v", got)
	}
	// The rollback to the in-process forwarder reads its routes from the request again.
	if err := DowngradeStateFile(h.state); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(h.state)
	if !strings.Contains(string(b), `"redis"`) || !strings.Contains(string(b), "100.64.0.2:32011") {
		t.Fatalf("downgraded state %s", b)
	}
}
