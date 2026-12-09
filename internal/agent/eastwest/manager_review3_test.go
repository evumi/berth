package eastwest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// "-replaced" ends a valid alias, so replacing service x used to remove the live proxy of a
// service named x-replaced. The marker now holds a character no alias can.
func TestReplacedSuffixCannotCollideWithAService(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	m := New(Config{Docker: fd, IsolationOff: "x", Log: quiet(), HostAddrs: hosts})
	x := func(id string) *agentpb.ProxiedService {
		s := svc("x", 5432, "100.64.0.2:1")
		s.ServiceId = id
		return s
	}
	other := func() *agentpb.ProxiedService { return svc("x-replaced", 6379, "100.64.0.2:2") }
	apply := func(ver string, s *agentpb.ProxiedService) {
		t.Helper()
		if _, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: ver, Envs: []*agentpb.EnvProxy{env("env_a", s, other())}}); err != nil {
			t.Fatal(err)
		}
	}
	apply("1", x(""))
	live := fd.byName("berth-envproxy-env_a-x-replaced")
	if live == nil {
		t.Fatal("service x-replaced has no proxy")
	}
	fd.takeOps()

	apply("2", x("svc_x")) // x gains a hostname alias: its proxy is replaced
	if got := fd.takeOps(); !strings.HasPrefix(got, "rename berth-envproxy-env_a-x berth-envproxy-env_a-x"+replacedSuffix+"; create berth-envproxy-env_a-x ") ||
		strings.Contains(got, "remove berth-envproxy-env_a-x-replaced") || strings.Contains(got, "rename berth-envproxy-env_a-x-replaced") {
		t.Fatalf("replacing x touched x-replaced: %s", got)
	}
	if fd.byName("berth-envproxy-env_a-x-replaced") != live {
		t.Fatal("the proxy of service x-replaced was removed or renamed")
	}
}

// A container an older agent left under the "-replaced" name is nobody's proxy: it goes like any
// unwanted one, while a live proxy whose alias ends in -replaced stays.
func TestLegacyReplacedContainerIsRemoved(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	m := New(Config{Docker: fd, IsolationOff: "x", Log: quiet(), HostAddrs: hosts})
	req := &agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{
		env("env_a", svc("x-replaced", 6379, "100.64.0.2:2"))}}
	if _, _, err := m.Apply(ctx, req); err != nil {
		t.Fatal(err)
	}
	fd.cs["legacy"] = &fakeContainer{ProxyContainer: ProxyContainer{ID: "legacy", Name: "berth-envproxy-env_a-db-replaced", Running: true,
		Labels: map[string]string{LabelSystem: SystemProxy}}}
	fd.takeOps()
	req.Version = "2"
	req.Envs[0].Services[0].Backends = []string{"100.64.0.2:3"}
	if _, _, err := m.Apply(ctx, req); err != nil {
		t.Fatal(err)
	}
	if fd.byName("berth-envproxy-env_a-db-replaced") != nil {
		t.Fatal("the leftover of an older agent was kept")
	}
	if fd.byName("berth-envproxy-env_a-x-replaced") == nil {
		t.Fatal("a live proxy was removed")
	}
}

// orderExec records each iptables-restore document in the Docker fake's operation log, so a test
// sees whether the rules came between container creations.
type orderExec struct {
	fakeExec
	fd   *fakeDocker
	docs []string
}

func (o *orderExec) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	if name == "iptables-restore" {
		o.fd.mu.Lock()
		o.fd.op("rules")
		o.docs = append(o.docs, string(stdin))
		o.fd.mu.Unlock()
	}
	return o.fakeExec.Run(ctx, stdin, name, args...)
}

