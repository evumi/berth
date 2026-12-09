package eastwest

import (
	"errors"
	"flag"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

var update = flag.Bool("update", false, "rewrite golden files")

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	p := filepath.Join("testdata", name+".golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run with -update)", err)
	}
	if string(want) != string(got) {
		t.Fatalf("%s mismatch\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func env(id string, svcs ...*agentpb.ProxiedService) *agentpb.EnvProxy {
	return &agentpb.EnvProxy{
		EnvId: id, Network: "berth-" + id,
		Labels:   map[string]string{LabelOrg: "org_a", LabelProject: "prj_a", LabelEnv: id},
		Services: svcs,
	}
}

func svc(alias string, port int32, backends ...string) *agentpb.ProxiedService {
	return &agentpb.ProxiedService{Alias: alias, Port: port, Backends: backends}
}

func TestPlanPerServiceAndConfig(t *testing.T) {
	req := &agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{
		env("env_b", svc("db", 5432, "100.64.0.2:32001")),
		env("env_a",
			svc("web", 3000, "100.64.0.3:32010", "100.64.0.2:32011", "100.64.0.3:32010"),
			svc("api", 3000, "100.64.0.4:32020"),
			svc("db", 5432, "100.64.0.2:32001"),
			svc("idle", 8080), // no backends: dropped
		),
	}}
	ps, err := Plan(req)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range ps {
		names = append(names, p.Name+"="+strings.Join(p.Aliases(), ","))
	}
	// One container per service, even where two share a port.
	// Each also answers its name in the forwarder's search domain (a node without the forwarder).
	want := "berth-envproxy-env_a-api=api,api.agent.berth.internal berth-envproxy-env_a-db=db,db.agent.berth.internal berth-envproxy-env_a-web=web,web.agent.berth.internal berth-envproxy-env_b-db=db,db.agent.berth.internal"
	if got := strings.Join(names, " "); got != want {
		t.Fatalf("plan = %s, want %s", got, want)
	}
	if got := ps[2].Services[0].Backends; len(got) != 2 || got[0].String() != "100.64.0.2:32011" {
		t.Fatalf("backends not deduplicated and sorted: %v", got)
	}
	if ps[0].Labels[LabelOrg] != "org_a" || ps[0].Labels[LabelEnv] != "env_a" {
		t.Fatalf("labels = %v", ps[0].Labels)
	}
	golden(t, "haproxy-env_a-api", ps[0].Config())
	golden(t, "haproxy-env_a-web", ps[2].Config())
	if ps[0].Key(DefaultImage) == ps[1].Key(DefaultImage) {
		t.Fatal("different alias sets must have different keys")
	}
}

func TestPlanRejects(t *testing.T) {
	cases := map[string]*agentpb.EnvProxy{
		"env id":            {EnvId: "ENV-1", Network: "berth-ENV-1"},
		"foreign network":   {EnvId: "env_a", Network: "berth-env_b", Services: []*agentpb.ProxiedService{svc("db", 1, "100.64.0.1:1")}},
		"alias newline":     env("env_a", svc("db\nlisten x", 5432, "100.64.0.2:1")),
		"alias upper":       env("env_a", svc("DB", 5432, "100.64.0.2:1")),
		"port":              env("env_a", svc("db", 0, "100.64.0.2:1")),
		"port high":         env("env_a", svc("db", 70000, "100.64.0.2:1")),
		"backend host name": env("env_a", svc("db", 5432, "db.example.com:5432")),
		"backend no port":   env("env_a", svc("db", 5432, "100.64.0.2")),
		"backend any":       env("env_a", svc("db", 5432, "0.0.0.0:5432")),
		"duplicate alias":   env("env_a", svc("db", 5432, "100.64.0.2:1"), svc("db", 5433, "100.64.0.2:2")),
		"foreign label":     {EnvId: "env_a", Network: "berth-env_a", Labels: map[string]string{"berth.instance": "x"}},
		"env label":         {EnvId: "env_a", Network: "berth-env_a", Labels: map[string]string{LabelEnv: "env_b"}},
		"org label value":   {EnvId: "env_a", Network: "berth-env_a", Labels: map[string]string{LabelOrg: "a b"}},
	}
	for name, e := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Plan(&agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{e}})
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
		})
	}
	_, err := Plan(&agentpb.ApplyEnvProxies{Envs: []*agentpb.EnvProxy{env("env_a"), env("env_a")}})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate env: %v", err)
	}
}

