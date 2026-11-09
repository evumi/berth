package eastwest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

type fakeContainer struct {
	ProxyContainer
	spec   ProxySpec
	config []byte
}

type fakeDocker struct {
	mu      sync.Mutex
	nets    []NetInfo
	cs      map[string]*fakeContainer // by id
	seq     int
	image   bool
	pulls   int
	ops     []string
	failNew bool
	netErrs int // the next Networks calls that fail
}

func newFakeDocker(nets ...string) *fakeDocker {
	f := &fakeDocker{cs: map[string]*fakeContainer{}}
	for i, n := range nets {
		f.nets = append(f.nets, NetInfo{Name: n, Bridge: fmt.Sprintf("bth-%011d", i)})
	}
	return f
}

func (f *fakeDocker) op(format string, a ...any) { f.ops = append(f.ops, fmt.Sprintf(format, a...)) }

func (f *fakeDocker) ImagePresent(context.Context, string) (bool, error) { return f.image, nil }
func (f *fakeDocker) PullImage(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls++
	f.image = true
	return nil
}
func (f *fakeDocker) Networks(context.Context) ([]NetInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.netErrs > 0 {
		f.netErrs--
		return nil, errors.New("docker: list networks: connection reset")
	}
	return append([]NetInfo(nil), f.nets...), nil
}
func (f *fakeDocker) ListProxies(context.Context) ([]ProxyContainer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ProxyContainer
	for _, c := range f.cs {
		out = append(out, c.ProxyContainer)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
func (f *fakeDocker) CreateProxy(_ context.Context, s ProxySpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNew {
		return "", errors.New("boom")
	}
	for _, c := range f.cs {
		if c.Name == s.Name {
			return "", errors.New("name in use")
		}
	}
	f.seq++
	id := fmt.Sprintf("c%d", f.seq)
	f.cs[id] = &fakeContainer{
		ProxyContainer: ProxyContainer{ID: id, Name: s.Name, Labels: s.Labels, Running: true,
			IPs: map[string]netip.Addr{s.Network: netip.AddrFrom4([4]byte{172, 20, 0, byte(f.seq + 1)})}},
		spec: s, config: s.Config,
	}
	f.op("create %s %s", s.Name, strings.Join(s.Aliases, ","))
	return id, nil
}
func (f *fakeDocker) CopyConfig(_ context.Context, id string, cfg []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cs[id].config = cfg
	f.op("copy %s", f.cs[id].Name)
	return nil
}
func (f *fakeDocker) Reload(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.op("reload %s", f.cs[id].Name)
	return nil
}
func (f *fakeDocker) Start(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cs[id].Running = true
	f.op("start %s", f.cs[id].Name)
	return nil
}
func (f *fakeDocker) Rename(_ context.Context, id, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.op("rename %s %s", f.cs[id].Name, name)
	f.cs[id].Name = name
	return nil
}
func (f *fakeDocker) Remove(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.cs[id]; ok {
		f.op("remove %s", c.Name)
		delete(f.cs, id)
	}
	return nil
}

func (f *fakeDocker) takeOps() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := strings.Join(f.ops, "; ")
	f.ops = nil
	return s
}

func (f *fakeDocker) byName(name string) *fakeContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cs {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func hosts() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil }

func TestManagerLifecycle(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a", "berth-env_b")
	fe := &fakeExec{}
	state := filepath.Join(t.TempDir(), "state.json")
	m := New(Config{Docker: fd, Isolator: &Isolator{Exec: fe}, StateFile: state, HostAddrs: hosts, Log: quiet(),
		ExtraLabels: map[string]string{"berth.test": "1"}})
	now := time.Unix(1_700_000_000, 0)
	var later []func()
	m.now = func() time.Time { return now }
	m.after = func(d time.Duration, f func()) {
		if d != DefaultReplaceGrace {
			t.Errorf("grace %s", d)
		}
		later = append(later, f)
	}
	m.Init(ctx)
	if ok, why := m.Isolation(); !ok {
		t.Fatalf("isolation after init: %s", why)
	}

	apply := func(ver string, envs ...*agentpb.EnvProxy) (*agentpb.EnvProxiesResult, string) {
		t.Helper()
		res, warn, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: ver, Envs: envs})
		if err != nil {
			t.Fatalf("apply %s: %v", ver, err)
		}
		return res, warn
	}

	res, _ := apply("0002", env("env_a", svc("db", 5432, "100.64.0.2:32001")))
	if res.GetVersion() != "0002" || !res.GetIsolation() {
		t.Fatalf("result = %v", res)
	}
	if got := fd.takeOps(); got != "create berth-envproxy-env_a db; reload berth-envproxy-env_a" {
		t.Fatalf("ops = %s", got)
	}
	if fd.pulls != 1 {
		t.Fatalf("pulls = %d", fd.pulls)
	}
	c := fd.byName("berth-envproxy-env_a")
	if c.Labels[LabelSystem] != SystemProxy || c.Labels[LabelOrg] != "org_a" || c.Labels["berth.test"] != "1" || c.Labels["berth.instance"] != "" {
		t.Fatalf("labels = %v", c.Labels)
	}
	rules := string(fe.stdin["iptables-restore"])
	if !strings.Contains(rules, "-i bth-00000000000 -s 172.20.0.2/32 -p tcp -m conntrack --ctorigdst 100.64.0.2/32 --ctorigdstport 32001 -j RETURN") {
		t.Fatalf("proxy allow rule missing:\n%s", rules)
	}

	// Same content again: nothing to do.
	apply("0002", env("env_a", svc("db", 5432, "100.64.0.2:32001")))
	if got := fd.takeOps(); got != "" {
		t.Fatalf("idempotent apply did %s", got)
	}

	// New backend, same aliases: config copied and reloaded, container kept.
	apply("0003", env("env_a", svc("db", 5432, "100.64.0.2:32001", "100.64.0.3:32002")))
	if got := fd.takeOps(); got != "copy berth-envproxy-env_a; reload berth-envproxy-env_a" {
		t.Fatalf("ops = %s", got)
	}
	if !strings.Contains(string(c.config), "server b1 100.64.0.3:32002 check") {
		t.Fatalf("config not updated:\n%s", c.config)
	}
	if !strings.Contains(string(fe.stdin["iptables-restore"]), "--ctorigdst 100.64.0.3/32 --ctorigdstport 32002") {
		t.Fatal("allowlist not updated")
	}

	// A stale version is ignored.
	res, warn := apply("0001", env("env_b", svc("x", 1, "100.64.0.9:1")))
	if res.GetVersion() != "0003" || !strings.Contains(warn, "stale") {
		t.Fatalf("stale: %v %q", res, warn)
	}
	if got := fd.takeOps(); got != "" {
		t.Fatalf("stale apply did %s", got)
	}

	// New alias: the new container starts, and the old one keeps answering (with its backends
	// allowlisted) for the grace period, for clients that still hold its address.
	apply("0004", env("env_a", svc("db", 5432, "100.64.0.2:32001"), svc("cache", 6379, "100.64.0.2:32003")),
		env("env_b", svc("api", 8080, "100.64.0.4:32004")))
	want := "rename berth-envproxy-env_a berth-envproxy-env_a-replaced; create berth-envproxy-env_a cache,db; " +
		"create berth-envproxy-env_b api; reload berth-envproxy-env_a; reload berth-envproxy-env_b"
	if got := fd.takeOps(); got != want {
		t.Fatalf("ops = %s\nwant  %s", got, want)
	}
	if !strings.Contains(string(fe.stdin["iptables-restore"]), "-s 172.20.0.2/32 -p tcp -m conntrack --ctorigdst 100.64.0.2/32 --ctorigdstport 32001 -j RETURN") {
		t.Fatal("the replaced proxy lost its allowlist")
	}
	if m.Refresh(ctx); fd.takeOps() != "" || len(later) != 1 {
		t.Fatalf("replaced proxy touched within its grace (%d timers)", len(later))
	}
	now = now.Add(DefaultReplaceGrace)
	later[0]()
	if got := fd.takeOps(); got != "remove berth-envproxy-env_a-replaced" {
		t.Fatalf("after the grace: %s", got)
	}
	if strings.Contains(string(fe.stdin["iptables-restore"]), "-s 172.20.0.2/32") {
		t.Fatal("the removed proxy is still allowlisted")
	}

	// A restarted agent restores the set from its state file and does nothing new.
	m2 := New(Config{Docker: fd, Isolator: &Isolator{Exec: fe}, StateFile: state, HostAddrs: hosts, Log: quiet()})
	m2.Init(ctx)
	if got := fd.takeOps(); !strings.HasPrefix(got, "copy berth-envproxy-env_a; reload") {
		// m2 has no record of what it copied, so it rewrites and reloads each config once.
		t.Fatalf("restart ops = %s", got)
	}
	if _, warn, _ := m2.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "0003"}); !strings.Contains(warn, "stale") {
		t.Fatalf("restored version not enforced: %q", warn)
	}

	// Envs no longer listed lose their proxies.
	res, _ = apply("0005", env("env_b", svc("api", 8080, "100.64.0.4:32004")))
	if got := fd.takeOps(); got != "remove berth-envproxy-env_a" {
		t.Fatalf("ops = %s", got)
	}
	apply("0006")
	if got := fd.takeOps(); got != "remove berth-envproxy-env_b" {
		t.Fatalf("ops = %s", got)
	}
	_ = res
}

