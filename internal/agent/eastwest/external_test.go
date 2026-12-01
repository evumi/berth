package eastwest

import (
	"context"
	"errors"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

type fakeExternal struct {
	mu  sync.Mutex
	cs  []ExternalContainer
	err error
}

func (f *fakeExternal) ListExternal(context.Context) ([]ExternalContainer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ExternalContainer(nil), f.cs...), f.err
}

func (f *fakeExternal) set(cs ...ExternalContainer) {
	f.mu.Lock()
	f.cs = cs
	f.mu.Unlock()
}

func pgContainer(cidrs ...string) ExternalContainer {
	return ExternalContainer{ID: "ctr_pg", InstanceID: "ins_pg", Network: "berth-env_a",
		Specs: []docker.ExternalSpec{{HostPort: 25432, ContainerPort: 5432, AllowCIDRs: cidrs}}}
}

func restored(fe *fakeExec, name string) string {
	fe.mu.Lock()
	defer fe.mu.Unlock()
	return string(fe.stdin[name])
}

func TestManagerExternalRules(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a") // bridge bth-00000000000
	fx := &fakeExternal{}
	fe := &fakeExec{}
	state := filepath.Join(t.TempDir(), "external-allowlist.json")
	m := New(Config{Docker: fd, External: fx, ExternalStateFile: state, Isolator: &Isolator{Exec: fe}, Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	if ok, why, n := m.ExternalAllowlist(); !ok || why != "" || n != 0 {
		t.Fatalf("no ports: %v %q %d", ok, why, n)
	}

	// Rules go in before the container exists (PrepareExternal), so the port is never open.
	done, err := m.PrepareExternal(ctx, "ins_pg", "berth-env_a", []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432, AllowCidrs: []string{"203.0.113.0/24"}}})
	if err != nil {
		t.Fatal(err)
	}
	drop := "-A BERTH-EXTERNAL -o bth-00000000000 -p tcp -m conntrack --ctstate DNAT --ctorigdstport 25432 --ctreplsrcport 5432 -j DROP"
	allow := "-A BERTH-EXTERNAL -s 203.0.113.0/24 -o bth-00000000000 -p tcp -m conntrack --ctstate DNAT --ctorigdstport 25432 --ctreplsrcport 5432 -j RETURN"
	if doc := restored(fe, "iptables-restore"); !strings.Contains(doc, allow) || !strings.Contains(doc, drop) {
		t.Fatalf("pending rules missing:\n%s", doc)
	}
	// The container now exists with its label; the pending entry goes.
	fx.set(pgContainer("203.0.113.0/24"))
	done()
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, _, n := m.ExternalAllowlist(); !ok || n != 1 {
		t.Fatalf("status %v %d", ok, n)
	}

	// A new allowlist for the running container, persisted across a restart.
	err = m.SetExternalAllowlist(ctx, &agentpb.SetExternalAllowlist{InstanceId: "ins_pg", ContainerId: "ctr_pg",
		ExternalPorts: []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432, AllowCidrs: []string{"198.51.100.0/24", "2001:db8::/32"}}}})
	if err != nil {
		t.Fatal(err)
	}
	doc := restored(fe, "iptables-restore")
	if strings.Contains(doc, "203.0.113.0/24") || !strings.Contains(doc, "-s 198.51.100.0/24 -o bth-00000000000") {
		t.Fatalf("override not applied:\n%s", doc)
	}
	if !strings.Contains(restored(fe, "ip6tables-restore"), "-s 2001:db8::/32 -o bth-00000000000") {
		t.Fatal("IPv6 override missing")
	}
	m2 := New(Config{Docker: fd, External: fx, ExternalStateFile: state, Isolator: &Isolator{Exec: fe}, Log: quiet(), HostAddrs: hosts})
	m2.Init(ctx)
	if doc := restored(fe, "iptables-restore"); !strings.Contains(doc, "-s 198.51.100.0/24") || strings.Contains(doc, "203.0.113.0/24") {
		t.Fatalf("override lost across restart:\n%s", doc)
	}

	// Ports can only change with a new container; other instances are refused.
	for _, req := range []*agentpb.SetExternalAllowlist{
		{InstanceId: "ins_pg", ContainerId: "ctr_pg", ExternalPorts: []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25433}}},
		{InstanceId: "ins_other", ContainerId: "ctr_pg", ExternalPorts: []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432}}},
		{InstanceId: "ins_x", ContainerId: "ctr_x", ExternalPorts: []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432}}},
	} {
		if err := m2.SetExternalAllowlist(ctx, req); !errors.Is(err, ErrNoExternal) {
			t.Fatalf("%v: %v", req, err)
		}
	}
	if err := m2.SetExternalAllowlist(ctx, &agentpb.SetExternalAllowlist{InstanceId: "ins_pg", ContainerId: "ctr_pg",
		ExternalPorts: []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432, AllowCidrs: []string{"not a cidr"}}}}); err == nil {
		t.Fatal("bad cidr accepted")
	}

	// The container is gone: its rules and its override go too.
	fx.set()
	if err := m2.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if doc := restored(fe, "iptables-restore"); strings.Contains(doc, "25432") {
		t.Fatalf("rules of a removed container:\n%s", doc)
	}
	if _, _, n := m2.ExternalAllowlist(); n != 0 {
		t.Fatalf("count %d", n)
	}
	m3 := New(Config{Docker: fd, External: fx, ExternalStateFile: state, Log: quiet(), HostAddrs: hosts, IsolationOff: "x"})
	if len(m3.extOverride) != 0 {
		t.Fatalf("pruned override still on disk: %v", m3.extOverride)
	}
}