func TestStableHostnameSharesProxyAndValidatesIdentity(t *testing.T) {
	a := svc("redis", 6379, "100.64.0.2:32000")
	a.ServiceId = "svc_cache"
	b := svc("cache", 6379, "100.64.0.2:32001")
	b.ServiceId = "svc_other"
	req := &agentpb.ApplyEnvProxies{Envs: []*agentpb.EnvProxy{env("env_prod", a, b)}}
	plan, err := Plan(req)
	if err != nil || len(plan) != 2 {
		t.Fatalf("want two services, not four alias proxies: %v %v", plan, err)
	}
	for _, p := range plan {
		if len(p.Aliases()) != 3 || len(p.Services) != 1 {
			t.Fatalf("alias grouping: %+v", p)
		}
	}
	b.ServiceId = a.ServiceId
	if _, err := Plan(req); !errors.Is(err, ErrInvalid) {
		t.Fatal("duplicate service identity accepted")
	}
	b.ServiceId = "svc_foreign.example"
	if _, err := Plan(req); !errors.Is(err, ErrInvalid) {
		t.Fatal("invalid service identity accepted")
	}
}

func TestProxyBackends(t *testing.T) {
	p := Proxy{Services: []Service{
		{Alias: "a", Port: 1, Backends: []netip.AddrPort{netip.MustParseAddrPort("100.64.0.2:2"), netip.MustParseAddrPort("100.64.0.1:1")}},
		{Alias: "b", Port: 2, Backends: []netip.AddrPort{netip.MustParseAddrPort("100.64.0.1:1")}},
	}}
	got := p.Backends()
	if len(got) != 2 || got[0].String() != "100.64.0.1:1" || got[1].String() != "100.64.0.2:2" {
		t.Fatalf("backends = %v", got)
	}
}

func TestShortDNSNamespaceValidation(t *testing.T) {
	s := svc("db", 5432, "100.64.0.2:32000")
	s.ServiceId = "svc_evumi_abc234"
	e := env("env_longidentifier", s)
	req := &agentpb.ApplyEnvProxies{Envs: []*agentpb.EnvProxy{e}}
	for _, kind := range []string{"production", "preview"} {
		e.DnsCode, e.EnvironmentKind = "def567", kind
		plan, err := Plan(req)
		if err != nil || len(plan) != 1 || len(plan[0].Aliases()) != 4 {
			t.Fatalf("aliases: %v %v", plan, err)
		}
		prefix := ""
		if kind == "production" {
			prefix = "pro."
		}
		if plan[0].Services[0].Hostname != "svc-evumi-abc234."+prefix+"env-def567.berth.internal" {
			t.Fatal("wrong namespace")
		}
	}
	for _, code := range []string{"abcdefg", "../../", "abc12d", "a.b.c.", "ABCDEF"} {
		e.DnsCode = code
		if _, err := Plan(req); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted DNS code %q", code)
		}
	}
	e.DnsCode, e.EnvironmentKind = "abc234", "unknown"
	if _, err := Plan(req); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted unknown environment kind")
	}
}

func TestServiceShortDNSKeepsBothLegacyAliases(t *testing.T) {
	s := svc("app", 8080, "100.64.0.2:32000")
	s.ServiceId = "svc_legacy"
	s.DnsLabel = "svc-alpha-abc234"
	e := env("env_prod", s)
	e.DnsCode = "def567"
	e.EnvironmentKind = "production"
	req := &agentpb.ApplyEnvProxies{Envs: []*agentpb.EnvProxy{e}}
	p, err := Plan(req)
	if err != nil || len(p) != 1 || len(p[0].Aliases()) != 5 {
		t.Fatalf("aliases: %v %v", p, err)
	}
	if p[0].Services[0].Hostname != "svc-alpha-abc234.pro.env-def567.berth.internal" {
		t.Fatal("new hostname not registered")
	}
	for _, bad := range []string{"svc-alpha-abc234.evil", "svc-other-123456"} {
		s.DnsLabel = bad
		if _, err := Plan(req); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted label %q", bad)
		}
	}
	s.DnsLabel = "svc-alpha-abc234"
	other := svc("other", 8081, "100.64.0.2:32001")
	other.ServiceId = "svc_other"
	other.DnsLabel = s.DnsLabel
	e.Services = append(e.Services, other)
	if _, err := Plan(req); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted duplicate service DNS identity")
	}
}

