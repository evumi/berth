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
	"slices"
	"strings"
	"sync/atomic"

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

type compiledSeg struct {
	pat        string
	literal    bool
	matchAll   bool
	globstar   bool
	starSuffix string // non-empty when pat is "*" + literal suffix
	starPrefix string // non-empty when pat is literal prefix + "*"
}

func compileSeg(pat string) compiledSeg {
	if pat == "**" {
		return compiledSeg{pat: pat, matchAll: true, globstar: true}
	}
	if !strings.ContainsAny(pat, "*?") {
		return compiledSeg{pat: pat, literal: true}
	}
	allStars := true
	for i := 0; i < len(pat); i++ {
		if pat[i] != '*' {
			allStars = false
			break
		}
	}
	if allStars {
		return compiledSeg{pat: pat, matchAll: true}
	}
	if len(pat) > 1 && pat[0] == '*' && !strings.ContainsAny(pat[1:], "*?") {
		return compiledSeg{pat: pat, starSuffix: pat[1:]}
	}
	if len(pat) > 1 && pat[len(pat)-1] == '*' && !strings.ContainsAny(pat[:len(pat)-1], "*?") {
		return compiledSeg{pat: pat, starPrefix: pat[:len(pat)-1]}
	}
	return compiledSeg{pat: pat}
}

func (c compiledSeg) match(s string) bool {
	if c.literal {
		return s == c.pat
	}
	if c.matchAll {
		return true
	}
	if c.starSuffix != "" {
		return strings.HasSuffix(s, c.starSuffix)
	}
	if c.starPrefix != "" {
		return strings.HasPrefix(s, c.starPrefix)
	}
	return matchSegment(c.pat, s)
}

type compiledPathGlob struct {
	segs             []compiledSeg
	trailingGlobstar bool
	hasMidGlobstar   bool
}

func (g *compiledPathGlob) matchPrefixOrExact(segs []string) bool {
	n := len(segs)
	if !g.hasMidGlobstar {
		k := len(g.segs)
		if g.trailingGlobstar {
			if n <= k {
				return false
			}
		} else if n < k {
			return false
		}
		for i := 0; i < k; i++ {
			if !g.segs[i].match(segs[i]) {
				return false
			}
		}
		return true
	}
	// Iterative DP over segs[0..n]: because transitions only read left-to-right, prev[m] after
	// scanning segs[0..n] equals the DP result for every prefix segs[:m] (1 <= m <= n).
	var prevBuf, currBuf [32]bool
	var prev, curr []bool
	if n < len(prevBuf) {
		prev = prevBuf[:n+1]
		curr = currBuf[:n+1]
	} else {
		prev = make([]bool, n+1)
		curr = make([]bool, n+1)
	}
	prev[0] = true
	for _, p := range g.segs {
		clear(curr)
		if p.globstar {
			matched := false
			for j := 0; j <= n; j++ {
				if prev[j] {
					matched = true
				}
				curr[j] = matched
			}
		} else {
			for j := 0; j < n; j++ {
				if prev[j] && p.match(segs[j]) {
					curr[j+1] = true
				}
			}
		}
		prev, curr = curr, prev
	}
	if g.trailingGlobstar {
		// Trailing "**" matches one or more child segments so the parent dir stays present.
		for j := 0; j < n; j++ {
			if prev[j] {
				return true
			}
		}
		return false
	}
	for j := 1; j <= n; j++ {
		if prev[j] {
			return true
		}
	}
	return false
}

// excludeMatcher pre-splits and compiles exclude globs once for fast per-entry matching.
type excludeMatcher struct {
	simple []compiledSeg
	paths  []compiledPathGlob
}

func compileExcludeGlobs(globs []string) *excludeMatcher {
	m := &excludeMatcher{}
	for _, raw := range globs {
		g := strings.TrimSuffix(strings.TrimPrefix(raw, "./"), "/")
		if g == "" {
			continue
		}
		if !strings.Contains(g, "/") {
			m.simple = append(m.simple, compileSeg(g))
			continue
		}
		rawParts := strings.Split(g, "/")
		collapsed := make([]compiledSeg, 0, len(rawParts))
		for _, p := range rawParts {
			if p == "**" && len(collapsed) > 0 && collapsed[len(collapsed)-1].globstar {
				continue
			}
			collapsed = append(collapsed, compileSeg(p))
		}
		trailing := len(collapsed) > 0 && collapsed[len(collapsed)-1].globstar
		if trailing {
			collapsed = collapsed[:len(collapsed)-1]
		}
		hasMid := false
		for _, cs := range collapsed {
			if cs.globstar {
				hasMid = true
				break
			}
		}
		m.paths = append(m.paths, compiledPathGlob{
			segs:             collapsed,
			trailingGlobstar: trailing,
			hasMidGlobstar:   hasMid,
		})
	}
	return m
}

func (m *excludeMatcher) empty() bool {
	return m == nil || (len(m.simple) == 0 && len(m.paths) == 0)
}

func (m *excludeMatcher) match(entryPath string) bool {
	if m.empty() {
		return false
	}
	var segBuf [32]string
	segs := segBuf[:0]
	clean := len(entryPath) > 0 && entryPath[len(entryPath)-1] != '/'
	if clean {
		start := 0
		for i := 0; i <= len(entryPath); i++ {
			if i == len(entryPath) || entryPath[i] == '/' {
				seg := entryPath[start:i]
				if len(seg) == 0 || seg == "." || seg == ".." {
					clean = false
					break
				}
				segs = append(segs, seg)
				start = i + 1
			}
		}
	}
	if !clean {
		entry := strings.TrimPrefix(path.Clean(entryPath), "./")
		if entry == "" || entry == "." {
			return false
		}
		segs = segBuf[:0]
		start := 0
		for i := 0; i <= len(entry); i++ {
			if i == len(entry) || entry[i] == '/' {
				segs = append(segs, entry[start:i])
				start = i + 1
			}
		}
	}
	if len(segs) == 0 {
		return false
	}
	for _, sg := range m.simple {
		for _, seg := range segs {
			if sg.match(seg) {
				return true
			}
		}
	}
	for i := range m.paths {
		if m.paths[i].matchPrefixOrExact(segs) {
			return true
		}
	}
	return false
}

type cachedExcludeMatcher struct {
	raw     []string
	matcher *excludeMatcher
}

var lastExcludeMatcher atomic.Pointer[cachedExcludeMatcher]

// MatchExclude reports whether a canonical relative archive path (such as "cache/a.bin" or
// "tmp/foo.tmp") matches any glob in globs. Supports '*', '?' and '**' directory wildcards
// in pure Go without invoking a shell.
func MatchExclude(entryPath string, globs []string) bool {
	if len(globs) == 0 {
		return false
	}
	if cached := lastExcludeMatcher.Load(); cached != nil && slices.Equal(cached.raw, globs) {
		return cached.matcher.match(entryPath)
	}
	m := compileExcludeGlobs(globs)
	lastExcludeMatcher.Store(&cachedExcludeMatcher{
		raw:     slices.Clone(globs),
		matcher: m,
	})
	return m.match(entryPath)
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
	var matcher *excludeMatcher
	var excluded map[string]bool
	if len(excludeGlobs) > 0 {
		matcher = compileExcludeGlobs(excludeGlobs)
		if !matcher.empty() {
			excluded = map[string]bool{}
		}
	}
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
		if excluded != nil && name != "." {
			if matcher.match(name) || (h.Typeflag == tar.TypeLink && excluded[h.Linkname]) {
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
