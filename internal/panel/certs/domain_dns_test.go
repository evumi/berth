package certs

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

type dnsTestNodes []core.Node

func (n dnsTestNodes) ListNodes(context.Context) ([]core.Node, error) { return n, nil }

type dnsTestResolver struct {
	ips    map[string][]netip.Addr
	errors map[string]error
}

func (r dnsTestResolver) LookupNetIP(_ context.Context, family, host string) ([]netip.Addr, error) {
	return r.ips[family+":"+host], r.errors[family+":"+host]
}
func TestDomainDNSChecksAllAnswers(t *testing.T) {
	nodes := dnsTestNodes{
		{Name: "US", Ingress: true, Status: core.NodeOnline, PublicIP: "203.0.113.1"},
		{Name: "HK", Ingress: true, Status: core.NodeOnline, PublicIP: "203.0.113.2", PublicAddress: "2001:db8::1"},
		{Name: "worker", Status: core.NodeOnline, PublicIP: "203.0.113.3"},
		{Name: "offline", Ingress: true, Status: core.NodeOffline, PublicIP: "203.0.113.4"},
	}
	tests := []struct {
		name   string
		v4, v6 []string
		err    error
		want   string
	}{
		{name: "missing", want: "not_found"},
		{name: "NXDOMAIN", err: &net.DNSError{IsNotFound: true}, want: "not_found"},
		{name: "one ingress", v4: []string{"203.0.113.1"}, want: "ok"},
		{name: "multiple ingress", v4: []string{"203.0.113.1", "203.0.113.2"}, v6: []string{"2001:db8::1"}, want: "ok"},
		{name: "mixed stale A", v4: []string{"203.0.113.1", "203.0.113.9"}, want: "mismatch"},
		{name: "stale AAAA", v4: []string{"203.0.113.1"}, v6: []string{"2001:db8::9"}, want: "mismatch"},
		{name: "AAAA lookup error", v4: []string{"203.0.113.1"}, err: errors.New("servfail"), want: "error"},
		{name: "worker not ingress", v4: []string{"203.0.113.3"}, want: "mismatch"},
		{name: "offline ingress", v4: []string{"203.0.113.4"}, want: "mismatch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := dnsTestResolver{ips: map[string][]netip.Addr{}, errors: map[string]error{"ip6:custom.test": tt.err}}
			for _, ip := range tt.v4 {
				r.ips["ip4:custom.test"] = append(r.ips["ip4:custom.test"], netip.MustParseAddr(ip))
			}
			for _, ip := range tt.v6 {
				r.ips["ip6:custom.test"] = append(r.ips["ip6:custom.test"], netip.MustParseAddr(ip))
			}
			got, err := (DomainDNSChecker{Nodes: nodes, Resolver: r}).Check(context.Background(), "custom.test")
			if err != nil || got.Status != tt.want || len(got.Expected) != 3 {
				t.Fatalf("%+v %v", got, err)
			}
		})
	}
}

func TestDomainDNSGatesOrdersAndRechecks(t *testing.T) {
	m, iss, st, _, _ := newTestManager(t, true, 0)
	status := "not_found"
	checked := 0
	m.cfg.CheckDomainDNS = func(context.Context, string) (*DomainDNSResult, error) {
		checked++
		return &DomainDNSResult{Status: status, Message: "DNS not configured"}, nil
	}
	ctx := context.Background()
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	for _, call := range iss.takeCalls() {
		if call == "shop.example.org" {
			t.Fatal("ACME was called before DNS passed")
		}
	}
	ds, _ := st.Org("org1").Domains(ctx, "s1", "e1")
	var d core.Domain
	for _, item := range ds {
		if item.ID == "d1" {
			d = item
		}
	}
	if d.CertStatus != "waiting_dns" || checked != 1 {
		t.Fatalf("status=%s checks=%d", d.CertStatus, checked)
	}
	status = "ok"
	result, err := m.RecheckDomainDNS(ctx, d)
	if err != nil || result.Status != "ok" {
		t.Fatalf("%+v %v", result, err)
	}
	if len(iss.takeCalls()) != 0 {
		t.Fatal("recheck issued directly")
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	calls := iss.takeCalls()
	if len(calls) != 1 || calls[0] != "shop.example.org" || checked != 3 {
		t.Fatalf("calls=%v checks=%d", calls, checked)
	}
}

func TestReaddedDomainRetainsBackoffReason(t *testing.T) {
	m, iss, st, _, _ := newTestManager(t, true, 0)
	ctx := context.Background()
	iss.fail["shop.example.org"] = errors.New("fixture ACME failure")
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	iss.takeCalls()
	if err := st.Org("org1").DeleteDomain(ctx, "d1"); err != nil {
		t.Fatal(err)
	}
	d := core.Domain{ID: "replacement", OrgID: "org1", ServiceID: "s1", EnvironmentID: "e1", Hostname: "shop.example.org", CertStatus: "pending"}
	if err := st.Org("org1").CreateDomain(ctx, &d); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(iss.takeCalls()) != 0 {
		t.Fatal("readdition bypassed ACME backoff")
	}
	if got := domainStatus(t, st)[d.ID]; !strings.HasPrefix(got, "failed:fixture ACME failure") {
		t.Fatalf("silent pending: %s", got)
	}
}