// A member alias listens on its replication port too: one container holds both ports, the
// config forwards each to its own backends, and both are on the container's allowlist.
func TestPlanExtraPorts(t *testing.T) {
	m0 := svc("d2--m0", 8080, "100.64.0.2:40000")
	m0.ExtraPorts = []*agentpb.ProxiedPort{{Port: 5001, Backends: []string{"100.64.0.2:40001"}}}
	ps, err := Plan(&agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{
		env("env_a", m0, svc("other", 5001, "100.64.0.3:40010")),
	}})
	if err != nil {
		t.Fatal(err)
	}
	// "other" also listens on 5001; each service has its own container, so that is no conflict.
	if len(ps) != 2 || ps[0].Name != ProxyName("env_a", "d2--m0") || len(ps[0].Services) != 1 || ps[0].Services[0].Alias != "d2--m0" {
		t.Fatalf("proxies %+v", ps)
	}
	cfg := string(ps[0].Config())
	for _, want := range []string{"bind :8080", "bind :5001", "frontend fe_d2--m0_p5001", "server b0 100.64.0.2:40001\n"} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("config lacks %q:\n%s", want, cfg)
		}
	}
	if bs := ps[0].Backends(); len(bs) != 2 || bs[1] != netip.MustParseAddrPort("100.64.0.2:40001") {
		t.Fatalf("backends %v", bs)
	}
	for _, bad := range [][]*agentpb.ProxiedPort{
		{{Port: 8080, Backends: []string{"100.64.0.2:1"}}},
		{{Port: 0, Backends: []string{"100.64.0.2:1"}}},
		{{Port: 5001, Backends: []string{"not-an-addr"}}},
	} {
		s := svc("d2--m0", 8080, "100.64.0.2:40000")
		s.ExtraPorts = bad
		if _, err := Plan(&agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{env("env_a", s)}}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%v accepted: %v", bad, err)
		}
	}
}

// Instance aliases (Evumi lease peers) change with every deployment. Every service has its own
// container, so the container that carries redis keeps its key (no restart, no dropped
// sessions) whichever instance aliases come and go.
func TestPlanInstanceProxies(t *testing.T) {
	inst := func(alias string, backend string) *agentpb.ProxiedService {
		s := svc(alias, 9001, backend)
		s.Instance = true
		return s
	}
	plan := func(svcs ...*agentpb.ProxiedService) []Proxy {
		t.Helper()
		ps, err := Plan(&agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{env("env_a", svcs...)}})
		if err != nil {
			t.Fatal(err)
		}
		return ps
	}
	shared := svc("redis", 6379, "100.64.0.1:32001")
	before := plan(shared, inst("an--iaaa", "100.64.0.1:32002"))
	after := plan(shared, inst("an--ibbb", "100.64.0.1:32003"), inst("an--iccc", "100.64.0.1:32004"))
	if len(before) != 2 || len(after) != 3 {
		t.Fatalf("containers: %d, %d", len(before), len(after))
	}
	byName := map[string]Proxy{}
	for _, p := range after {
		byName[p.Name] = p
	}
	redis := ProxyName("env_a", "redis")
	if byName[redis].Key(DefaultImage) == "" || byName[redis].Key(DefaultImage) != before[1].Key(DefaultImage) || before[1].Name != redis {
		t.Fatal("the redis container changed with the instance aliases")
	}
	p, ok := byName[ProxyName("env_a", "an--ibbb")]
	if !ok || len(p.Services) != 1 || strings.Join(p.Aliases(), ",") != "an--ibbb,an--ibbb.agent.berth.internal" {
		t.Fatalf("instance proxy: %+v", p)
	}

	bad := inst("an--iddd", "100.64.0.1:32005")
	bad.ServiceId = "svc_an"
	if _, err := Plan(&agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{env("env_a", bad)}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("instance alias with a hostname: %v", err)
	}
}