func TestManagerMissingNetworkAndNoRoot(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	m := New(Config{Docker: fd, IsolationOff: "not root", Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	if ok, why := m.Isolation(); ok || why != "not root" {
		t.Fatalf("isolation = %v %q", ok, why)
	}
	res, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{
		env("env_a", svc("db", 5432, "100.64.0.2:1")),
		env("env_z", svc("db", 5432, "100.64.0.2:1")),
	}})
	if err == nil || !strings.Contains(err.Error(), "network berth-env_z does not exist") {
		t.Fatalf("err = %v", err)
	}
	if res.GetIsolation() || res.GetIsolationError() != "not root" {
		t.Fatalf("result = %v", res)
	}
	if fd.byName("berth-envproxy-env_a") == nil {
		t.Fatal("the env with a network must still get its proxy")
	}
}

func TestManagerIsolationFailure(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	fe := &fakeExec{fail: func(c string) bool { return strings.HasPrefix(c, "iptables-restore") }}
	m := New(Config{Docker: fd, Isolator: &Isolator{Exec: fe}, Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	if ok, why := m.Isolation(); ok || !strings.Contains(why, "exit status") {
		t.Fatalf("isolation = %v %q", ok, why)
	}
}

func TestManagerCreateFailureKeepsOldProxy(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	m := New(Config{Docker: fd, IsolationOff: "x", Log: quiet(), HostAddrs: hosts})
	if _, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{env("env_a", svc("db", 5432, "100.64.0.2:1"))}}); err != nil {
		t.Fatal(err)
	}
	fd.takeOps()
	fd.failNew = true
	_, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "2", Envs: []*agentpb.EnvProxy{
		env("env_a", svc("db", 5432, "100.64.0.2:1"), svc("cache", 6379, "100.64.0.2:2"))}})
	if err == nil {
		t.Fatal("expected an error")
	}
	if got := fd.takeOps(); got != "rename berth-envproxy-env_a berth-envproxy-env_a-replaced; rename berth-envproxy-env_a-replaced berth-envproxy-env_a" {
		t.Fatalf("ops = %s", got)
	}
}

