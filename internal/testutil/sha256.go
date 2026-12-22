// Package testutil provides helpers shared by Berth's tests.
package testutil

import (
	"os"
	"path/filepath"
	"testing"
)

// SHA256Path provides the container's sha256sum command to startup script tests.
// A stock macOS installation has shasum instead.
func SHA256Path(t testing.TB) string {
	t.Helper()
	const path = "/usr/bin:/bin"
	for _, dir := range filepath.SplitList(path) {
		if _, err := os.Stat(filepath.Join(dir, "sha256sum")); err == nil {
			return path
		}
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "sha256sum"), []byte("#!/bin/sh\nexec shasum -a 256 \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin + ":" + path
}
