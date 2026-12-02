package buildwire

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// TempPrefixes are the directories builds create under TempDir (gitsrc clones, Railpack plans,
// editable app snapshots, static site bundles). Each build removes its own; a crashed build
// leaves them behind for scheduled cleanup.
var TempPrefixes = []string{"berth-src-", "berth-plan-", "berth-app-", "berth-static-"}

// PruneTempDirs removes build temp directories under dir older than maxAge.
func PruneTempDirs(dir string, maxAge time.Duration, now time.Time) (int, int64, error) {
	if dir == "" {
		dir = os.TempDir()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, err
	}
	n := 0
	var bytes int64
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || !HasTempPrefix(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			errs = append(errs, fmt.Errorf("inspect temporary directory %s: %w", e.Name(), err))
			continue
		}
		if now.Sub(info.ModTime()) < maxAge {
			continue
		}
		p := filepath.Join(dir, e.Name())
		size := dirSize(p)
		if err := os.RemoveAll(p); err != nil {
			errs = append(errs, err)
			continue
		}
		n++
		bytes += size
	}
	return n, bytes, errors.Join(errs...)
}

// TempUsage returns the total size of build temp directories under dir and the subset older
// than maxAge (what PruneTempDirs removes).
func TempUsage(dir string, maxAge time.Duration, now time.Time) (total, reclaimable int64, n int, err error) {
	if dir == "" {
		dir = os.TempDir()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, e := range entries {
		if !e.IsDir() || !HasTempPrefix(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		size := dirSize(filepath.Join(dir, e.Name()))
		total += size
		if now.Sub(info.ModTime()) >= maxAge {
			reclaimable += size
			n++
		}
	}
	return total, reclaimable, n, nil
}

// HasTempPrefix reports whether name is a Berth build temporary directory.
func HasTempPrefix(name string) bool {
	for _, p := range TempPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func dirSize(root string) int64 {
	var n int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}
