// Package selfupdate holds what the panel and the agent share to replace their own binary:
// version comparison, the atomic swap next to the running executable, and the restart.
package selfupdate

import (
	"strconv"
	"strings"
)

// Version is a parsed semantic version (vMAJOR.MINOR.PATCH[-PRERELEASE][+BUILD]).
type Version struct {
	Major, Minor, Patch int
	Pre                 []string // dot-separated prerelease identifiers; empty for a release
}

// Parse reads "v1.2.3", "1.2.3", "v1.2.3-rc.1" (build metadata is ignored). ok is false for
// anything else, including "dev".
func Parse(s string) (Version, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	var pre string
	if i := strings.IndexByte(s, '-'); i >= 0 {
		s, pre = s[:i], s[i+1:]
		if pre == "" {
			return Version{}, false
		}
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return Version{}, false
	}
	var n [3]int
	for i, p := range parts {
		v, ok := num(p)
		if !ok {
			return Version{}, false
		}
		n[i] = v
	}
	v := Version{Major: n[0], Minor: n[1], Patch: n[2]}
	if pre != "" {
		for _, id := range strings.Split(pre, ".") {
			if id == "" || strings.Trim(id, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ-") != "" {
				return Version{}, false
			}
			v.Pre = append(v.Pre, id)
		}
	}
	return v, true
}

func num(p string) (int, bool) {
	if p == "" || len(p) > 9 || (len(p) > 1 && p[0] == '0') {
		return 0, false
	}
	v, err := strconv.Atoi(p)
	return v, err == nil && v >= 0
}

// Prerelease reports whether v has prerelease identifiers.
func (v Version) Prerelease() bool { return len(v.Pre) > 0 }

// String formats v with a leading "v".
func (v Version) String() string {
	s := "v" + strconv.Itoa(v.Major) + "." + strconv.Itoa(v.Minor) + "." + strconv.Itoa(v.Patch)
	if len(v.Pre) > 0 {
		s += "-" + strings.Join(v.Pre, ".")
	}
	return s
}

// Compare returns -1, 0 or 1 by semver precedence (a prerelease sorts before its release).
func Compare(a, b Version) int {
	for _, d := range [3]int{a.Major - b.Major, a.Minor - b.Minor, a.Patch - b.Patch} {
		if d != 0 {
			return sign(d)
		}
	}
	switch {
	case len(a.Pre) == 0 && len(b.Pre) == 0:
		return 0
	case len(a.Pre) == 0:
		return 1
	case len(b.Pre) == 0:
		return -1
	}
	for i := 0; i < len(a.Pre) && i < len(b.Pre); i++ {
		if c := comparePre(a.Pre[i], b.Pre[i]); c != 0 {
			return c
		}
	}
	return sign(len(a.Pre) - len(b.Pre))
}

func comparePre(x, y string) int {
	xn, xerr := strconv.Atoi(x)
	yn, yerr := strconv.Atoi(y)
	switch {
	case xerr == nil && yerr == nil:
		return sign(xn - yn)
	case xerr == nil:
		return -1 // numeric identifiers sort before alphanumeric ones
	case yerr == nil:
		return 1
	}
	return strings.Compare(x, y)
}

func sign(d int) int {
	switch {
	case d < 0:
		return -1
	case d > 0:
		return 1
	}
	return 0
}

// Newer reports whether candidate is a valid version greater than current. A current that is
// not a version (a development build) is never upgraded.
func Newer(candidate, current string) bool {
	c, ok := Parse(candidate)
	if !ok {
		return false
	}
	cur, ok := Parse(current)
	if !ok {
		return false
	}
	return Compare(c, cur) > 0
}

// IsRelease reports whether s is a version a binary can be upgraded from ("dev" is not).
func IsRelease(s string) bool {
	_, ok := Parse(s)
	return ok
}
