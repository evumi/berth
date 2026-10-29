package ids

import (
	"strings"
	"testing"
)

func TestOrganizationNamespace(t *testing.T) {
	for _, s := range []string{"evumi", "a12345", "12345678"} {
		if !OrgSlug(s) {
			t.Errorf("rejected %q", s)
		}
		id := NewService(s)
		if !strings.HasPrefix(id, "svc_"+s+"_") || len(id) != len(s)+11 || !Valid(Service, id) {
			t.Errorf("bad service ID %q", id)
		}
	}
	for _, s := range []string{"", "abcd", "abcdefghi", "ADMIN", "admin", "super", "support", "system", "a-bcd", "a_bcde", "中文abc"} {
		if OrgSlug(s) {
			t.Errorf("accepted %q", s)
		}
	}
	for _, id := range []string{"svc_evumi_abcde", "svc_evumi_abcdefg", "svc_evumi_ABCDE2", "svc_evumi_000000", "svc_admin_abcdef", "svc_evumi_abc_def"} {
		if Valid(Service, id) {
			t.Errorf("accepted %q", id)
		}
	}
	if id := NewService("legacy-org"); len(id) != 24 || !Valid(Service, id) {
		t.Fatalf("legacy compatibility: %q", id)
	}
}

func TestNew(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range []string{User, Org, Project, Environment, Service, Deployment, Instance, Variable, Domain, Node, JoinToken, Certificate, Audit, GitHubInst} {
		for i := 0; i < 100; i++ {
			id := New(p)
			if len(id) != len(p)+21 || !Valid(p, id) {
				t.Fatalf("bad id %q", id)
			}
			if seen[id] {
				t.Fatalf("duplicate %q", id)
			}
			seen[id] = true
		}
	}
	for _, bad := range []string{"", "prj_", "prj_ABCDEFGHIJKLMNOPQRST", "svc_abcdefghijklmnopqrst", "prj_abcdefghijklmnopqrs1"} {
		if Valid(Project, bad) {
			t.Errorf("Valid(%q) = true", bad)
		}
	}
}