// A new proxy is in DNS as soon as it runs, so its allowlist is written before the next proxy is
// created, not once after all of them.
func TestRulesWrittenAfterEachNewProxy(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	oe := &orderExec{fd: fd}
	m := New(Config{Docker: fd, Isolator: &Isolator{Exec: oe}, StateFile: t.TempDir() + "/state.json", HostAddrs: hosts, Log: quiet()})
	m.Init(ctx)
	fd.takeOps()
	oe.docs = nil
	if _, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{
		env("env_a", svc("a", 1, "100.64.0.2:11"), svc("b", 2, "100.64.0.2:22"))}}); err != nil {
		t.Fatal(err)
	}
	ops := strings.Split(fd.takeOps(), "; ")
	var seq []string
	for _, op := range ops {
		if f := strings.Fields(op); len(f) > 0 && (f[0] == "create" || f[0] == "rules") {
			seq = append(seq, f[0])
		}
	}
	if len(seq) < 4 || strings.Join(seq[:4], " ") != "create rules create rules" {
		t.Fatalf("order = %v, want create/rules for each proxy", seq)
	}
	var first string
	for _, d := range oe.docs {
		if strings.Contains(d, "--ctorigdstport 11") {
			first = d
			break
		}
	}
	if first == "" || strings.Contains(first, "--ctorigdstport 22") {
		t.Fatalf("the first proxy's rules are missing or came with the second's:\n%s", first)
	}
	// Each newly created proxy is reloaded right after its allowlist rules are written.
	var relSeq []string
	for _, op := range ops {
		if f := strings.Fields(op); len(f) > 0 && (f[0] == "create" || f[0] == "rules" || f[0] == "reload") {
			relSeq = append(relSeq, f[0])
		}
	}
	if len(relSeq) < 6 || strings.Join(relSeq[:6], " ") != "create rules reload create rules reload" {
		t.Fatalf("reload order = %v, want create rules reload per proxy", relSeq)
	}
}

// After an agent restart/upgrade (m.served is empty), replacing a running proxy still keeps the
// old container in retiring for the full ReplaceGrace with its backends allowlisted.
func TestUpgradeReplaceHonorsReplaceGraceWithoutServedHistory(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	fe := &fakeExec{}
	m1 := New(Config{Docker: fd, Isolator: &Isolator{Exec: fe}, HostAddrs: hosts, Log: quiet()})
	if _, _, err := m1.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{
		env("env_a", svc("db", 5432, "100.64.0.2:32001"))}}); err != nil {
		t.Fatal(err)
	}
	oldIP := fd.byName("berth-envproxy-env_a-db").IPs["berth-env_a"].String()
	fd.takeOps()

	// Fresh Manager simulates an agent restart/upgrade (empty m.served) with a new proxy image.
	m2 := New(Config{Docker: fd, Isolator: &Isolator{Exec: fe}, HostAddrs: hosts, Log: quiet(), Image: "haproxy:upgraded"})
	var later []func()
	now := m2.now()
	m2.now = func() time.Time { return now }
	m2.after = func(d time.Duration, f func()) {
		if d != DefaultReplaceGrace {
			t.Errorf("grace = %v, want %v", d, DefaultReplaceGrace)
		}
		later = append(later, f)
	}
	if _, _, err := m2.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "2", Envs: []*agentpb.EnvProxy{
		env("env_a", svc("db", 5432, "100.64.0.2:32001"))}}); err != nil {
		t.Fatal(err)
	}
	if fd.byName("berth-envproxy-env_a-db"+replacedSuffix) == nil {
		t.Fatalf("replaced proxy was removed immediately instead of observing ReplaceGrace; ops=%s", fd.takeOps())
	}
	if len(later) != 1 {
		t.Fatalf("scheduled grace timers = %d, want 1", len(later))
	}
	if !strings.Contains(string(fe.stdin["iptables-restore"]), "-s "+oldIP+"/32 -p tcp -m conntrack --ctorigdst 100.64.0.2/32 --ctorigdstport 32001 -j RETURN") {
		t.Fatalf("retiring proxy lost its allowlist after upgrade:\n%s", fe.stdin["iptables-restore"])
	}
	fd.takeOps()
	now = now.Add(DefaultReplaceGrace)
	later[0]()
	if fd.byName("berth-envproxy-env_a-db"+replacedSuffix) != nil {
		t.Fatalf("retiring proxy was not removed after ReplaceGrace; ops=%s", fd.takeOps())
	}
}
