package dbexternal

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

func TestAllowed(t *testing.T) {
	pol := Policy{Extra: []int{9000}, More: func() []int { return []int{5000} }}
	for _, c := range []struct {
		port int
		want error
	}{
		{1024, nil}, {5432, nil}, {20000, nil}, {29999, nil}, {32767, nil}, {61000, nil}, {65535, nil},
		{0, ErrPortRange}, {1023, ErrPortRange}, {65536, ErrPortRange}, {-5, ErrPortRange},
		{22, ErrPortRange}, // below 1024 anyway
		{3478, ErrPortReserved}, {7000, ErrPortReserved}, {7001, ErrPortReserved}, {8082, ErrPortReserved},
		{8083, ErrPortReserved}, {8085, ErrPortReserved}, {18080, ErrPortReserved}, {18081, ErrPortReserved},
		{18082, ErrPortReserved}, {18083, ErrPortReserved}, {18443, ErrPortReserved}, {41641, ErrPortReserved},
		{32768, ErrPortReserved}, {45000, ErrPortReserved}, {60999, ErrPortReserved},
		{9000, ErrPortReserved}, {5000, ErrPortReserved},
		{7309, nil}, {7310, ErrPortReserved}, {7373, ErrPortReserved}, {7374, nil}, // shared preview database gateways
	} {
		if err := pol.Allowed(c.port); !errors.Is(err, c.want) && !(err == nil && c.want == nil) {
			t.Errorf("Allowed(%d) = %v, want %v", c.port, err, c.want)
		}
	}
	if !errors.Is(ErrPortReserved, core.ErrInvalid) || !errors.Is(ErrPortTaken, core.ErrConflict) {
		t.Fatal("sentinels")
	}
}

func TestParseCIDRs(t *testing.T) {
	for _, c := range []struct {
		in   []string
		want string
		open bool
		bad  int // index of the bad entry, -1 none
	}{
		{nil, "", true, -1},
		{[]string{}, "", true, -1},
		{[]string{"203.0.113.7"}, "203.0.113.7/32", false, -1},
		{[]string{"10.1.2.3/8", "10.0.0.0/8", "2001:db8::1", "2001:DB8::/32"}, "10.0.0.0/8,2001:db8::/32,2001:db8::1/128", false, -1},
		{[]string{"::ffff:198.51.100.0/120"}, "198.51.100.0/24", false, -1},
		{[]string{"::ffff:1.2.3.4"}, "1.2.3.4/32", false, -1},
		{[]string{"0.0.0.0/0"}, "0.0.0.0/0", true, -1},
		{[]string{"192.0.2.0/24", "::/0"}, "192.0.2.0/24,::/0", true, -1},
		{[]string{"10.0.0.0/8", "nope"}, "", false, 1},
		{[]string{"10.0.0.0/33"}, "", false, 0},
		{[]string{""}, "", false, 0},
		{[]string{"fe80::1%eth0"}, "", false, 0},
		{[]string{"fe80::1%eth0/64"}, "", false, 0},
		{[]string{"10.0.0.0/8 -j ACCEPT"}, "", false, 0},
		{[]string{strings.Repeat("1", 100)}, "", false, 0},
	} {
		out, open, err := ParseCIDRs(c.in)
		if c.bad >= 0 {
			var ce *CIDRError
			if !errors.As(err, &ce) || ce.Index != c.bad {
				t.Errorf("%v: err %v, want index %d", c.in, err, c.bad)
			}
			continue
		}
		if err != nil || strings.Join(out, ",") != c.want || open != c.open {
			t.Errorf("%v = %v %v %v, want %s %v", c.in, out, open, err, c.want, c.open)
		}
	}
	many := make([]string, MaxCIDRs+1)
	for i := range many {
		many[i] = "10.0.0.1"
	}
	if _, _, err := ParseCIDRs(many); err == nil {
		t.Fatal("too many entries accepted")
	}
	if !OpenToAll(nil) || !OpenToAll([]string{"::/0"}) || OpenToAll([]string{"10.0.0.0/8"}) {
		t.Fatal("OpenToAll")
	}
}

