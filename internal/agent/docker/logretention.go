package docker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// pruneContainerLogs applies log retention to every service instance and job container. Docker
// caps a json-file log by size only; age, and a cap lowered after the container started, are
// enforced here on the files Docker writes (the agent runs on the host, next to them).
func (r *Runtime) pruneContainerLogs(ctx context.Context, maxAge time.Duration, maxBytes int64) (int, int64, error) {
	return r.pruneContainerLogsScoped(ctx, maxAge, maxBytes, ServiceScope{}, false)
}

// pruneLogFiles enforces retention on one json-file log: path is the file Docker writes,
// path.1, path.2, ... the rotated ones, newest first. A rotated file older than maxAge, or past
// maxBytes counting from the newest, is deleted together with every older one, so the files
// left stay contiguous. The active file is emptied when it is all older than maxAge (no write
// since) or alone exceeds maxBytes; Docker appends to it, so emptying it in place is safe.
// A limit of 0 is not applied. It returns the files deleted or emptied and the bytes freed.
func pruneLogFiles(path string, maxAge time.Duration, maxBytes int64, now time.Time) (int, int64, error) {
	return planLogFiles(path, maxAge, maxBytes, now, false)
}

// planLogFiles is pruneLogFiles; with dryRun it only counts what it would delete or empty.
func planLogFiles(path string, maxAge time.Duration, maxBytes int64, now time.Time, dryRun bool) (int, int64, error) {
	if path == "" {
		return 0, 0, nil // not a json-file log
	}
	if !filepath.IsAbs(path) || !isEngineLogFile(path) {
		return 0, 0, fmt.Errorf("unexpected log path %q", path)
	}
	active, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	old := func(fi fs.FileInfo) bool { return maxAge > 0 && fi.ModTime().Before(now.Add(-maxAge)) }

	type rotated struct {
		n    int
		path string
		info fs.FileInfo
	}
	matches, err := filepath.Glob(path + ".*")
	if err != nil {
		return 0, 0, err
	}
	var rs []rotated
	for _, m := range matches {
		n, err := strconv.Atoi(strings.TrimPrefix(m, path+"."))
		if err != nil || n < 1 {
			continue // compressed or foreign files are left alone
		}
		fi, err := os.Lstat(m)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		rs = append(rs, rotated{n, m, fi})
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].n < rs[j].n })

	files, freed := 0, int64(0)
	var errs []error
	total := active.Size()
	drop := false
	for _, f := range rs {
		size := f.info.Size()
		drop = drop || old(f.info) || maxBytes > 0 && total+size > maxBytes
		if !drop {
			total += size
			continue
		}
		if dryRun {
			files, freed = files+1, freed+size
			continue
		}
		if err := os.Remove(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		files, freed = files+1, freed+size
	}
	if size := active.Size(); size > 0 && (old(active) || maxBytes > 0 && size > maxBytes) {
		if dryRun {
			files, freed = files+1, freed+size
		} else if err := os.Truncate(path, 0); err != nil {
			errs = append(errs, err)
		} else {
			files, freed = files+1, freed+size
		}
	}
	return files, freed, errors.Join(errs...)
}

// isEngineLogFile reports whether path is a container log the engine writes: Docker's
// <id>-json.log, or Podman's k8s-file log, <container dir>/userdata/ctr.log. Podman keeps no
// rotated files, so for it only the active file's age and size rules apply.
func isEngineLogFile(path string) bool {
	return strings.HasSuffix(path, "-json.log") || strings.HasSuffix(path, "/userdata/ctr.log")
}
