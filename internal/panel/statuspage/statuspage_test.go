package statuspage

import "testing"

func TestComputeOverallStatus(t *testing.T) {
	cases := []struct {
		name           string
		active, dn, dg int
		impact         string
		want           string
	}{
		{"all ok", 3, 0, 0, "", "operational"},
		{"none impact ok", 2, 0, 0, "none", "operational"},
		{"minor incident", 2, 0, 0, "minor", "degraded"},
		{"degraded monitor", 2, 0, 1, "", "degraded"},
		{"one down of two", 2, 1, 0, "", "partial_outage"},
		{"major incident", 2, 0, 0, "major", "partial_outage"},
		{"all down", 2, 2, 0, "", "major_outage"},
		{"critical incident", 2, 0, 0, "critical", "major_outage"},
		{"no monitors no incident", 0, 0, 0, "", "operational"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := computeOverallStatus(tc.active, tc.dn, tc.dg, tc.impact); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestValidSlug(t *testing.T) {
	for _, ok := range []string{"acme-status", "abc", "status-2026"} {
		if _, err := validSlug(ok); err != nil {
			t.Errorf("validSlug(%q) unexpected error: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "ab", "api", "admin", "status", "-bad", "bad-", "Bad_Slug", "a/b"} {
		if _, err := validSlug(bad); err == nil {
			t.Errorf("validSlug(%q) expected error", bad)
		}
	}
}
