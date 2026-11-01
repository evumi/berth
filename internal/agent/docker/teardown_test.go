package docker

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/panel/ids"
)

func TestVolumePrefix(t *testing.T) {
	cases := []struct {
		org, svc, env string
		want          string
		ok            bool
	}{
		{"org_abc", "svc_def", "", "berth-org_abc-svc_def-", true},
		{"org_abc", "svc_def", "env_ghi", "berth-org_abc-svc_def-env_ghi-", true},
		// Org-scoped service ids (svc_<org slug>_<suffix>), as the field's svc_evumi_...
		{"org_abc", "svc_evumi_ab2c7d", "", "berth-org_abc-svc_evumi_ab2c7d-", true},
		{"org_abc", "svc_evumi_ab2c7d", "env_ghi", "berth-org_abc-svc_evumi_ab2c7d-env_ghi-", true},
		{"", "svc_def", "", "", false},
		{"org_abc", "", "", "", false},
		{"org-abc", "svc_def", "", "", false},     // a '-' would let one id cover another's prefix
		{"org_abc", "svc_def-x", "", "", false},   // ditto
		{"ORG_abc", "svc_def", "", "", false},     // the panel lowercases
		{"org_abc", "svc_def", "../x", "", false}, // never a path
		{"buildkit", "svc_def", "", "", false},    // not a panel id (no prefix_): never system volumes
		{"org_abc", "svc_def", "env_", "", false},
		// The scoped form is a service id only, and exactly that shape.
		{"org_evumi_ab2c7d", "svc_def", "", "", false},
		{"org_abc", "svc_def", "env_evumi_ab2c7d", "", false},
		{"org_abc", "dep_evumi_ab2c7d", "", "", false},
		{"org_abc", "svc_evumi_ab2c7", "", "", false},      // suffix too short
		{"org_abc", "svc_evumi_ab2c7d8", "", "", false},    // too long, and 8 is not base32
		{"org_abc", "svc_evu_ab2c7d", "", "", false},       // slug too short
		{"org_abc", "svc_evumi_ab2c7d_x", "", "", false},   // a third '_'
		{"org_abc", "svc_evumi-x_ab2c7d", "", "", false},   // '-' in the slug
		{"org_abc", "svc_evumi_AB2C7D", "", "", false},     // the panel lowercases
		{"org_abc", "svc_evumi_ab2c7d-", "", "", false},    // would cover svc_evumi_ab2c7d-<anything>
		{"org_abc", "svc_evumi_ab2c7d/..", "", "", false},  // never a path
		{"org_abc", "svc_evumi_ab2c7d\n", "", "", false},   // no trailing newline ($ is end of text)
		{"org_abc", "svc__ab2c7d", "", "", false},          // empty slug
		{"org_abc", "svc_evumi_ab2c7d*", "", "", false},    // no filter metacharacters
		{"org_abc", "svc_evumi_ab2c7d env", "", "", false}, // no spaces
	}
	for _, c := range cases {
		got, err := VolumePrefix(c.org, c.svc, c.env)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("VolumePrefix(%q, %q, %q) = %q, %v; want %q ok=%v", c.org, c.svc, c.env, got, err, c.want, c.ok)
		}
	}
}

// Every id the panel generates passes the agent's teardown checks, both service id formats
// included, so a deleted service's volumes can always be removed.
func TestTeardownAcceptsGeneratedIDs(t *testing.T) {
	for range 200 {
		org, env := ids.New(ids.Org), ids.New(ids.Environment)
		for _, svc := range []string{ids.New(ids.Service), ids.NewService("evumi"), ids.NewService("a1b2c3d4")} {
			p, err := VolumePrefix(org, svc, env)
			if err != nil {
				t.Fatalf("VolumePrefix(%q, %q, %q): %v", org, svc, env, err)
			}
			if p != "berth-"+org+"-"+svc+"-"+env+"-" {
				t.Fatalf("prefix %q", p)
			}
		}
	}
}

// Two services whose ids share a prefix never share a volume prefix: one service's teardown
// cannot match the other's volumes.
func TestVolumePrefixIsExactForSimilarIDs(t *testing.T) {
	a, err := VolumePrefix("org_abc", "svc_evumi_ab2c7d", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{
		"berth-org_abc-svc_evumi_ab2c7dx-env_x-data",
		"berth-org_abc-svc_evumi_ab2c7-env_x-data",
		"berth-org_abcd-svc_evumi_ab2c7d-env_x-data", // another org's id extending this one
		"berth-org_ab-svc_evumi_ab2c7d-env_x-data",
	} {
		if strings.HasPrefix(other, a) {
			t.Fatalf("%q matches %q", other, a)
		}
	}
	if !strings.HasPrefix("berth-org_abc-svc_evumi_ab2c7d-env_x-data", a) {
		t.Fatal("own volume not matched")
	}
}
