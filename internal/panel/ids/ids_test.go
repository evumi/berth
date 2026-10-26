package ids

import "testing"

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
