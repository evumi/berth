package cli

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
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
func loadBerthIgnore(root string) ([]ignoreRule, error) {
	p := filepath.Join(root, ".berthignore")
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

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
	if rel == ".git" || strings.HasPrefix(rel, ".git/") || base == ".DS_Store" || base == "Thumbs.db" || rel == ".berthignore" {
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
	parts := strings.Split(rel, "/")
	for i := 0; i < len(parts)-1; i++ {
		sub := strings.Join(parts[:i+1], "/")
		if strings.Contains(dirPat, "/") {
			if globMatch(dirPat, sub) {
				return true
			}
		} else if globMatch(dirPat, parts[i]) {
			return true
		}
	}
	return false
}

func globMatch(pattern, name string) bool {
	ok, err := path.Match(pattern, name)
	return err == nil && ok
}

func isReservedStaticPath(rel string) bool {
	for _, prefix := range []string{"_berth", ".__berth_br", ".__berth_gz"} {
		if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
			return true
		}
	}
	return false
}

// packStaticDirTarGz walks dir respecting .berthignore, rejects symlinks and reserved paths,
// and writes a deterministic gzipped tar archive to w.
func packStaticDirTarGz(dir string, w io.Writer) (fileCount int, totalBytes int64, err error) {
	info, err := os.Stat(dir)
	if err != nil {
		return 0, 0, fmt.Errorf("--dir %s: %w", dir, err)
	}
	if !info.IsDir() {
		return 0, 0, fmt.Errorf("--dir %s is not a directory", dir)
	}
	rules, err := loadBerthIgnore(dir)
	if err != nil {
		return 0, 0, fmt.Errorf("read .berthignore: %w", err)
	}

	var files []string
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == dir {
			return nil
		}
		relOS, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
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
		if isReservedStaticPath(rel) || rel == "_berth_manifest.json" {
			return fmt.Errorf("reserved path %q is not allowed", rel)
		}
		files = append(files, rel)
		if len(files) > staticMaxFiles {
			return fmt.Errorf("directory exceeds %d file limit", staticMaxFiles)
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	if len(files) == 0 {
		return 0, 0, errors.New("--dir contains no deployable files")
	}
	sort.Strings(files)

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, rel := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		fi, err := os.Lstat(full)
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return 0, 0, err
		}
		if !fi.Mode().IsRegular() {
			_ = tw.Close()
			_ = gz.Close()
			return 0, 0, fmt.Errorf("%q changed to non-regular file during pack", rel)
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
		f, err := os.Open(full)
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return 0, 0, err
		}
		_, cerr := io.Copy(tw, f)
		_ = f.Close()
		if cerr != nil {
			_ = tw.Close()
			_ = gz.Close()
			return 0, 0, cerr
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return 0, 0, err
	}
	if err := gz.Close(); err != nil {
		return 0, 0, err
	}
	return len(files), totalBytes, nil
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

	tmp, err := os.CreateTemp("", "berth-static-deploy-*.tar.gz")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	fileCount, rawBytes, err := packStaticDirTarGz(in.staticDir, tmp)
	if err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		_ = tmp.Close()
		return err
	}
	fi, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		return err
	}
	defer tmp.Close()

	fmt.Fprintf(errOut, "Uploading %d files (%d bytes raw, %d bytes compressed) from %s...\n", fileCount, rawBytes, fi.Size(), in.staticDir)

	q := url.Values{}
	if env != "" {
		q.Set("environment_id", env)
	}
	if in.staticMessage != "" {
		q.Set("message", in.staticMessage)
	}
	uploadPath := "/orgs/" + org + "/services/" + svc + "/static-upload"
	if enc := q.Encode(); enc != "" {
		uploadPath += "?" + enc
	}

	uh := *h
	uh.Timeout = 10 * time.Minute
	res, _, err := send(ctx, s, panel, &uh, http.MethodPost, uploadPath, tmp, fi.Size(), "application/gzip", "application/json")
	if err != nil {
		return err
	}
	b, rerr := io.ReadAll(io.LimitReader(res.Body, (8<<20)+1))
	res.Body.Close()
	if rerr != nil {
		return errors.New("could not read API response")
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
	status, msg, err := followDeployment(ctx, s, panel, h, org, dep.ID, errOut)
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
	if status != "live" {
		if msg != "" {
			return fmt.Errorf("deployment ended %s: %s", status, sanitize(msg))
		}
		return fmt.Errorf("deployment ended %s", status)
	}
	return nil
}
