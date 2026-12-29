package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/cli/catalog"
)

const (
	staticMaxFileBytes   = 32 << 20  // 32 MiB per file
	staticMaxFiles       = 20000     // 20,000 files
	staticMaxArchiveSize = 256 << 20 // 256 MiB
)

type ignoreRule struct {
	pattern string
	dirOnly bool
	negate  bool
	hasPath bool
}

// loadBerthIgnore parses a .berthignore file in root (gitignore-style patterns).
func loadBerthIgnore(root *os.Root) ([]ignoreRule, error) {
	fi, err := root.Lstat(".berthignore")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New(".berthignore must be a regular file without links")
	}
	f, err := root.Open(".berthignore")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if !sameStaticFile(f, fi) {
		return nil, errors.New(".berthignore changed or is a hardlink")
	}

	var rules []ignoreRule
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var r ignoreRule
		if strings.HasPrefix(line, "!") {
			r.negate = true
			line = strings.TrimPrefix(line, "!")
		}
		if strings.HasSuffix(line, "/") {
			r.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		line = strings.TrimPrefix(line, "/")
		if line == "" {
			continue
		}
		r.pattern = line
		r.hasPath = strings.Contains(line, "/")
		rules = append(rules, r)
	}
	return rules, sc.Err()
}

func matchBerthIgnore(rules []ignoreRule, rel string, isDir bool) bool {
	// Always skip VCS metadata and OS clutter.
	base := path.Base(rel)
	if base == ".git" || base == ".berth" || base == ".DS_Store" || base == "Thumbs.db" || rel == ".berthignore" {
		return true
	}
	ignored := false
	for _, r := range rules {
		if r.dirOnly && !isDir {
			// Also ignore files nested inside an ignored directory pattern.
			if matchSegmentPrefix(r.pattern, rel) {
				ignored = !r.negate
			}
			continue
		}
		var matched bool
		if r.hasPath {
			matched = globMatch(r.pattern, rel)
		} else {
			matched = globMatch(r.pattern, base)
		}
		if matched {
			ignored = !r.negate
		}
	}
	return ignored
}

func matchSegmentPrefix(dirPat, rel string) bool {
	hasSlash := strings.Contains(dirPat, "/")
	prev := 0
	for {
		idx := strings.IndexByte(rel[prev:], '/')
		if idx < 0 {
			return false
		}
		slash := prev + idx
		if hasSlash {
			if globMatch(dirPat, rel[:slash]) {
				return true
			}
		} else if globMatch(dirPat, rel[prev:slash]) {
			return true
		}
		prev = slash + 1
	}
}

func globMatch(pattern, name string) bool {
	if !strings.Contains(pattern, "/") {
		ok, err := path.Match(pattern, name)
		return err == nil && ok
	}
	// A whole ** segment spans zero or more path components, as in the
	// browser. Backtrack only to the last ** to avoid recursive expansion.
	parts, names := strings.Split(pattern, "/"), strings.Split(name, "/")
	star, restart := -1, 0
	i, j := 0, 0
	for j < len(names) {
		if i < len(parts) {
			if parts[i] == "**" {
				star, restart = i, j
				i++
				continue
			}
			if ok, _ := path.Match(parts[i], names[j]); ok {
				i++
				j++
				continue
			}
		}
		if star < 0 {
			return false
		}
		restart++
		i, j = star+1, restart
	}
	for i < len(parts) && parts[i] == "**" {
		i++
	}
	return i == len(parts)
}

func isReservedStaticPath(rel string) bool { return catalog.ReservedStaticPath(rel) }

// packStaticDirTarGz walks dir respecting .berthignore, rejects symlinks and reserved paths,
// and writes a deterministic gzipped tar archive to w.
func packStaticDirTarGz(dir string, w io.Writer) (fileCount int, totalBytes int64, err error) {
	return packStaticDir(context.Background(), dir, w, nil)
}

