package duckdb

import (
	"strings"
	"testing"
)

func TestSameRelease(t *testing.T) {
	tag, digest := "ghcr.io/evumi/evumi:0.2.21", ReleaseDigests["ghcr.io/evumi/evumi:0.2.21"]
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{tag, digest, true}, {digest, tag, true}, {digest, digest, true},
		{"ghcr.io/evumi/evumi:0.2.21-object-storage", digest, false},
		{"ghcr.io/evumi/evumi:0.2.19", digest, false}, {"", "", true}, {"", digest, false},
	} {
		if got := SameRelease(tc.a, tc.b); got != tc.want {
			t.Errorf("SameRelease(%q, %q) = %v", tc.a, tc.b, got)
		}
	}
	// Every pinned evumi-v1 tag resolves to a reviewed digest.
	for tag, d := range ReleaseDigests {
		if !strings.HasPrefix(d, "ghcr.io/evumi/evumi@sha256:") || len(d) != len("ghcr.io/evumi/evumi@sha256:")+64 {
			t.Errorf("%s: %s", tag, d)
		}
	}
}
