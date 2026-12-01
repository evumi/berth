//go:build !unix

package staticbundle

import "io/fs"

func checkHardlink(_ fs.FileInfo, _ string) error {
	return nil
}