func TestAssign(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	org := "org_a"
	mustDo(t, st.System().CreateOrg(ctx, &core.Org{ID: org, Slug: "a"}, "usr_1", nil))
	os := st.Org(org)
	mk := func(id string) {
		mustDo(t, os.CreateService(ctx, &core.Service{ID: id, ProjectID: "prj", Slug: id, Name: id, Source: core.Source{Type: core.SourceDatabase}}))
	}
	mk("svc_1")
	mk("svc_2")
	mk("svc_3")
	pol := Policy{}

	a := &store.ExternalAccess{ServiceID: "svc_1", Enabled: true, NodeID: "n1"}
	mustDo(t, Assign(ctx, st, org, a, pol))
	if a.Port < AutoMin || a.Port > AutoMax {
		t.Fatalf("auto port %d", a.Port)
	}
	first := a.Port
	// Auto keeps a free current port.
	mustDo(t, Assign(ctx, st, org, a, pol))
	if a.Port != first {
		t.Fatalf("auto moved %d -> %d", first, a.Port)
	}
	// Custom: taken on the node.
	b := &store.ExternalAccess{ServiceID: "svc_2", Enabled: true, RequestedPort: first, NodeID: "n1"}
	if err := Assign(ctx, st, org, b, pol); !errors.Is(err, ErrPortTaken) {
		t.Fatalf("taken: %v", err)
	}
	// Free on another node.
	b.NodeID = "n2"
	mustDo(t, Assign(ctx, st, org, b, pol))
	// Not placed: nothing is reserved yet, so a port used on some node is accepted (it is
	// checked on the node the database lands on), and the unplaced row blocks nobody.
	c := &store.ExternalAccess{ServiceID: "svc_3", Enabled: true, RequestedPort: first}
	mustDo(t, Assign(ctx, st, org, c, pol))
	if used, _ := st.System().ExternalPortsInUse(ctx, "n3", ""); len(used) != 0 {
		t.Fatalf("unplaced row reserves %v on n3", used)
	}
	if err := Assign(ctx, st, org, &store.ExternalAccess{ServiceID: "svc_3", Enabled: true, RequestedPort: first, NodeID: "n1"}, pol); !errors.Is(err, ErrPortTaken) {
		t.Fatal("placement on a node where the port is taken must fail")
	}
	// Auto on a node where the current port is taken picks another one.
	c = &store.ExternalAccess{ServiceID: "svc_3", Enabled: true, Port: first, NodeID: "n1"}
	mustDo(t, Assign(ctx, st, org, c, pol))
	if c.Port == first || c.Port < AutoMin || c.Port > AutoMax {
		t.Fatalf("auto repick %d", c.Port)
	}
	// Reserved custom ports never get stored.
	d := &store.ExternalAccess{ServiceID: "svc_3", Enabled: true, RequestedPort: 7000}
	if err := Assign(ctx, st, org, d, pol); !errors.Is(err, ErrPortReserved) {
		t.Fatalf("reserved: %v", err)
	}
	// The node's own edge port (as its agent reported it) is reserved there, not elsewhere.
	mustDo(t, st.System().UpsertNode(ctx, &core.Node{ID: "n_edge", Status: core.NodeOnline, EdgeProxy: true, EdgePort: 21090}))
	e := &store.ExternalAccess{ServiceID: "svc_3", Enabled: true, RequestedPort: 21090, NodeID: "n_edge"}
	if err := Assign(ctx, st, org, e, pol); !errors.Is(err, ErrPortReserved) {
		t.Fatalf("edge port of the node: %v", err)
	}
	e.NodeID = "n2"
	mustDo(t, Assign(ctx, st, org, e, pol))
	// Disabled rows are stored without a reservation.
	a.Enabled = false
	mustDo(t, Assign(ctx, st, org, a, pol))
	b2 := &store.ExternalAccess{ServiceID: "svc_2", Enabled: true, RequestedPort: first, NodeID: "n1"}
	mustDo(t, Assign(ctx, st, org, b2, pol))
}

