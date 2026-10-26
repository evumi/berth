package docker

import "testing"

func TestVolumePrefix(t *testing.T) {
	cases := []struct {
		org, svc, env string
		want          string
		ok            bool
	}{
		{"org_abc", "svc_def", "", "berth-org_abc-svc_def-", true},
		{"org_abc", "svc_def", "env_ghi", "berth-org_abc-svc_def-env_ghi-", true},
		{"", "svc_def", "", "", false},
		{"org_abc", "", "", "", false},
		{"org-abc", "svc_def", "", "", false},     // a '-' would let one id cover another's prefix
		{"org_abc", "svc_def-x", "", "", false},   // ditto
		{"ORG_abc", "svc_def", "", "", false},     // the panel lowercases
		{"org_abc", "svc_def", "../x", "", false}, // never a path
		{"buildkit", "svc_def", "", "", false},    // not a panel id (no prefix_): never system volumes
		{"org_abc", "svc_def", "env_", "", false},
	}
	for _, c := range cases {
		got, err := VolumePrefix(c.org, c.svc, c.env)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("VolumePrefix(%q, %q, %q) = %q, %v; want %q ok=%v", c.org, c.svc, c.env, got, err, c.want, c.ok)
		}
	}
}
