package core

import (
	"fmt"
	"path"
	"strings"
	"unicode"
)

// ForbiddenMountPrefixes are system directories no volume may be mounted at or under.
var ForbiddenMountPrefixes = []string{"/proc", "/sys", "/dev", "/etc", "/run", "/var/run", "/boot", "/bin", "/sbin", "/lib", "/lib64", "/usr"}

// MountPathProblem is the message returned for a refused mount path. The leading text is
// matched by clients; keep it.
var MountPathProblem = "mount_path must be a clean absolute path outside system directories (" + strings.Join(ForbiddenMountPrefixes, " ") + ")"

// ValidMountPath checks a volume mount path. It is shared by the API, the compose importer and
// templates so all three refuse the same paths.
func ValidMountPath(p string) error {
	bad := len(p) > 512 || !strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "/" ||
		strings.ContainsFunc(p, func(r rune) bool { return unicode.IsControl(r) }) || strings.Contains(p, ":")
	if !bad {
		for _, f := range ForbiddenMountPrefixes {
			if p == f || strings.HasPrefix(p, f+"/") {
				bad = true
				break
			}
		}
	}
	if bad {
		return fmt.Errorf("%s", MountPathProblem)
	}
	return nil
}
