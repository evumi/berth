//go:build !unix && !windows

package cli

import (
	"io/fs"
	"os"
)

// Filesystems without a link count cannot verify this input.
func singleStaticLink(*os.File, fs.FileInfo) bool { return false }
