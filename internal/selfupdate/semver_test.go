package selfupdate

import "testing"

func TestCompare(t *testing.T) {
	ordered := []string{
		"v0.0.1", "v0.0.2", "v0.1.0-alpha", "v0.1.0-alpha.1", "v0.1.0-alpha.beta", "v0.1.0-beta",
		"v0.1.0-beta.2", "v0.1.0-beta.11", "v0.1.0-rc.1", "v0.1.0", "v0.1.1", "v0.10.0", "v1.0.0",
	}
	for i := range ordered {
		for j := range ordered {
			a, ok1 := Parse(ordered[i])
			b, ok2 := Parse(ordered[j])
			if !ok1 || !ok2 {
				t.Fatalf("parse %q %q", ordered[i], ordered[j])
			}
			want := sign(i - j)
			if got := Compare(a, b); got != want {
				t.Errorf("Compare(%s, %s) = %d, want %d", ordered[i], ordered[j], got, want)
			}
		}
	}
}

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		in   string
		ok   bool
		want string
	}{
		{"v1.2.3", true, "v1.2.3"},
		{"1.2.3", true, "v1.2.3"},
		{"v1.2.3-rc.1", true, "v1.2.3-rc.1"},
		{"v1.2.3+build.5", true, "v1.2.3"},
		{"dev", false, ""},
		{"", false, ""},
		{"v1.2", false, ""},
		{"v1.2.3-", false, ""},
		{"v01.2.3", false, ""},
		{"v1.2.3-rc..1", false, ""},
		{"v1.2.3-rc/1", false, ""},
		{"v1.2.x", false, ""},
	} {
		v, ok := Parse(tc.in)
		if ok != tc.ok || (ok && v.String() != tc.want) {
			t.Errorf("Parse(%q) = %v %v, want %q %v", tc.in, v, ok, tc.want, tc.ok)
		}
	}
}

func TestNewer(t *testing.T) {
	for _, tc := range []struct {
		cand, cur string
		want      bool
	}{
		{"v0.0.2", "v0.0.1", true},
		{"v0.0.1", "v0.0.1", false},
		{"v0.0.1", "v0.0.2", false},
		{"v0.1.0-rc.1", "v0.0.9", true},
		{"v0.1.0", "v0.1.0-rc.1", true},
		{"v0.0.2", "dev", false}, // development builds are never offered an update
		{"garbage", "v0.0.1", false},
	} {
		if got := Newer(tc.cand, tc.cur); got != tc.want {
			t.Errorf("Newer(%s, %s) = %v, want %v", tc.cand, tc.cur, got, tc.want)
		}
	}
}
