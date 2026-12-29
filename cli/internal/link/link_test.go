package link

import (
	"testing"

	"github.com/evumi/berth/cli/catalog"
)

func TestFillKeepsLinkedIDsConsistent(t *testing.T) {
	full := IDs{Org: "org_a", Project: "prj_a", Service: "svc_a", Env: "env_staging"}
	for _, tc := range []struct {
		name              string
		link, given, want IDs
	}{
		{"nothing named", full, IDs{}, full},
		{"same service", full, IDs{Service: "svc_a"}, full},
		{"other service", full, IDs{Service: "svc_b"}, IDs{Org: "org_a", Service: "svc_b"}},
		{"other project", full, IDs{Project: "prj_b"}, IDs{Org: "org_a", Project: "prj_b"}},
		{"other organization", full, IDs{Org: "org_b"}, IDs{Org: "org_b"}},
		{"explicit environment", full, IDs{Env: "env_b"}, IDs{Org: "org_a", Project: "prj_a", Service: "svc_a", Env: "env_b"}},
		{"project-wide link", IDs{Org: "org_a", Project: "prj_a", Env: "env_staging"}, IDs{Service: "svc_b"},
			IDs{Org: "org_a", Project: "prj_a", Service: "svc_b", Env: "env_staging"}},
		{"unknown linked project", IDs{Org: "org_a", Service: "svc_a", Env: "env_staging"}, IDs{Project: "prj_b"},
			IDs{Org: "org_a", Project: "prj_b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.link.Fill(tc.given); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestNeedsExplicit(t *testing.T) {
	for _, tc := range []struct {
		command, param string
		want           bool
	}{
		{"service delete", "service", true},
		{"service delete", "org", false},
		{"project delete", "project", true},
		{"static publish-files", "service", true},
		{"static publish-files", "env", false},
		{"service get", "service", false},
		{"logs", "service", false},
	} {
		cmd, ok := catalog.Lookup(tc.command)
		if !ok {
			t.Fatalf("no command %q", tc.command)
		}
		if got := NeedsExplicit(cmd, tc.param); got != tc.want {
			t.Errorf("%s --%s: got %v, want %v", tc.command, tc.param, got, tc.want)
		}
	}
	// A command on the organization itself has no other target.
	for _, cmd := range catalog.All() {
		if !cmd.Destructive {
			continue
		}
		covered := false
		for _, p := range cmd.Params {
			if p.In == catalog.InPath && (p.EnvDefault == "" || NeedsExplicit(cmd, p.Name)) {
				covered = true
			}
		}
		paths := false
		for _, p := range cmd.Params {
			paths = paths || p.In == catalog.InPath
		}
		if paths && !covered {
			t.Errorf("%s can be aimed by a link alone", cmd.Name)
		}
	}
}
