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

func TestParseCustomPortRanges(t *testing.T) {
	pol := Policy{}
	ranges, canon, err := ParseCustomPortRanges("25565, 1883, 19132, 30000-30005, 30006-30010", pol)
	if err != nil {
		t.Fatalf("valid ranges failed: %v", err)
	}
	if canon != "1883,19132,25565,30000-30010" {
		t.Fatalf("canon = %q, want 1883,19132,25565,30000-30010", canon)
	}
	if len(ranges) != 4 {
		t.Fatalf("len(ranges) = %d, want 4", len(ranges))
	}

	// Hard-blocked ports must always be refused even in platform admin allowlist.
	for _, bad := range []string{
		"22", "80", "443", "1023", "7000", "7001", "8085", "7300", "7301",
		"1880-1890,22", "6999-7002", "32768", "40000-40005", "65536", "30005-30000", "abc",
	} {
		if _, _, err := ParseCustomPortRanges(bad, pol); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("ParseCustomPortRanges(%q) = %v, want ErrInvalid", bad, err)
		}
	}
}

func TestAllowedForService(t *testing.T) {
	pol := Policy{}
	custom, _, err := ParseCustomPortRanges("1883,19132,25565", pol)
	if err != nil {
		t.Fatal(err)
	}
	// Auto range always allowed.
	if err := pol.AllowedForService(20001, nil); err != nil {
		t.Fatalf("20001 should be allowed: %v", err)
	}
	// Custom port rejected without platform allowlist.
	if err := pol.AllowedForService(1883, nil); !errors.Is(err, ErrCustomPortNotAllowed) {
		t.Fatalf("1883 without allowlist = %v, want ErrCustomPortNotAllowed", err)
	}
	// Custom port accepted with platform allowlist.
	if err := pol.AllowedForService(1883, custom); err != nil {
		t.Fatalf("1883 with allowlist = %v", err)
	}
	// Hard-blocked port rejected even if custom slice were somehow crafted.
	if err := pol.AllowedForService(22, []PortRange{{Min: 1, Max: 100}}); !errors.Is(err, ErrPortRange) {
		t.Fatalf("22 should fail ErrPortRange, got %v", err)
	}
	if err := pol.AllowedForService(7000, []PortRange{{Min: 7000, Max: 7001}}); !errors.Is(err, ErrPortReserved) {
		t.Fatalf("7000 should fail ErrPortReserved, got %v", err)
	}
}

func TestAllowedForServiceMessageStatesTheRule(t *testing.T) {
	for _, port := range []int{53, 1023, 65536} {
		err := (Policy{}).AllowedForService(port, nil)
		if !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("%d = %v, want ErrInvalid", port, err)
		}
		msg := err.Error()
		for _, want := range []string{"20000-29999", "platform admin has allowed", "below 1024"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%d message %q misses %q", port, msg, want)
			}
		}
		if strings.Contains(msg, "between 1024 and 65535") {
			t.Errorf("%d message still states the database rule: %q", port, msg)
		}
	}
}

