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

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// pruneContainerLogs applies log retention to every service instance and job container. Docker
// caps a json-file log by size only; age, and a cap lowered after the container started, are
// enforced here on the files Docker writes (the agent runs on the host, next to them).
func (r *Runtime) pruneContainerLogs(ctx context.Context, maxAge time.Duration, maxBytes int64) (int, int64, error) {
	list, err := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true,
		Filters: client.Filters{}.Add("label", LabelManaged+"=1")})
	if err != nil {
		return 0, 0, fmt.Errorf("list containers: %w", err)
	}
	now := time.Now()
	files, bytes := 0, int64(0)
	var errs []error
	unreadable := 0
	for _, c := range list.Items {
		l := c.Labels
		if l[LabelInstance] == "" && l[LabelJob] == "" || l[LabelSystem] != "" || l["berth.buildkit"] != "" {
			continue
		}
		ins, err := r.cli.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if cerrdefs.IsNotFound(err) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("inspect %s: %w", strings.TrimPrefix(firstName(c.Names), "/"), err))
			continue
		}
		n, b, err := pruneLogFiles(ins.Container.LogPath, maxAge, maxBytes, now)
		files, bytes = files+n, bytes+b
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission):
			unreadable++ // Docker in a VM (Docker Desktop) or a rootless daemon's files
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", strings.TrimPrefix(firstName(c.Names), "/"), err))
		}
	}
	if unreadable > 0 {
		errs = append(errs, fmt.Errorf("the log files of %d containers are not reachable from the agent", unreadable))
	}
	return files, bytes, errors.Join(errs...)
}

// pruneLogFiles enforces retention on one json-file log: path is the file Docker writes,
// path.1, path.2, ... the rotated ones, newest first. A rotated file older than maxAge, or past
// maxBytes counting from the newest, is deleted together with every older one, so the files
// left stay contiguous. The active file is emptied when it is all older than maxAge (no write
// since) or alone exceeds maxBytes; Docker appends to it, so emptying it in place is safe.
// A limit of 0 is not applied. It returns the files deleted or emptied and the bytes freed.
func pruneLogFiles(path string, maxAge time.Duration, maxBytes int64, now time.Time) (int, int64, error) {
	if path == "" {
		return 0, 0, nil // not a json-file log
	}
	if !filepath.IsAbs(path) || !strings.HasSuffix(path, "-json.log") {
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
		if err := os.Remove(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			continue
		}
		files, freed = files+1, freed+size
	}
	if size := active.Size(); size > 0 && (old(active) || maxBytes > 0 && size > maxBytes) {
		if err := os.Truncate(path, 0); err != nil {
			errs = append(errs, err)
		} else {
			files, freed = files+1, freed+size
		}
	}
	return files, freed, errors.Join(errs...)
}
