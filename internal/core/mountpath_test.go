package core

import (
	"strings"
	"testing"
)

func TestValidMountPath(t *testing.T) {
	for _, p := range []string{"/data", "/var/lib/postgresql/data", "/app/uploads", "/usrdata", "/etcd"} {
		if err := ValidMountPath(p); err != nil {
			t.Errorf("%q rejected: %v", p, err)
		}
	}
	for _, p := range []string{"", "/", "data", "/proc", "/sys/fs", "/var/run/docker.sock", "/etc/app/data", "/usr", "/a/../b", "/a:/b", "/a\x00b", "//x"} {
		err := ValidMountPath(p)
		if err == nil {
			t.Errorf("%q accepted", p)
			continue
		}
		// Clients match the leading text; the refused directories are named after it.
		if !strings.HasPrefix(err.Error(), "mount_path must be a clean absolute path outside system directories") || !strings.Contains(err.Error(), "/etc") {
			t.Errorf("message %q", err)
		}
	}
}