func packStaticDir(ctx context.Context, dir string, w io.Writer, singlePath *string) (fileCount int, totalBytes int64, err error) {
	return packStaticDirWithHashes(ctx, dir, w, singlePath, nil)
}

func collectStaticDirFiles(ctx context.Context, root *os.Root) ([]string, error) {
	rules, err := loadBerthIgnore(root)
	if err != nil {
		return nil, fmt.Errorf("read .berthignore: %w", err)
	}
	var files []string
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if rel == "." {
			return nil
		}
		if matchBerthIgnore(rules, rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink %q is not allowed in static site upload", rel)
		}
		if d.IsDir() {
			if isReservedStaticPath(rel) {
				return fmt.Errorf("reserved path %q is not allowed", rel)
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("non-regular file %q is not allowed in static site upload", rel)
		}
		if isReservedStaticPath(rel) {
			return fmt.Errorf("reserved path %q is not allowed", rel)
		}
		files = append(files, rel)
		if len(files) > staticMaxFiles {
			return fmt.Errorf("directory exceeds %d file limit", staticMaxFiles)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("--dir contains no deployable files")
	}
	sort.Strings(files)
	return files, nil
}

func packStaticDirWithHashes(ctx context.Context, dir string, w io.Writer, singlePath *string, hashes map[string]string) (fileCount int, totalBytes int64, err error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return 0, 0, fmt.Errorf("--dir %s: %w", dir, err)
	}
	if !info.IsDir() {
		return 0, 0, fmt.Errorf("--dir %s is not a directory", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, 0, err
	}
	defer root.Close()
	files, err := collectStaticDirFiles(ctx, root)
	if err != nil {
		return 0, 0, err
	}
	if singlePath != nil && len(files) == 1 {
		*singlePath = files[0]
	}

	bw := bufio.NewWriterSize(w, 256<<10)
	gz, err := gzip.NewWriterLevel(bw, gzip.BestSpeed)
	if err != nil {
		return 0, 0, err
	}
	tw := tar.NewWriter(gz)
	hasher := sha256.New()
	for _, rel := range files {
		if ctx.Err() != nil {
			return 0, 0, ctx.Err()
		}
		full := filepath.FromSlash(rel)
		fi, err := root.Lstat(full)
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return 0, 0, err
		}
		if !fi.Mode().IsRegular() {
			_ = tw.Close()
			_ = gz.Close()
			return 0, 0, fmt.Errorf("%q changed to a non-regular file during pack", rel)
		}
		if fi.Size() > staticMaxFileBytes {
			_ = tw.Close()
			_ = gz.Close()
			return 0, 0, fmt.Errorf("%q exceeds %d MiB single-file limit", rel, staticMaxFileBytes>>20)
		}
		totalBytes += fi.Size()
		if totalBytes > staticMaxArchiveSize {
			_ = tw.Close()
			_ = gz.Close()
			return 0, 0, fmt.Errorf("directory exceeds %d MiB total size limit", staticMaxArchiveSize>>20)
		}
		if err := tw.WriteHeader(&tar.Header{
			Name: rel,
			Mode: 0o644,
			Size: fi.Size(),
		}); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return 0, 0, err
		}
		f, err := root.Open(full)
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return 0, 0, err
		}
		if !sameStaticFile(f, fi) {
			f.Close()
			return 0, 0, fmt.Errorf("%q changed during pack or is a hardlink", rel)
		}
		var src io.Reader = f
		if hashes != nil {
			hasher.Reset()
			src = io.TeeReader(f, hasher)
		}
		_, cerr := io.Copy(tw, src)
		_ = f.Close()
		if cerr != nil {
			_ = tw.Close()
			_ = gz.Close()
			return 0, 0, cerr
		}
		if hashes != nil {
			hashes[rel] = hex.EncodeToString(hasher.Sum(nil))
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return 0, 0, err
	}
	if err := gz.Close(); err != nil {
		return 0, 0, err
	}
	if err := bw.Flush(); err != nil {
		return 0, 0, err
	}
	return len(files), totalBytes, nil
}

