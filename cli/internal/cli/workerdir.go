package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// Worker source limits (docs/WORKERS.md). An app Worker (a whole repository) and an editor
// Worker (a handful of files) have different caps; the panel enforces them again.
type workerLimits struct {
	files, fileBytes, totalBytes int
	name                         string
}

var (
	workerAppLimits    = workerLimits{files: 1000, fileBytes: 1 << 20, totalBytes: 8 << 20, name: "app"}
	workerEditorLimits = workerLimits{files: 128, fileBytes: 256 << 10, totalBytes: 1 << 20, name: "editor"}
)

// workerSkipDirs are never part of a Worker's source: the panel refuses paths with these
// segments, and they hold what a checkout should not carry anyway.
var workerSkipDirs = map[string]bool{".git": true, "node_modules": true, ".berth": true}

// workerSkipNames are per-file noise a packed directory leaves out.
var workerSkipNames = map[string]bool{".DS_Store": true, "Thumbs.db": true}

func skipWorkerFile(name string) bool {
	if workerSkipNames[name] {
		return true
	}
	lower := strings.ToLower(name)
	// Avoid accidentally uploading local secret files into Worker source bundles.
	if lower == ".env" || strings.HasPrefix(lower, ".env.") || strings.HasSuffix(lower, ".pem") || strings.HasSuffix(lower, ".key") {
		return true
	}
	return false
}

// packWorkerDir lists the text files under dir as {path, content} entries with forward-slash
// paths relative to dir, sorted, checked against the limits. Symlinks are skipped, as the
// panel's template copy does. A binary file is an error: the Worker API takes text only.
func packWorkerDir(dir string, limits workerLimits) ([]map[string]string, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("--dir %s is not a directory", dir)
	}
	var files []map[string]string
	total := 0
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if workerSkipDirs[name] {
				return filepath.SkipDir
			}
			return nil
		}
		if skipWorkerFile(name) || !d.Type().IsRegular() {
			return nil // symlinks, devices, sockets, local env/key files
		}
		slash := filepath.ToSlash(rel)
		for seg := range strings.SplitSeq(slash, "/") {
			if workerSkipDirs[seg] {
				return nil
			}
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if fi.Size() > int64(limits.fileBytes) {
			return fmt.Errorf("%s is %d bytes; an %s Worker file is at most %d bytes", slash, fi.Size(), limits.name, limits.fileBytes)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if !utf8.Valid(b) || strings.IndexByte(string(b), 0) >= 0 {
			return fmt.Errorf("%s is not a text file; the Worker API takes text files only", slash)
		}
		total += len(b)
		if total > limits.totalBytes {
			return fmt.Errorf("the source exceeds %d bytes in total (%s Worker limit)", limits.totalBytes, limits.name)
		}
		files = append(files, map[string]string{"path": slash, "content": string(b)})
		if len(files) > limits.files {
			return fmt.Errorf("more than %d files (%s Worker limit)", limits.files, limits.name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("--dir holds no text files")
	}
	sort.Slice(files, func(i, j int) bool { return files[i]["path"] < files[j]["path"] })
	return files, nil
}