func TestManagerExternalNotEnforced(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	fx := &fakeExternal{cs: []ExternalContainer{pgContainer("203.0.113.0/24")}}

	// Not root: no iptables at all, the node says so with its reason and port count.
	m := New(Config{Docker: fd, External: fx, IsolationOff: "not root", ExternalOff: "not root (external)", Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	if ok, why, n := m.ExternalAllowlist(); ok || why != "not root (external)" || n != 1 {
		t.Fatalf("not root: %v %q %d", ok, why, n)
	}

	// iptables fails.
	fe := &fakeExec{fail: func(c string) bool { return strings.HasPrefix(c, "iptables-restore") }}
	m = New(Config{Docker: fd, External: fx, Isolator: &Isolator{Exec: fe}, Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	if ok, why, _ := m.ExternalAllowlist(); ok || !strings.Contains(why, "exit status") {
		t.Fatalf("iptables failure: %v %q", ok, why)
	}

	// IPv6 fails: only matters when the host has a reachable IPv6 address (Docker publishes on ::).
	fe6 := &fakeExec{fail: func(c string) bool { return strings.HasPrefix(c, "ip6tables-restore") }}
	m = New(Config{Docker: fd, External: fx, Isolator: &Isolator{Exec: fe6}, Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	if ok, _, _ := m.ExternalAllowlist(); !ok {
		t.Fatal("IPv4-only host: IPv6 failure must not matter")
	}
	v6hosts := func() ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("2001:db8::5")}, nil
	}
	m = New(Config{Docker: fd, External: fx, Isolator: &Isolator{Exec: fe6}, Log: quiet(), HostAddrs: v6hosts})
	m.Init(ctx)
	if ok, why, _ := m.ExternalAllowlist(); ok || !strings.HasPrefix(why, "IPv6 rules:") {
		t.Fatalf("IPv6 host: %v %q", ok, why)
	}

	// Listing the containers fails: not enforced.
	fx.err = errors.New("docker down")
	m = New(Config{Docker: fd, External: fx, Isolator: &Isolator{Exec: &fakeExec{}}, Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	if ok, why, _ := m.ExternalAllowlist(); ok || !strings.Contains(why, "docker down") {
		t.Fatalf("list failure: %v %q", ok, why)
	}
}

// A label whose allowlist has no valid entry must not turn into "open to everyone".
func TestExternalRulesInvalidLabelStaysClosed(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	fx := &fakeExternal{cs: []ExternalContainer{pgContainer("garbage")}}
	fe := &fakeExec{}
	m := New(Config{Docker: fd, External: fx, Isolator: &Isolator{Exec: fe}, Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	doc := restored(fe, "iptables-restore")
	if !strings.Contains(doc, "--ctorigdstport 25432 --ctreplsrcport 5432 -j DROP") || strings.Contains(doc, "--ctreplsrcport 5432 -j RETURN") {
		t.Fatalf("closed rules expected:\n%s", doc)
	}
}

// SetExternalAllowlist with closed drops every source at once (a port being turned off or
// moved), also for an empty list, and stays closed across an agent restart.
func TestExternalClosedOverride(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	fx := &fakeExternal{cs: []ExternalContainer{pgContainer()}} // open to all at creation
	fe := &fakeExec{}
	state := filepath.Join(t.TempDir(), "external-allowlist.json")
	m := New(Config{Docker: fd, External: fx, ExternalStateFile: state, Isolator: &Isolator{Exec: fe}, Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	drop := "-A BERTH-EXTERNAL -o bth-00000000000 -p tcp -m conntrack --ctstate DNAT --ctorigdstport 25432 --ctreplsrcport 5432 -j DROP"
	dropIn := "-A BERTH-EXTERNAL-INPUT ! -i lo -p tcp --dport 25432 -j DROP"
	if doc := restored(fe, "iptables-restore"); strings.Contains(doc, drop) {
		t.Fatalf("open port has a drop:\n%s", doc)
	}
	// What the panel sends: closed, plus sources no client has for older agents.
	err := m.SetExternalAllowlist(ctx, &agentpb.SetExternalAllowlist{InstanceId: "ins_pg", ContainerId: "ctr_pg",
		ExternalPorts: []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432, Closed: true, AllowCidrs: []string{"0.0.0.0/32", "::/128"}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, fam := range []string{"iptables-restore", "ip6tables-restore"} {
		doc := restored(fe, fam)
		if !strings.Contains(doc, drop) || !strings.Contains(doc, dropIn) || strings.Contains(doc, "25432 -j RETURN") {
			t.Fatalf("%s: closed port not dropped for every source:\n%s", fam, doc)
		}
	}
	m2 := New(Config{Docker: fd, External: fx, ExternalStateFile: state, Isolator: &Isolator{Exec: fe}, Log: quiet(), HostAddrs: hosts})
	m2.Init(ctx)
	if doc := restored(fe, "iptables-restore"); !strings.Contains(doc, drop) || strings.Contains(doc, "25432 -j RETURN") {
		t.Fatalf("closed state lost across restart:\n%s", doc)
	}
}

// Only one container can publish a host port at a time; the INPUT rule matches the port alone.
// A stale stopped container with the same port must not apply its allowlist to the database
// that holds the port now (running, or about to be created).
func TestExternalStaleContainerDoesNotApply(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	stale := ExternalContainer{ID: "ctr_old", InstanceID: "ins_old", Network: "berth-env_a", Created: 100,
		Specs: []docker.ExternalSpec{{HostPort: 25432, ContainerPort: 5432, AllowCIDRs: []string{"192.0.2.0/24"}}}}
	cur := ExternalContainer{ID: "ctr_new", InstanceID: "ins_new", Network: "berth-env_a", Created: 50, Running: true,
		Specs: []docker.ExternalSpec{{HostPort: 25432, ContainerPort: 5432, AllowCIDRs: []string{"203.0.113.0/24"}}}}
	fx := &fakeExternal{cs: []ExternalContainer{stale, cur}}
	fe := &fakeExec{}
	m := New(Config{Docker: fd, External: fx, Isolator: &Isolator{Exec: fe}, Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	doc := restored(fe, "iptables-restore")
	if strings.Contains(doc, "192.0.2.0/24") || !strings.Contains(doc, "-A BERTH-EXTERNAL-INPUT -s 203.0.113.0/24 ! -i lo -p tcp --dport 25432 -j RETURN") ||
		strings.Count(doc, "--dport 25432 -j DROP") != 1 {
		t.Fatalf("running container's rules only:\n%s", doc)
	}
	// Both stopped: the newest one's rules (the one Docker would restart last-created).
	cur.Running = false
	fx.set(stale, cur)
	must(t, m.Refresh(ctx))
	if doc := restored(fe, "iptables-restore"); strings.Contains(doc, "203.0.113.0/24") || !strings.Contains(doc, "-s 192.0.2.0/24") {
		t.Fatalf("newest stopped container's rules expected:\n%s", doc)
	}
	// A container about to be created wins over stopped ones.
	done, err := m.PrepareExternal(ctx, "ins_next", "berth-env_a", []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432, AllowCidrs: []string{"198.51.100.0/24"}}})
	must(t, err)
	defer done()
	if doc := restored(fe, "iptables-restore"); strings.Contains(doc, "192.0.2.0/24") || strings.Contains(doc, "203.0.113.0/24") || !strings.Contains(doc, "-s 198.51.100.0/24") {
		t.Fatalf("pending container's rules expected:\n%s", doc)
	}
}

func TestExternalUDPRulesAndHashlimit(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	// TCP and UDP on the SAME host port 25565 must coexist without overwriting each other!
	c := ExternalContainer{
		ID: "ctr_game", InstanceID: "ins_game", Network: "berth-env_a", Running: true,
		Specs: []docker.ExternalSpec{
			{HostPort: 25565, ContainerPort: 25565, Protocol: "tcp", AllowCIDRs: []string{"198.51.100.0/24"}},
			{HostPort: 25565, ContainerPort: 19132, Protocol: "udp", AllowCIDRs: []string{"203.0.113.0/24"}, RateLimitPPS: 300, RateLimitBurst: 600},
			{HostPort: 29132, ContainerPort: 19133, Protocol: "udp", RateLimitPPS: 100}, // open-to-all with rate limit only
		},
	}
	fx := &fakeExternal{cs: []ExternalContainer{c}}
	fe := &fakeExec{}
	m := New(Config{Docker: fd, External: fx, Isolator: &Isolator{Exec: fe}, Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	doc := restored(fe, "iptables-restore")

	for _, want := range []string{
		"-A BERTH-EXTERNAL -s 198.51.100.0/24 -o bth-00000000000 -p tcp -m conntrack --ctstate DNAT --ctorigdstport 25565 --ctreplsrcport 25565 -j RETURN",
		"-A BERTH-EXTERNAL -o bth-00000000000 -p tcp -m conntrack --ctstate DNAT --ctorigdstport 25565 --ctreplsrcport 25565 -j DROP",
		"-A BERTH-EXTERNAL -o bth-00000000000 -p udp -m conntrack --ctstate DNAT --ctorigdstport 25565 --ctreplsrcport 19132 -m hashlimit --hashlimit-above 300/sec --hashlimit-burst 600 --hashlimit-mode srcip --hashlimit-name bp_f_u_25565 -j DROP",
		"-A BERTH-EXTERNAL -s 203.0.113.0/24 -o bth-00000000000 -p udp -m conntrack --ctstate DNAT --ctorigdstport 25565 --ctreplsrcport 19132 -j RETURN",
		"-A BERTH-EXTERNAL -o bth-00000000000 -p udp -m conntrack --ctstate DNAT --ctorigdstport 25565 --ctreplsrcport 19132 -j DROP",
		"-A BERTH-EXTERNAL-INPUT ! -i lo -p udp --dport 25565 -m hashlimit --hashlimit-above 300/sec --hashlimit-burst 600 --hashlimit-mode srcip --hashlimit-name bp_i_u_25565 -j DROP",
		"-A BERTH-EXTERNAL-INPUT -s 203.0.113.0/24 ! -i lo -p udp --dport 25565 -j RETURN",
		"-A BERTH-EXTERNAL-INPUT ! -i lo -p udp --dport 25565 -j DROP",
		// Open-to-all UDP port 29132 gets hashlimit (default burst 200) and NO trailing DROP.
		"-A BERTH-EXTERNAL -o bth-00000000000 -p udp -m conntrack --ctstate DNAT --ctorigdstport 29132 --ctreplsrcport 19133 -m hashlimit --hashlimit-above 100/sec --hashlimit-burst 200 --hashlimit-mode srcip --hashlimit-name bp_f_u_29132 -j DROP",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("missing rule:\n  %s\nin:\n%s", want, doc)
		}
	}
	if strings.Contains(doc, "--ctorigdstport 29132 --ctreplsrcport 19133 -j DROP") {
		t.Fatalf("open-to-all rate-limited UDP port must not emit unconditional DROP:\n%s", doc)
	}
	// Hashlimit must appear BEFORE RETURN for allowlisted UDP port 25565.
	hlIdx := strings.Index(doc, "--hashlimit-name bp_f_u_25565 -j DROP")
	retIdx := strings.Index(doc, "-s 203.0.113.0/24 -o bth-00000000000 -p udp")
	if hlIdx < 0 || retIdx < 0 || hlIdx >= retIdx {
		t.Fatalf("hashlimit rule must precede allowlist RETURN (hl=%d ret=%d)", hlIdx, retIdx)
	}
}

// P0-2: Linux xt_hashlimit rejects names > 15 chars and burst > 10000 (causing iptables-restore failure).
func TestExternalHashlimitNameAndBurstBounds(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	c := ExternalContainer{
		ID: "ctr_max", InstanceID: "ins_max", Network: "berth-env_a", Running: true,
		Specs: []docker.ExternalSpec{
			{HostPort: 65535, ContainerPort: 19132, Protocol: "udp", RateLimitPPS: 9000},                        // default burst 18000 must clamp to 10000
			{HostPort: 65534, ContainerPort: 19133, Protocol: "udp", RateLimitPPS: 50000, RateLimitBurst: 50000}, // extreme values must clamp to 10000
		},
	}
	fx := &fakeExternal{cs: []ExternalContainer{c}}
	fe := &fakeExec{}
	m := New(Config{Docker: fd, External: fx, Isolator: &Isolator{Exec: fe}, Log: quiet(), HostAddrs: hosts})
	m.Init(ctx)
	doc := restored(fe, "iptables-restore")

	fields := strings.Fields(doc)
	names, bursts := 0, 0
	for i := 0; i < len(fields)-1; i++ {
		switch fields[i] {
		case "--hashlimit-name":
			names++
			if len(fields[i+1]) > 15 {
				t.Fatalf("--hashlimit-name %q exceeds 15-char xt_hashlimit limit (%d)", fields[i+1], len(fields[i+1]))
			}
		case "--hashlimit-burst":
			bursts++
			v, err := strconv.Atoi(fields[i+1])
			if err != nil || v <= 0 || v > 10000 {
				t.Fatalf("--hashlimit-burst %q must be in 1..10000", fields[i+1])
			}
		}
	}
	if names < 4 || bursts < 4 {
		t.Fatalf("expected >=4 hashlimit rules, saw names=%d bursts=%d\n%s", names, bursts, doc)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
