package core

import (
	"slices"
	"testing"
)

func TestEnvironmentServiceHostnames(t *testing.T) {
	for _, tc := range []struct {
		kind       EnvKind
		code, want string
	}{
		{EnvProduction, "abc234", "svc-evumi-rdn65n.pro.env-abc234.berth.internal"},
		{EnvPreview, "abc234", "svc-evumi-rdn65n.env-abc234.berth.internal"},
		{EnvProduction, "", "svc-evumi-rdn65n.env-legacy.berth.internal"},
	} {
		e := Environment{ID: "env_legacy", Kind: tc.kind, DNSCode: tc.code, Name: "original"}
		if got := e.ServiceHostname("svc_evumi_rdn65n"); got != tc.want {
			t.Fatalf("got %s want %s", got, tc.want)
		}
		if !slices.Contains(e.ServiceHostnames("svc_evumi_rdn65n"), "svc-evumi-rdn65n.env-legacy.berth.internal") {
			t.Fatal("legacy hostname removed")
		}
		e.Name = "renamed"
		if e.ServiceHostname("svc_evumi_rdn65n") != tc.want {
			t.Fatal("rename changed address")
		}
	}
	for _, code := range []string{"abcdefg", "abc12d", "ABC234", "ab.cde", "abc-23"} {
		if ValidEnvironmentDNSCode(code) {
			t.Fatalf("accepted %q", code)
		}
	}
}

func TestLegacyServiceDNSIdentityAndCompatibility(t *testing.T) {
	s := Service{ID: "svc_ud2u7yn4makp4fonugfu", DNSLabel: "svc-team-a-abc234"}
	for _, kind := range []EnvKind{EnvProduction, EnvPreview} {
		e := Environment{ID: "env_original", Kind: kind, DNSCode: "def567"}
		hosts := s.ServiceHostnames(e)
		if len(hosts) != 3 || hosts[0] != e.ServiceHostname(s.DNSLabel) || hosts[1] != e.ServiceHostname(s.ID) || hosts[2] != ServiceHostname(s.ID, e.ID) {
			t.Fatalf("compatibility aliases: %v", hosts)
		}
		s.Name, s.Slug = "renamed", "renamed"
		if s.ServiceHostname(e) != hosts[0] {
			t.Fatal("rename changed DNS")
		}
	}
	for _, bad := range []string{"svc-evumi-abc234.evil", "svc--abc234", "svc-foo-123456", "svc-Foo-abc234", "svc-foo--abc234"} {
		if ValidServiceDNSLabel(bad) {
			t.Fatalf("accepted %q", bad)
		}
	}
}
