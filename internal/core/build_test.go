package core

import (
	"strings"
	"testing"
)

func TestIsCommitSHA(t *testing.T) {
	for _, tc := range []struct {
		ref string
		ok  bool
	}{
		{"0123456789abcdef0123456789abcdef01234567", true},
		{strings.Repeat("0", 40), true},
		{strings.Repeat("f", 40), true},
		{"", false},
		{"main", false},
		{"0123456", false},
		{"0123456789ABCDEF0123456789abcdef01234567", false},
		{strings.Repeat("a", 39), false},
		{strings.Repeat("a", 41), false},
		{strings.Repeat("a", 39) + "g", false},
		{strings.Repeat("a", 39) + "\n", false},
		{strings.Repeat("a", 40) + "\n", false},
		{strings.Repeat("a", 39) + "\x00", false},
		{strings.Repeat("a", 38) + "é", false},
	} {
		if got := IsCommitSHA(tc.ref); got != tc.ok {
			t.Errorf("IsCommitSHA(%q) = %v, want %v", tc.ref, got, tc.ok)
		}
	}
}