// A service's container name, aliases and key depend on that service alone: whatever other
// services exist, come, go or change ports, the plan for it is the same. This is what keeps its
// address (and its clients' connections) stable.
func TestPlanIsolatesServices(t *testing.T) {
	a := svc("rdc--m2", 6379, "100.64.0.2:1")
	mk := func(others ...*agentpb.ProxiedService) map[string]Proxy {
		ps, err := Plan(&agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{env("env_a", append([]*agentpb.ProxiedService{a}, others...)...)}})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]Proxy{}
		for _, p := range ps {
			out[p.Name] = p
		}
		return out
	}
	base := mk()
	for name, others := range map[string][]*agentpb.ProxiedService{
		"same port added":  {svc("kv--m1", 6379, "100.64.0.3:1")},
		"other port added": {svc("mgc--m1", 27017, "100.64.0.3:2"), svc("myc--m3", 3306, "100.64.0.3:3")},
		"sorts before":     {svc("aaa", 80, "100.64.0.3:4")},
		"extra port clashes": {func() *agentpb.ProxiedService {
			s := svc("d2--m1", 8080, "100.64.0.3:5")
			s.ExtraPorts = []*agentpb.ProxiedPort{{Port: 6379, Backends: []string{"100.64.0.3:6"}}}
			return s
		}()},
	} {
		got := mk(others...)
		n := ProxyName("env_a", "rdc--m2")
		if got[n].Key(DefaultImage) != base[n].Key(DefaultImage) || got[n].Name != n || len(got) != 1+len(others) {
			t.Errorf("%s: rdc--m2's container changed: %+v", name, got[n])
		}
	}
}

// A node served by HAProxy proxies (no forwarder, hence no agent DNS and no search list) still
// answers the fully qualified sibling name, so one name works on every node.
func TestProxyAnswersSearchDomainName(t *testing.T) {
	ps, err := Plan(&agentpb.ApplyEnvProxies{Envs: []*agentpb.EnvProxy{env("env_a", svc("api", 8080, "100.64.0.2:1"))}})
	if err != nil || len(ps) != 1 {
		t.Fatalf("plan: %v %v", ps, err)
	}
	if !slices.Contains(ps[0].Aliases(), "api.agent.berth.internal") {
		t.Fatalf("aliases %v lack the search-domain name", ps[0].Aliases())
	}
}

// A local service (a routed copy on this node) gets a forwarder route under its search-domain
// name only, never a HAProxy proxy and never the bare alias, which the engine answers.
func TestLocalServiceIsForwarderOnlyAndSearchDomainOnly(t *testing.T) {
	e := env("env_a", svc("db", 5432, "100.64.0.2:1"))
	e.LocalServices = []*agentpb.ProxiedService{svc("api", 8080, "100.64.0.1:2")}
	req := &agentpb.ApplyEnvProxies{Envs: []*agentpb.EnvProxy{e}}
	ps, err := Plan(req)
	if err != nil || len(ps) != 1 || ps[0].Services[0].Alias != "db" {
		t.Fatalf("HAProxy plan must hold the remote service only: %v %v", ps, err)
	}
	fs, err := PlanForward(req)
	if err != nil || len(fs) != 2 {
		t.Fatalf("forward plan: %v %v", fs, err)
	}
	for _, f := range fs {
		switch f.Alias {
		case "api":
			if !slices.Equal(f.Names, []string{"api.agent.berth.internal"}) || len(f.Ports) != 1 || f.Ports[0].Backends[0].String() != "100.64.0.1:2" {
				t.Errorf("local route: %+v", f)
			}
		case "db":
			if !slices.Contains(f.Names, "db") {
				t.Errorf("remote route lost its bare name: %+v", f)
			}
		}
	}
	// The same alias both remote and local, or a local instance alias, is refused.
	e.LocalServices = []*agentpb.ProxiedService{svc("db", 5432, "100.64.0.1:2")}
	if _, err := PlanForward(req); err == nil {
		t.Error("an alias listed as remote and local must be refused")
	}
	local := svc("an--ibbb", 9001, "100.64.0.1:3")
	local.Instance = true
	e.LocalServices = []*agentpb.ProxiedService{local}
	if _, err := PlanForward(req); err == nil {
		t.Error("a local instance alias must be refused")
	}
}