const (
	autoDeltaMaxBytes = 12 << 20 // stay comfortably below the 16 MiB JSON patch limit
	autoDeltaMaxOps   = 500
)

type staticDeltaPlan struct {
	upsert     []catalog.StaticFile
	deletes    []string
	nextHashes map[string]string
	unchanged  int
}

// buildStaticDeltaPlan compares a local static directory against prevHashes from .berth/site.json.
// Returns (plan, true, nil) when a delta patch is strictly beneficial and fits within patch limits;
// returns (nil, false, nil) to fall back to a full tar.gz upload.
func buildStaticDeltaPlan(ctx context.Context, dir string, prevHashes map[string]string) (*staticDeltaPlan, bool, error) {
	if len(prevHashes) == 0 {
		return nil, false, nil
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, false, err
	}
	if !info.IsDir() {
		return nil, false, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	files, err := collectStaticDirFiles(ctx, root)
	if err != nil {
		return nil, false, err
	}

	nextHashes := make(map[string]string, len(files))
	var changedPaths []string
	unchanged := 0
	hasher := sha256.New()
	var totalBytes int64
	for _, rel := range files {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		full := filepath.FromSlash(rel)
		fi, err := root.Lstat(full)
		if err != nil {
			return nil, false, err
		}
		if !fi.Mode().IsRegular() {
			return nil, false, fmt.Errorf("%q changed to a non-regular file during pack", rel)
		}
		if fi.Size() > staticMaxFileBytes {
			return nil, false, fmt.Errorf("%q exceeds %d MiB single-file limit", rel, staticMaxFileBytes>>20)
		}
		totalBytes += fi.Size()
		if totalBytes > staticMaxArchiveSize {
			return nil, false, fmt.Errorf("directory exceeds %d MiB total size limit", staticMaxArchiveSize>>20)
		}
		f, err := root.Open(full)
		if err != nil {
			return nil, false, err
		}
		if !sameStaticFile(f, fi) {
			f.Close()
			return nil, false, fmt.Errorf("%q changed during pack or is a hardlink", rel)
		}
		hasher.Reset()
		_, cerr := io.Copy(hasher, f)
		f.Close()
		if cerr != nil {
			return nil, false, cerr
		}
		sum := hex.EncodeToString(hasher.Sum(nil))
		nextHashes[rel] = sum
		if prevHashes[rel] == sum {
			unchanged++
		} else {
			changedPaths = append(changedPaths, rel)
		}
	}

	var deletes []string
	for oldPath := range prevHashes {
		if _, exists := nextHashes[oldPath]; !exists {
			deletes = append(deletes, oldPath)
		}
	}
	sort.Strings(deletes)

	// Only use delta patch when at least one file was reused unchanged AND there are actual changes.
	if unchanged == 0 || (len(changedPaths) == 0 && len(deletes) == 0) {
		return nil, false, nil
	}
	if len(changedPaths)+len(deletes) > autoDeltaMaxOps {
		return nil, false, nil
	}

	upserts := make([]catalog.StaticFile, 0, len(changedPaths))
	left := int64(autoDeltaMaxBytes)
	for _, rel := range changedPaths {
		full := filepath.FromSlash(rel)
		fi, err := root.Lstat(full)
		if err != nil {
			return nil, false, err
		}
		if fi.Size() > left {
			return nil, false, nil
		}
		f, err := root.Open(full)
		if err != nil {
			return nil, false, err
		}
		if !sameStaticFile(f, fi) {
			f.Close()
			return nil, false, fmt.Errorf("%q changed during pack or is a hardlink", rel)
		}
		data, err := io.ReadAll(io.LimitReader(f, left+1))
		f.Close()
		if err != nil {
			return nil, false, err
		}
		if int64(len(data)) > left {
			return nil, false, nil
		}
		entry := catalog.StaticFile{Path: rel}
		if utf8.Valid(data) && !bytes.Contains(data, []byte{0}) {
			entry.Content = new(string(data))
		} else {
			entry.Encoding = "base64"
			entry.Content = new(base64.StdEncoding.EncodeToString(data))
		}
		// The file may have changed since the first pass; remember what is sent.
		sum := sha256.Sum256(data)
		nextHashes[rel] = hex.EncodeToString(sum[:])
		left -= int64(len(*entry.Content)) + int64(len(rel)) + 64
		if left < 0 {
			return nil, false, nil
		}
		upserts = append(upserts, entry)
	}
	return &staticDeltaPlan{
		upsert:     upserts,
		deletes:    deletes,
		nextHashes: nextHashes,
		unchanged:  unchanged,
	}, true, nil
}

func deployStaticDir(ctx context.Context, s store, panel string, h *http.Client, in *invocation, out, errOut io.Writer) error {
	org := ""
	if p := in.strs["org"]; p != nil {
		org = strings.TrimSpace(*p)
	}
	svc := ""
	if p := in.strs["service"]; p != nil {
		svc = strings.TrimSpace(*p)
	}
	env := ""
	if p := in.strs["env"]; p != nil {
		env = strings.TrimSpace(*p)
	}
	if org == "" {
		return errors.New("--org is required (or set BERTH_ORG)")
	}
	if err := catalog.ValidID(org); err != nil {
		return fmt.Errorf("--org: %w", err)
	}
	if svc == "" {
		return errors.New("--service is required (or set BERTH_SERVICE)")
	}
	if err := catalog.ValidID(svc); err != nil {
		return fmt.Errorf("--service: %w", err)
	}
	if env != "" {
		if err := catalog.ValidID(env); err != nil {
			return fmt.Errorf("--env: %w", err)
		}
	}

	input, err := openStaticInput(ctx, in.staticDir)
	if err != nil {
		return err
	}
	defer input.Close()
	q := url.Values{"source": {"cli"}}
	if env != "" {
		q.Set("environment_id", env)
	}
	if in.staticMessage != "" {
		q.Set("message", in.staticMessage)
	}
	b, err := input.publish(ctx, s, panel, h, org, svc, q, errOut)
	if err != nil {
		return err
	}

	if !in.wait {
		if in.table {
			return printTable(b, out)
		}
		return printJSON(b, out)
	}

	var dep struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(b, &dep) != nil || catalog.ValidID(dep.ID) != nil {
		return errors.New("API returned a deployment without an ID")
	}
	fmt.Fprintf(errOut, "Deployment %s queued; following its progress (Ctrl-C stops following, not the deployment).\n", dep.ID)
	status, msg, err := followDeployment(ctx, s, panel, h, org, dep.ID, errOut, false)
	if ctx.Err() != nil {
		fmt.Fprintf(errOut, "Stopped following; deployment %s continues. Check it with berth deployment get --deployment %s.\n", dep.ID, dep.ID)
		return nil
	}
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	final, err := callRaw(callCtx, s, panel, h, http.MethodGet, "/orgs/"+org+"/deployments/"+dep.ID, nil)
	if err != nil {
		return err
	}
	if err := printJSON(final, out); err != nil {
		return err
	}
	if status == "live" && isTerminalWriter(errOut) {
		var finalDep struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(final, &finalDep) == nil && finalDep.URL != "" {
			fmt.Fprintf(errOut, "Live → %s\n", clickableURL(finalDep.URL))
		}
	}
	if status != "live" {
		if msg != "" {
			return fmt.Errorf("deployment ended %s: %s", status, sanitize(msg))
		}
		return fmt.Errorf("deployment ended %s", status)
	}
	return nil
}

// staticInput keeps large archives out of memory. For directories, spool a validated
// snapshot before creating a service, so a bad path cannot leave an empty site behind.
type staticInput struct {
	file              *os.File
	packedDir         bool
	name, contentType string
	singlePath        string
	size              int64
	fileHashes        map[string]string
}

func (i *staticInput) Close() {
	i.file.Close()
	if i.packedDir {
		os.Remove(i.file.Name())
	}
}

func openStaticInput(ctx context.Context, name string) (*staticInput, error) {
	fi, err := os.Lstat(filepath.Clean(name))
	if err != nil {
		return nil, err
	}
	input := &staticInput{name: fi.Name(), size: fi.Size(), contentType: "application/octet-stream"}
	if fi.IsDir() {
		input.file, err = os.CreateTemp("", "berth-static-*.tar.gz")
		if err != nil {
			return nil, err
		}
		input.packedDir, input.name, input.contentType = true, "site.tar.gz", "application/gzip"
		hashes := map[string]string{}
		count, _, err := packStaticDirWithHashes(ctx, filepath.Clean(name), input.file, &input.singlePath, hashes)
		if err == nil {
			input.size, err = input.file.Seek(0, io.SeekCurrent)
			if count <= 10000 {
				input.fileHashes = hashes
			}
		}
		if err != nil || input.size > staticMaxArchiveSize {
			input.Close()
			if err != nil {
				return nil, err
			}
			return nil, errors.New("archive exceeds 256 MiB")
		}
		return input, nil
	}
	if !fi.Mode().IsRegular() || isReservedStaticPath(fi.Name()) {
		return nil, errors.New("static input must be an ordinary file with no links or reserved name")
	}
	suffix := strings.ToLower(fi.Name())
	switch {
	case strings.HasSuffix(suffix, ".zip"):
		input.contentType = "application/zip"
	case strings.HasSuffix(suffix, ".tgz"), strings.HasSuffix(suffix, ".tar.gz"):
		input.contentType = "application/gzip"
	case strings.HasSuffix(suffix, ".tar"):
		input.contentType = "application/x-tar"
	default:
		input.singlePath = fi.Name()
		if fi.Size() > staticMaxFileBytes {
			return nil, errors.New("file exceeds 32 MiB")
		}
	}
	if fi.Size() > staticMaxArchiveSize {
		return nil, errors.New("archive exceeds 256 MiB")
	}
	input.file, err = os.Open(name)
	if err != nil {
		return nil, err
	}
	if !sameStaticFile(input.file, fi) {
		input.Close()
		return nil, errors.New("static input changed during upload or is a hardlink")
	}
	return input, nil
}

// Verify the opened handle before reading. A rename during the walk cannot
// substitute another local file between Lstat and Open.
func sameStaticFile(file *os.File, expected fs.FileInfo) bool {
	cur, err := file.Stat()
	return err == nil && cur.Mode().IsRegular() && os.SameFile(expected, cur) && singleStaticLink(file, cur)
}

func (i *staticInput) reader(q url.Values) io.Reader {
	q.Set("filename", i.name)
	if i.packedDir {
		// Directory entries are already relative to the selected site root.
		q.Set("strip_root", "false")
		q.Set("promote_single_html", "false")
	}
	return io.NewSectionReader(i.file, 0, i.size)
}

func (i *staticInput) publish(ctx context.Context, s store, panel string, h *http.Client, org, svc string, q url.Values, progress io.Writer) ([]byte, error) {
	fmt.Fprintf(progress, "Uploading %d bytes to %s…\n", i.size, svc)
	body := i.reader(q)
	uh := *h
	uh.Timeout = 10 * time.Minute
	res, _, err := send(ctx, s, panel, &uh, http.MethodPost, "/orgs/"+org+"/services/"+svc+"/static-upload?"+q.Encode(), body, i.size, i.contentType, "application/json")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, (8<<20)+1))
	if err != nil || len(b) > 8<<20 {
		return nil, errors.New("could not read API response")
	}
	return b, nil
}
