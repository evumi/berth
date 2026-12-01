package volcopy

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/moby/moby/client"
)

const (
	// MaxExcludeGlobs caps per-service volume backup exclude patterns.
	MaxExcludeGlobs = 32
	// MaxExcludeGlobLen caps a single exclude pattern's length.
	MaxExcludeGlobLen = 128
)

// ValidVolumeName validates that volume matches Berth's server-generated volume naming rule.
func ValidVolumeName(volume string) error {
	if len(volume) > 255 || !volumeRE.MatchString(volume) {
		return errors.New("invalid service volume name")
	}
	return nil
}

// ValidateExcludeGlobs validates pure-Go tar exclude globs supplied for volume backups.
func ValidateExcludeGlobs(globs []string) error {
	if len(globs) > MaxExcludeGlobs {
		return fmt.Errorf("at most %d exclude globs allowed", MaxExcludeGlobs)
	}
	for _, g := range globs {
		if g == "" || len(g) > MaxExcludeGlobLen {
			return errors.New("exclude glob must be 1-128 characters")
		}
		if strings.HasPrefix(g, "/") || strings.Contains(g, "\\") || strings.Contains(g, "..") {
			return errors.New("exclude glob must be a relative forward-slash pattern without '..'")
		}
		for i := 0; i < len(g); i++ {
			if g[i] < 0x20 || g[i] == 0x7f {
				return errors.New("exclude glob contains control characters")
			}
		}
	}
	return nil
}

// MatchExclude reports whether a canonical relative archive path (such as "cache/a.bin" or
// "tmp/foo.tmp") matches any glob in globs. Supports '*', '?' and '**' directory wildcards
// in pure Go without invoking a shell.
func MatchExclude(entryPath string, globs []string) bool {
	if len(globs) == 0 {
		return false
	}
	entry := strings.TrimPrefix(path.Clean(entryPath), "./")
	if entry == "" || entry == "." {
		return false
	}
	base := path.Base(entry)
	parts := strings.Split(entry, "/")
	for _, raw := range globs {
		g := strings.TrimSuffix(strings.TrimPrefix(raw, "./"), "/")
		if g == "" {
			continue
		}
		if !strings.Contains(g, "/") {
			// Pattern without '/': match basename, full path, or any parent directory component
			// (e.g. "*.tmp" matches "a/b/foo.tmp"; "cache" excludes "cache" and "cache/x").
			if matchSegment(g, base) || matchPath(g, entry) {
				return true
			}
			for _, seg := range parts {
				if matchSegment(g, seg) {
					return true
				}
			}
			continue
		}
		if matchPath(g, entry) {
			return true
		}
		// If a pattern matches a parent directory (e.g. "cache/**" or "a/b" for "a/b/c"), exclude descendants.
		for i := 1; i < len(parts); i++ {
			prefix := strings.Join(parts[:i], "/")
			if matchPath(g, prefix) {
				return true
			}
		}
	}
	return false
}