func TestPickExhausted(t *testing.T) {
	var used []int
	for p := AutoMin; p <= AutoMax; p++ {
		used = append(used, p)
	}
	if _, ok := pick("svc", used, Policy{}, 0); ok {
		t.Fatal("picked from a full range")
	}
	if p, ok := pick("svc", used[:len(used)-1], Policy{}, 3); !ok || p != AutoMax {
		t.Fatalf("last free port: %d %v", p, ok)
	}
}

func TestRunPortsAndPortOf(t *testing.T) {
	if RunPorts(nil, 5432) != nil || RunPorts(&store.ExternalAccess{Enabled: false, Port: 1}, 5432) != nil {
		t.Fatal("disabled access must not publish")
	}
	p := RunPorts(&store.ExternalAccess{Enabled: true, Port: 20001, AllowCIDRs: []string{"10.0.0.0/8"}}, 5432)
	if len(p) != 1 || p[0].GetContainerPort() != 5432 || p[0].GetHostPort() != 20001 || p[0].GetAllowCidrs()[0] != "10.0.0.0/8" {
		t.Fatalf("run ports %v", p)
	}
	for in, want := range map[string]int{"127.0.0.1:7000": 7000, ":7001": 7001, "[::1]:5000": 5000, "host:80": 80, "": 0, "nope": 0} {
		if got := PortOf(in); got != want {
			t.Errorf("PortOf(%q) = %d", in, got)
		}
	}
}

// PlatformHost used to be duplicated (api/external.go and deploy/external_tls.go), with
// different parameter orders and different empty-input handling (one silently returned "",
// the other never checked at all). All three inputs are required now.
func TestPlatformHost(t *testing.T) {
	for _, tc := range []struct{ base, slug, label, want string }{
		{"example.com", "acme", "mydb", "acme-mydb.db.example.com"},
		{"", "acme", "mydb", ""},
		{"example.com", "", "mydb", ""},
		{"example.com", "acme", "", ""},
		{"", "", "", ""},
	} {
		got, err := PlatformHost(tc.base, tc.slug, tc.label)
		if tc.want == "" {
			if err == nil || !errors.Is(err, core.ErrInvalid) {
				t.Errorf("PlatformHost(%q,%q,%q) = %q, %v; want ErrPlatformHostUnavailable", tc.base, tc.slug, tc.label, got, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("PlatformHost(%q,%q,%q) = %q, %v; want %q, nil", tc.base, tc.slug, tc.label, got, err, tc.want)
		}
	}
}

// A listener that was deselected still holds its port on that node until its drain ends: no
// other database may be given the port meanwhile (its publication would fail to bind).
func TestAssignAvoidsDrainingIngressPorts(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	org := "org_a"
	mustDo(t, st.System().CreateOrg(ctx, &core.Org{ID: org, Slug: "a"}, "usr_1", nil))
	os := st.Org(org)
	for _, id := range []string{"svc_1", "svc_2"} {
		mustDo(t, os.CreateService(ctx, &core.Service{ID: id, ProjectID: "prj", Slug: id, Name: id, Source: core.Source{Type: core.SourceDatabase}}))
	}
	draining := map[string][]int{"n1": {25000}}
	pol := Policy{Draining: func(node, except string) []int { return draining[node] }}

	if err := Assign(ctx, st, org, &store.ExternalAccess{ServiceID: "svc_1", Enabled: true, RequestedPort: 25000, NodeID: "n1"}, pol); !errors.Is(err, ErrPortTaken) {
		t.Fatalf("custom port of a draining listener: %v", err)
	}
	// Auto: a current port that is draining on the node is replaced.
	a := &store.ExternalAccess{ServiceID: "svc_1", Enabled: true, Port: 25000, NodeID: "n1"}
	mustDo(t, Assign(ctx, st, org, a, pol))
	if a.Port == 25000 {
		t.Fatal("auto kept a draining port")
	}
	// Other nodes and a finished drain are unaffected.
	mustDo(t, Assign(ctx, st, org, &store.ExternalAccess{ServiceID: "svc_2", Enabled: true, RequestedPort: 25000, NodeID: "n2"}, pol))
	delete(draining, "n1")
	mustDo(t, Assign(ctx, st, org, &store.ExternalAccess{ServiceID: "svc_1", Enabled: true, RequestedPort: 25000, NodeID: "n1"}, pol))
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
