// Package atomicfile replaces a file so that a reader (Traefik, Docker, the agent after a crash)
// never sees a partial one: a temp file in the same directory, fsync, rename, then fsync of the
// directory. The agent's state files, Traefik documents, daemon.json and the image pull ledger
// all go through it.
package atomicfile

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Write replaces path with data under mode. The directory must exist.
func Write(path string, data []byte, mode fs.FileMode) error {
	return write(filepath.Dir(path), path, data, mode, -1, -1)
}

// WriteVia is Write with the temp file staged in stage, a directory on path's filesystem that
// the file's reader does not watch.
func WriteVia(stage, path string, data []byte, mode fs.FileMode) error {
	return write(stage, path, data, mode, -1, -1)
}

// WriteOwned is Write with the file owned by uid:gid before any data is in it.
func WriteOwned(path string, data []byte, mode fs.FileMode, uid, gid int) error {
	return write(filepath.Dir(path), path, data, mode, uid, gid)
}

func write(stage, path string, data []byte, mode fs.FileMode, uid, gid int) error {
	name := filepath.Base(path)
	f, err := os.CreateTemp(stage, ".tmp-"+name+"-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if uid >= 0 || gid >= 0 {
		if err := f.Chown(uid, gid); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	ok = true
	// Not every filesystem supports it; the rename is already durable either way.
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}
