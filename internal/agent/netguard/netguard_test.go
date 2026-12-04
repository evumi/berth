package netguard

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"
)

func TestPolicy(t *testing.T) {
	self := netip.MustParseAddr("203.0.113.7")
	hosts := func() ([]netip.Addr, error) { return []netip.Addr{self, netip.MustParseAddr("127.0.0.1")}, nil }
	strict := Policy{HostAddrs: hosts}
	lan := Policy{AllowPrivate: true, HostAddrs: hosts}

	always := []string{
		"127.0.0.1", "::1", "0.0.0.0", "::", "169.254.169.254", "fe80::1", "224.0.0.1", "255.255.255.255",
		"100.100.100.200", "168.63.129.16", "fd00:ec2::254", "203.0.113.7",
		"::ffff:127.0.0.1", "::ffff:168.63.129.16", "::168.63.129.16",
		"64:ff9b::7f00:1", "64:ff9b::a83f:8110",
		"64:ff9b:1::a83f:8110", "64:ff9b:1::7f00:1", "64:ff9b:1::10.0.0.1",
		"2002:7f00:1::1", "2002:a83f:8110::1", "0.1.2.3",
	}
	privateOnly := []string{
		"10.0.0.5", "172.16.3.4", "192.168.1.1", "100.64.0.1", "100.127.255.254", "fd7a:115c:a1e0::5",
		"fc00::1", "::ffff:10.0.0.5", "64:ff9b::a00:5",
	}
	public := []string{"140.82.112.3", "2606:4700::1111", "8.8.8.8"}

	for _, s := range always {
		ip := netip.MustParseAddr(s)
		if err := strict.Check(ip); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("strict allowed %s", s)
		}
		if err := lan.Check(ip); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("AllowPrivate allowed %s", s)
		}
	}
	for _, s := range privateOnly {
		ip := netip.MustParseAddr(s)
		if strict.Check(ip) == nil {
			t.Errorf("strict allowed %s", s)
		}
		if err := lan.Check(ip); err != nil {
			t.Errorf("AllowPrivate refused %s: %v", s, err)
		}
	}
	for _, s := range public {
		if err := strict.Check(netip.MustParseAddr(s)); err != nil {
			t.Errorf("refused public %s: %v", s, err)
		}
	}
	if (Policy{AllowLocal: true}).Check(netip.MustParseAddr("127.0.0.1")) != nil {
		t.Error("AllowLocal refused loopback")
	}
	if err := strict.Control(context.Background(), "tcp", "10.0.0.1:443", nil); err == nil || err.Error() != "address not allowed" {
		t.Errorf("Control: %v", err)
	}
}

// With AllowPrivate, the agent's deny list still keeps dials off other tenants' containers:
// the node's bridge subnets on every port, and the published range on the mesh.
func TestPolicyDenyList(t *testing.T) {
	hosts := func() ([]netip.Addr, error) { return nil, nil }
	rules := []Rule{
		{Prefix: netip.MustParsePrefix("172.20.0.0/16")},
		{Prefix: netip.MustParsePrefix("100.64.0.0/10"), MinPort: 32768, MaxPort: 60999},
	}
	var loads int
	dl := &DenyList{Load: func(context.Context) ([]Rule, error) { loads++; return rules, nil }}
	lan := Policy{AllowPrivate: true, HostAddrs: hosts, Deny: dl.Rules}
	refused := []string{"172.20.0.5:443", "172.20.3.9:5432", "100.64.0.3:32801", "[::ffff:172.20.0.5]:80"}
	allowed := []string{"100.64.0.3:443", "10.0.0.5:443", "172.21.0.5:443", "140.82.112.3:443"}
	for _, a := range refused {
		if err := lan.Control(context.Background(), "tcp", a, nil); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("AllowPrivate+Deny allowed %s", a)
		}
	}
	for _, a := range allowed {
		if err := lan.Control(context.Background(), "tcp", a, nil); err != nil {
			t.Errorf("AllowPrivate+Deny refused %s: %v", a, err)
		}
	}
	if loads != 1 {
		t.Errorf("deny list loaded %d times within MaxAge", loads)
	}

	// Not loaded (Docker unreachable): private addresses are refused, public still allowed.
	broken := &DenyList{Load: func(context.Context) ([]Rule, error) { return nil, errors.New("docker down") }}
	p := Policy{AllowPrivate: true, HostAddrs: hosts, Deny: broken.Rules}
	if p.Check(netip.MustParseAddr("10.0.0.5")) == nil {
		t.Error("private allowed without a deny list")
	}
	if err := p.Check(netip.MustParseAddr("140.82.112.3")); err != nil {
		t.Errorf("public refused without a deny list: %v", err)
	}
}

func TestDenyListKeepsRecentRulesOnFailure(t *testing.T) {
	now := time.Unix(1000, 0)
	fail := false
	dl := &DenyList{now: func() time.Time { return now }, Load: func(context.Context) ([]Rule, error) {
		if fail {
			return nil, errors.New("down")
		}
		return []Rule{{Prefix: netip.MustParsePrefix("172.20.0.0/16")}}, nil
	}}
	if _, err := dl.Rules(); err != nil {
		t.Fatal(err)
	}
	fail = true
	now = now.Add(30 * time.Second)
	if r, err := dl.Rules(); err != nil || len(r) != 1 {
		t.Fatalf("recent rules dropped: %v %v", r, err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := dl.Rules(); err == nil {
		t.Fatal("stale rules still served")
	}
}
