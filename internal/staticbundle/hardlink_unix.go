//go:build unix

package staticbundle

import (
	"fmt"
	"io/fs"
	"syscall"
)

func checkHardlink(info fs.FileInfo, rel string) error {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
		return fmt.Errorf("staticbundle: hardlink %q is not allowed", rel)
	}
	return nil
}
