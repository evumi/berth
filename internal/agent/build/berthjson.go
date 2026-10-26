package build

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/evumi/berth/internal/berthjson"
)

// platformFiles are berth.json and vercel.json of a checkout, raw, for the panel (crons,
// predeploy). Each is looked up in the build directory, then at the repository root.
type platformFiles struct {
	berth, vercel         []byte
	haveBerth, haveVercel bool
}

// readPlatformFiles reads and validates them. A file that is a symlink or not a regular file,
// is larger than berthjson.MaxFileBytes, or does not parse fails the build, early, with the
// parse error (the panel parses again and would fail the deployment anyway).
func readPlatformFiles(root, dir string) (*platformFiles, error) {
	var p platformFiles
	var err error
	if p.berth, p.haveBerth, err = readPlatformFile(root, dir, berthjson.FileName); err != nil {
		return nil, err
	}
	if p.vercel, p.haveVercel, err = readPlatformFile(root, dir, berthjson.VercelName); err != nil {
		return nil, err
	}
	if _, err := berthjson.Parse(p.berth, p.vercel, p.haveBerth, p.haveVercel); err != nil {
		return nil, err
	}
	return &p, nil
}

func readPlatformFile(root, dir, name string) ([]byte, bool, error) {
	dirs := []string{dir}
	if filepath.Clean(dir) != filepath.Clean(root) {
		dirs = append(dirs, root)
	}
	for _, d := range dirs {
		path := filepath.Join(d, name)
		st, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", name, err)
		}
		if !st.Mode().IsRegular() {
			return nil, false, fmt.Errorf("%s: must be a regular file, not a symlink or directory", name)
		}
		if st.Size() > berthjson.MaxFileBytes {
			return nil, false, fmt.Errorf("%s: larger than %d KB", name, berthjson.MaxFileBytes>>10)
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", name, err)
		}
		b, err := io.ReadAll(io.LimitReader(f, berthjson.MaxFileBytes+1))
		f.Close()
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", name, err)
		}
		if len(b) > berthjson.MaxFileBytes {
			return nil, false, fmt.Errorf("%s: larger than %d KB", name, berthjson.MaxFileBytes>>10)
		}
		return b, true, nil
	}
	return nil, false, nil
}
