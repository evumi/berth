//go:build unix

package cli

import (
	"io/fs"
	"os"
	"syscall"
)

func singleStaticLink(_ *os.File, fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}
