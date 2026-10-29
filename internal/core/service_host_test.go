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