func TestVersionLess(t *testing.T) {
	if !versionLess("0000000000000001-aa", "0000000000000002-00") || !versionLess("2", "10") || versionLess("10", "9") || !versionLess("9", "10") {
		t.Fatal("versionLess")
	}
}

// Removing one alias of a port shared by several (cluster members) leaves the others in their
// containers: a recreated container has a new address, which clients may still have cached.
func TestManagerKeepsSlots(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	m := New(Config{Docker: fd, IsolationOff: "x", Log: quiet(), HostAddrs: hosts, ReplaceGrace: -1})
	members := func(ver string, aliases ...string) {
		t.Helper()
		var svcs []*agentpb.ProxiedService
		for _, a := range aliases {
			svcs = append(svcs, svc(a, 6379, "100.64.0.2:3200"+a[len(a)-1:]))
		}
		if _, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: ver, Envs: []*agentpb.EnvProxy{env("env_a", svcs...)}}); err != nil {
			t.Fatal(err)
		}
	}
	members("1", "kv--m0", "kv--m1", "kv--m2")
	fd.takeOps()
	ids := map[string]string{}
	for _, n := range []string{"berth-envproxy-env_a-1", "berth-envproxy-env_a-2"} {
		ids[n] = fd.byName(n).ID
	}
	members("2", "kv--m1", "kv--m2")
	if got := fd.takeOps(); got != "remove berth-envproxy-env_a" {
		t.Fatalf("ops = %s", got)
	}
	for n, id := range ids {
		if c := fd.byName(n); c == nil || c.ID != id {
			t.Fatalf("%s was recreated", n)
		}
	}
	// A new member takes the free slot; nothing else moves.
	members("3", "kv--m1", "kv--m2", "kv--m3")
	if got := fd.takeOps(); got != "create berth-envproxy-env_a kv--m3" {
		t.Fatalf("ops = %s", got)
	}
}
