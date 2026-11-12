package build

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	bkclient "github.com/moby/buildkit/client"
	"github.com/moby/moby/client"
)

// tempPrefixes are the directories builds create under TempDir (gitsrc clones, Railpack plans,
// editable app snapshots). Each build removes its own; a crashed agent leaves them behind.
var tempPrefixes = []string{"berth-src-", "berth-plan-", "berth-app-"}

// PruneCache prunes the build cache of every buildkitd on this node (each org's production and
// preview daemon), keeping keepBytes per daemon (0: all unused cache). A daemon stopped by the
// idle reaper is started for the prune and stopped again, one at a time. A daemon with a build
// in flight is skipped.
func (b *Builder) PruneCache(ctx context.Context, keepBytes int64) (int64, error) {
	m := b.daemons
	list, err := m.docker.ContainerList(ctx, client.ContainerListOptions{All: true,
		Filters: client.Filters{}.Add("label", LabelBuildkit+"=1")})
	if err != nil {
		return 0, fmt.Errorf("list buildkitd: %w", err)
	}
	var total int64
	var errs []error
	for _, s := range list.Items {
		p := poolOf(s.Labels)
		if p.org == "" || !hasName(s.Names, m.containerName(p)) {
			continue
		}
		n, err := m.prunePool(ctx, p, s.State == "running", keepBytes)
		total += n
		if err != nil {
			errs = append(errs, fmt.Errorf("buildkitd %s: %w", p.id(), err))
		}
	}
	return total, errors.Join(errs...)
}

func (m *daemons) prunePool(ctx context.Context, p pool, running bool, keepBytes int64) (int64, error) {
	if m.busy(p) {
		return 0, nil
	}
	d := m.get(p)
	if !d.mu.TryLock() {
		return 0, nil // a build is preparing this daemon
	}
	defer d.mu.Unlock()
	if m.busy(p) {
		return 0, nil
	}
	c, err := m.ensure(ctx, p, newLineWriter(NewRedactor(nil), func([]byte) {}))
	if err != nil {
		return 0, err
	}
	defer c.Close()
	if !running {
		defer func() {
			timeout := 10
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if _, err := m.docker.ContainerStop(sctx, m.containerName(p), client.ContainerStopOptions{Timeout: &timeout}); err != nil {
				m.log.Warn("stop buildkitd after cache prune", "org", p.org, "preview", p.preview, "err", err)
			}
		}()
	}
	opts := []bkclient.PruneOption{bkclient.PruneAll}
	if keepBytes > 0 {
		opts = append(opts, bkclient.WithKeepOpt(0, keepBytes, 0, 0))
	}
	ch := make(chan bkclient.UsageInfo)
	done := make(chan int64)
	go func() {
		var n int64
		for u := range ch {
			n += u.Size
		}
		done <- n
	}()
	err = c.Prune(ctx, ch, opts...)
	close(ch)
	return <-done, err
}

// PruneTempDirs removes build temp directories older than maxAge. maxAge must exceed the
// longest build: a running build's directory is never younger than its start.
func (b *Builder) PruneTempDirs(maxAge time.Duration) (int, int64, error) {
	dir := b.cfg.TempDir
	if dir == "" {
		dir = os.TempDir()
	}
	return pruneTempDirs(dir, maxAge, time.Now())
}

func pruneTempDirs(dir string, maxAge time.Duration, now time.Time) (int, int64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, err
	}
	n := 0
	var bytes int64
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || !hasTempPrefix(e.Name()) {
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

func hasTempPrefix(name string) bool {
	for _, p := range tempPrefixes {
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

// CacheUsage is the build cache of one buildkitd, from BuildKit's own disk usage.
type CacheUsage struct {
	Org         string
	Preview     bool
	Running     bool  // false: not measured (a stopped daemon is not started for a report)
	Bytes       int64 // all cache records
	Reclaimable int64 // records no build uses: what PruneCache with keep 0 frees
}

// CacheUsage measures each running buildkitd's cache through its du API. Stopped daemons are
// listed unmeasured; their state volume's size is what pruning them would free. Each daemon
// gets a few seconds; one that does not answer is reported in the error and skipped.
func (b *Builder) CacheUsage(ctx context.Context) ([]CacheUsage, error) {
	m := b.daemons
	list, err := m.docker.ContainerList(ctx, client.ContainerListOptions{All: true,
		Filters: client.Filters{}.Add("label", LabelBuildkit+"=1")})
	if err != nil {
		return nil, fmt.Errorf("list buildkitd: %w", err)
	}
	var out []CacheUsage
	var errs []error
	for _, s := range list.Items {
		p := poolOf(s.Labels)
		if p.org == "" || !hasName(s.Names, m.containerName(p)) {
			continue
		}
		u := CacheUsage{Org: p.org, Preview: p.preview, Running: s.State == "running"}
		if u.Running {
			if err := m.cacheUsage(ctx, p, Mode(s.Labels[labelMode]), &u); err != nil {
				u.Running = false
				errs = append(errs, fmt.Errorf("buildkitd %s: %w", p.id(), err))
			}
		}
		out = append(out, u)
	}
	return out, errors.Join(errs...)
}

func (m *daemons) cacheUsage(ctx context.Context, p pool, mode Mode, u *CacheUsage) error {
	if mode != ModeRootless && mode != ModeStandard {
		return errors.New("unknown daemon mode")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	c, err := m.connect(ctx, m.containerName(p), m.spec(mode).addr)
	if err != nil {
		return err
	}
	defer c.Close()
	records, err := c.DiskUsage(ctx)
	if err != nil {
		return err
	}
	for _, r := range records {
		u.Bytes += r.Size
		if !r.InUse {
			u.Reclaimable += r.Size
		}
	}
	return nil
}

// TempUsage is the size of the build temp directories and the part older than maxAge (what
// PruneTempDirs(maxAge) removes).
func (b *Builder) TempUsage(maxAge time.Duration) (total, reclaimable int64, n int, err error) {
	dir := b.cfg.TempDir
	if dir == "" {
		dir = os.TempDir()
	}
	return tempUsage(dir, maxAge, time.Now())
}

func tempUsage(dir string, maxAge time.Duration, now time.Time) (total, reclaimable int64, n int, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, e := range entries {
		if !e.IsDir() || !hasTempPrefix(e.Name()) {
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