// matchPath matches a '/'-separated path against a glob supporting '**' across segments.
func matchPath(pattern, name string) bool {
	return matchSegments(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

// matchSegments matches path segments against a glob pattern in O(|pat| * |segs|) time
// using iterative dynamic programming (immune to exponential backtracking on nested '**').
func matchSegments(pat, segs []string) bool {
	// Collapse consecutive "**" segments.
	c := make([]string, 0, len(pat))
	for _, p := range pat {
		if p == "**" && len(c) > 0 && c[len(c)-1] == "**" {
			continue
		}
		c = append(c, p)
	}
	trailingGlobstar := len(c) > 0 && c[len(c)-1] == "**"
	if trailingGlobstar {
		c = c[:len(c)-1]
	}
	n := len(segs)
	prev := make([]bool, n+1)
	curr := make([]bool, n+1)
	prev[0] = true
	for _, p := range c {
		clear(curr)
		if p == "**" {
			// Matches zero or more segments: curr[j] = prev[j] || curr[j-1].
			matched := false
			for j := 0; j <= n; j++ {
				if prev[j] {
					matched = true
				}
				curr[j] = matched
			}
		} else {
			for j := 0; j < n; j++ {
				if prev[j] && matchSegment(p, segs[j]) {
					curr[j+1] = true
				}
			}
		}
		prev, curr = curr, prev
	}
	if trailingGlobstar {
		// Trailing "**" (e.g. "cache/**") matches one or more child segments so the
		// parent directory itself ("cache") stays present as an empty dir on restore.
		for j := 0; j < n; j++ {
			if prev[j] {
				return true
			}
		}
		return false
	}
	return prev[n]
}

// matchSegment matches a single path segment against '*' and '?' wildcards.
func matchSegment(pattern, s string) bool {
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		switch {
		case pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == s[si]):
			pi++
			si++
		case pi < len(pattern) && pattern[pi] == '*':
			starIdx = pi
			matchIdx = si
			pi++
		case starIdx != -1:
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		default:
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

// ExportOptions configures ExportToWriter.
type ExportOptions struct {
	// SkipUnusedCheck mounts the volume read-only without checking whether a live container
	// uses it (application volume "online" hot backup mode). False enforces r.unused()
	// ("quiesce" mode).
	SkipUnusedCheck bool
	// ExcludeGlobs filters matching archive entries in pure Go during tar streaming.
	ExcludeGlobs []string
}

// ExportToWriter streams a canonical tar archive of volume's root ('.') to dst.
// In online mode (SkipUnusedCheck=true), the helper mounts the volume read-only while the
// application container keeps running.
func (r *Runner) ExportToWriter(ctx context.Context, volume string, opts ExportOptions, dst io.Writer) (written int64, err error) {
	if err = ValidVolumeName(volume); err != nil {
		return 0, err
	}
	if err = ValidateExcludeGlobs(opts.ExcludeGlobs); err != nil {
		return 0, err
	}
	release, err := r.acquire(volume)
	if err != nil {
		return 0, err
	}
	defer release()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	v, err := r.Docker.VolumeInspect(ctx, volume, client.VolumeInspectOptions{})
	if err != nil {
		return 0, errors.New("source volume not found or unavailable")
	}
	if v.Volume.Driver != "local" || len(v.Volume.Options) != 0 {
		return 0, errors.New("only local volumes without driver options can be backed up")
	}
	if !opts.SkipUnusedCheck {
		if err = r.unused(ctx, volume); err != nil {
			return 0, err
		}
	}
	image, err := r.image(ctx)
	if err != nil {
		return 0, err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return 0, err
	}
	helper, err := r.helper(ctx, volume, image, "backup-"+hex.EncodeToString(nonce[:]), true)
	if err != nil {
		return 0, err
	}
	defer func() {
		err = errors.Join(err, r.removeHelper(helper))
	}()
	archive, err := r.Docker.CopyFromContainer(ctx, helper, client.CopyFromContainerOptions{SourcePath: "/data/."})
	if err != nil {
		return 0, errors.New("read source volume archive failed")
	}
	defer archive.Content.Close()
	stop := context.AfterFunc(ctx, func() { archive.Content.Close() })
	defer stop()
	cw := &byteCounter{w: dst}
	if err = copyArchiveFiltered(cw, archive.Content, true, opts.ExcludeGlobs); err != nil {
		return 0, err
	}
	return cw.n, nil
}

// ImportFromReader creates a fresh named volume (refusing preexisting targets) and extracts
// the canonical tar archive read from src into it. If src or Docker returns any error, the
// newly created volume is removed cleanly. Returns the ownership token (empty on error) so
// multi-volume restores can roll back earlier volumes on a later volume's failure.
func (r *Runner) ImportFromReader(ctx context.Context, volume string, labels map[string]string, src io.Reader) (owner string, written int64, err error) {
	if err = ValidVolumeName(volume); err != nil {
		return "", 0, err
	}
	release, err := r.acquire(volume)
	if err != nil {
		return "", 0, err
	}
	defer release()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err = r.unused(ctx, volume); err != nil {
		return "", 0, err
	}
	image, err := r.image(ctx)
	if err != nil {
		return "", 0, err
	}
	createdOwner, err := r.createVolume(ctx, volume, labels)
	if err != nil {
		return "", 0, err
	}
	helper := ""
	committed := false
	defer func() {
		if helper != "" {
			if cleanup := r.removeHelper(helper); cleanup != nil {
				err = errors.Join(err, cleanup)
				owner = ""
				return
			}
		}
		if !committed {
			err = errors.Join(err, r.removeVolume(volume, createdOwner))
			owner = ""
		}
	}()
	helper, err = r.helper(ctx, volume, image, createdOwner, false)
	if err != nil {
		return "", 0, err
	}
	empty, err := r.Docker.CopyFromContainer(ctx, helper, client.CopyFromContainerOptions{SourcePath: "/data/."})
	if err != nil {
		return "", 0, errors.New("check destination volume failed")
	}
	stopEmpty := context.AfterFunc(ctx, func() { empty.Content.Close() })
	isEmpty := archiveEmpty(empty.Content)
	stopEmpty()
	empty.Content.Close()
	if !isEmpty {
		return "", 0, errors.New("destination volume is not empty")
	}
	pr, pw := io.Pipe()
	cw := &byteCounter{w: pw}
	done := make(chan error, 1)
	go func() {
		aerr := copyArchiveFiltered(cw, src, false, nil)
		_ = pw.CloseWithError(aerr)
		done <- aerr
	}()
	stop := context.AfterFunc(ctx, func() {
		_ = pr.CloseWithError(ctx.Err())
		_ = pw.CloseWithError(ctx.Err())
	})
	_, copyErr := r.Docker.CopyToContainer(ctx, helper, client.CopyToContainerOptions{DestinationPath: "/data", Content: pr, CopyUIDGID: true})
	contextErr := ctx.Err()
	cancel()
	_ = pr.Close()
	archiveErr := <-done
	stop()
	if archiveErr != nil {
		return "", 0, archiveErr
	}
	if copyErr != nil || contextErr != nil {
		return "", 0, errors.New("volume restore extraction failed")
	}
	committed = true
	return createdOwner, cw.n, nil
}

// RemoveOwnedVolume removes a volume previously created by ImportFromReader (checked by its
// random ownership label) when a multi-volume restore rolls back.
func (r *Runner) RemoveOwnedVolume(volume, owner string) error {
	if owner == "" {
		return nil
	}
	return r.removeVolume(volume, owner)
}

type byteCounter struct {
	w io.Writer
	n int64
}

func (c *byteCounter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// copyArchiveFiltered is copyArchive extended with optional pure-Go exclude globs.
func copyArchiveFiltered(dst io.Writer, src io.Reader, dockerRoot bool, excludeGlobs []string) error {
	tr, tw := tar.NewReader(src), tar.NewWriter(dst)
	prefix := ""
	first := true
	excluded := map[string]bool{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// Surface underlying stream error (such as checksum mismatch or auth failure) cleanly.
			if !errors.Is(err, tar.ErrHeader) {
				return err
			}
			return errors.New("invalid volume archive")
		}
		if first && dockerRoot {
			first = false
			if h.Typeflag != tar.TypeDir {
				return errors.New("volume archive root is not a directory")
			}
			switch path.Clean(h.Name) {
			case ".":
			case "data":
				prefix = "data"
			default:
				return errors.New("unexpected volume archive root")
			}
		}
		name, err := archiveName(h.Name, prefix)
		if err != nil {
			return err
		}
		h.Name = name
		if h.Typeflag == tar.TypeLink {
			h.Linkname, err = archiveName(h.Linkname, prefix)
			if err != nil {
				return err
			}
		}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeDir, tar.TypeSymlink, tar.TypeLink:
		default:
			return errors.New("unsupported volume archive entry")
		}
		if len(excludeGlobs) > 0 && name != "." {
			if MatchExclude(name, excludeGlobs) || (h.Typeflag == tar.TypeLink && excluded[h.Linkname]) {
				excluded[name] = true
				if _, err := io.Copy(io.Discard, tr); err != nil {
					return err
				}
				continue
			}
		}
		delete(h.PAXRecords, "path")
		delete(h.PAXRecords, "linkpath")
		if err = tw.WriteHeader(h); err != nil {
			return errors.New("write volume archive header failed")
		}
		if _, err = io.Copy(tw, tr); err != nil {
			return err
		}
	}
	if dockerRoot && first {
		return errors.New("missing volume archive root")
	}
	if err := archiveTail(src); err != nil {
		return err
	}
	return tw.Close()
}
