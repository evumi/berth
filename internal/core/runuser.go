package core

import (
	"regexp"
	"strconv"
	"strings"
)

// runUserPart is one side of uid[:gid]: a number, or a name as the image's /etc/passwd or
// /etc/group defines it (the engine resolves it; Berth never passes it through a shell).
var runUserPart = regexp.MustCompile(`^(?:[0-9]{1,10}|[A-Za-z_][A-Za-z0-9_.-]{0,31})$`)

// ValidRunUser reports whether s is acceptable as Service.User: empty (the image's USER), or
// uid[:gid] / name[:group].
func ValidRunUser(s string) bool {
	if s == "" {
		return true
	}
	user, group, hasGroup := strings.Cut(s, ":")
	for i, part := range []string{user, group} {
		if i == 1 && !hasGroup {
			continue
		}
		if !runUserPart.MatchString(part) {
			return false
		}
		if n, err := strconv.ParseUint(part, 10, 64); err == nil && n > 4294967294 {
			return false
		}
	}
	return true
}

// RunUserIsRoot: the user string names root numerically or by name, with any group. Names the
// image maps to uid 0 under another name are not recognised (callers treat that as non-root).
func RunUserIsRoot(s string) bool {
	user, _, _ := strings.Cut(s, ":")
	if user == "root" {
		return true
	}
	n, err := strconv.ParseUint(user, 10, 64)
	return err == nil && n == 0
}