func TestAssignServicePublicPortsUnifiedAndProtocolSeparated(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_a", Slug: "acme"}, "usr_a", &core.OrgKey{}); err != nil {
		t.Fatal(err)
	}
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_b", Slug: "bravo"}, "usr_b", &core.OrgKey{}); err != nil {
		t.Fatal(err)
	}
	if err := st.Org("org_a").CreateService(ctx, &core.Service{ID: "svc_db", ProjectID: "p1", Slug: "db", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Org("org_a").CreateService(ctx, &core.Service{ID: "svc_a", ProjectID: "p1", Slug: "mc"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Org("org_b").CreateService(ctx, &core.Service{ID: "svc_b", ProjectID: "p2", Slug: "app"}); err != nil {
		t.Fatal(err)
	}
	// Database takes (n1, tcp, 25565).
	if err := st.Org("org_a").SetExternalAccess(ctx, &store.ExternalAccess{
		ServiceID: "svc_db", Enabled: true, Port: 25565, NodeID: "n1",
	}); err != nil {
		t.Fatal(err)
	}

	pol := Policy{}
	custom, _, _ := ParseCustomPortRanges("1883,19132", pol)

	// Service B cannot take (n1, tcp, 25565) — collides with DB in org A!
	_, err := AssignServicePublicPorts(ctx, st, "org_b", "svc_b", []core.ServicePublicPort{{
		ID: "pp1", ContainerPort: 25565, Protocol: core.PublicPortTCP, RequestedPort: 25565,
		Mode: core.PublicPortDirect, ListenerNodeID: "n1",
	}}, pol, custom)
	if !errors.Is(err, ErrServicePortTaken) {
		t.Fatalf("TCP collision with DB: got %v, want ErrServicePortTaken", err)
	}

	// Service B CAN take (n1, udp, 25565) because TCP and UDP namespaces are independent.
	got, err := AssignServicePublicPorts(ctx, st, "org_b", "svc_b", []core.ServicePublicPort{
		{ID: "pp_udp", ContainerPort: 19132, Protocol: core.PublicPortUDP, RequestedPort: 25565, Mode: core.PublicPortDirect, ListenerNodeID: "n1"},
		{ID: "pp_auto", ContainerPort: 8080, Protocol: core.PublicPortTCP, RequestedPort: 0, Mode: core.PublicPortForwarded, ListenerNodeID: "n1"},
		{ID: "pp_custom", ContainerPort: 1883, Protocol: core.PublicPortTCP, RequestedPort: 1883, Mode: core.PublicPortForwarded, ProxyProtocol: true, ListenerNodeID: "n1"},
	}, pol, custom)
	if err != nil {
		t.Fatalf("AssignServicePublicPorts failed: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	if got[0].HostPort != 25565 || got[2].HostPort != 1883 {
		t.Fatalf("unexpected explicit ports: %+v", got)
	}
	if got[1].HostPort < AutoMin || got[1].HostPort > AutoMax || got[1].HostPort == 25565 {
		t.Fatalf("unexpected auto port: %d", got[1].HostPort)
	}

	// Validation: UDP cannot use forwarded mode; direct cannot use proxy_protocol.
	if _, err := AssignServicePublicPorts(ctx, st, "org_a", "svc_a", []core.ServicePublicPort{{
		ID: "bad1", ContainerPort: 19132, Protocol: core.PublicPortUDP, Mode: core.PublicPortForwarded, ListenerNodeID: "n1",
	}}, pol, custom); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("UDP forwarded should fail ErrInvalid, got %v", err)
	}
	if _, err := AssignServicePublicPorts(ctx, st, "org_a", "svc_a", []core.ServicePublicPort{{
		ID: "bad2", ContainerPort: 25565, Protocol: core.PublicPortTCP, Mode: core.PublicPortDirect, ProxyProtocol: true, ListenerNodeID: "n1",
	}}, pol, custom); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("direct proxy_protocol should fail ErrInvalid, got %v", err)
	}
}

func TestPublicTCPHost(t *testing.T) {
	h, err := PublicTCPHost("apps.example.com", "acme", "mc")
	if err != nil {
		t.Fatal(err)
	}
	if h != "acme-mc.tcp.apps.example.com" {
		t.Fatalf("got %q", h)
	}
	if _, err := PublicTCPHost("", "acme", "mc"); !errors.Is(err, ErrPlatformHostUnavailable) {
		t.Fatalf("empty base domain: got %v", err)
	}
}

// P1-8: Slice order must never cause an auto port to collide with an explicit RequestedPort
// or a preserved existing auto port appearing later in the slice.
func TestAssignServicePublicPortsSliceOrderNoCollision(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	_ = st.System().CreateOrg(ctx, &core.Org{ID: "org_a", Slug: "acme"}, "usr_a", &core.OrgKey{})
	_ = st.Org("org_a").CreateService(ctx, &core.Service{ID: "svc_order", ProjectID: "p1", Slug: "order"})
	pol := Policy{}

	// Determine what auto port seed index 0 would pick when unconstrained.
	firstSeedPort, ok := pickForSeed("svc_order:tcp:8080:0", nil, pol, 0)
	if !ok {
		t.Fatal("pickForSeed failed")
	}

	// Put auto port at index 0 and explicit RequestedPort == firstSeedPort at index 1!
	got, err := AssignServicePublicPorts(ctx, st, "org_a", "svc_order", []core.ServicePublicPort{
		{ID: "pp_auto", ContainerPort: 8080, Protocol: core.PublicPortTCP, RequestedPort: 0, Mode: core.PublicPortForwarded, ListenerNodeID: "n1"},
		{ID: "pp_explicit", ContainerPort: 8081, Protocol: core.PublicPortTCP, RequestedPort: firstSeedPort, Mode: core.PublicPortForwarded, ListenerNodeID: "n1"},
	}, pol, nil)
	if err != nil {
		t.Fatalf("auto before explicit collided: %v", err)
	}
	if got[1].HostPort != firstSeedPort || got[0].HostPort == firstSeedPort {
		t.Fatalf("unexpected ports: auto=%d explicit=%d (seed=%d)", got[0].HostPort, got[1].HostPort, firstSeedPort)
	}

	// Also test new auto at index 0 with existing preserved auto == firstSeedPort at index 1.
	got2, err := AssignServicePublicPorts(ctx, st, "org_a", "svc_order", []core.ServicePublicPort{
		{ID: "pp_new_auto", ContainerPort: 8080, Protocol: core.PublicPortTCP, RequestedPort: 0, Mode: core.PublicPortForwarded, ListenerNodeID: "n1"},
		{ID: "pp_kept_auto", ContainerPort: 8082, Protocol: core.PublicPortTCP, RequestedPort: 0, HostPort: firstSeedPort, Mode: core.PublicPortForwarded, ListenerNodeID: "n1"},
	}, pol, nil)
	if err != nil {
		t.Fatalf("new auto before preserved auto collided: %v", err)
	}
	if got2[1].HostPort != firstSeedPort || got2[0].HostPort == firstSeedPort {
		t.Fatalf("preserved auto stolen: new=%d kept=%d (seed=%d)", got2[0].HostPort, got2[1].HostPort, firstSeedPort)
	}

	// P0-2: SavePublicPortSettings rejects DefaultUDPRateLimitPPS > 10000.
	if _, err := SavePublicPortSettings(ctx, st.System(), PublicPortSettings{DefaultUDPRateLimitPPS: 10001}, pol); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("DefaultUDPRateLimitPPS 10001 = %v, want ErrInvalid", err)
	}
}
