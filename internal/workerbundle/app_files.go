package workerbundle

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// An editable app keeps a whole framework project (package.json, berth.json, src/, ...) in the
// panel instead of a repository. It is built like a Git Worker from these files.
const (
	MaxAppFiles       = 1000
	MaxAppFileBytes   = 1 << 20
	MaxAppSourceBytes = 8 << 20
)

// ValidateApp checks an editable app's file set. It is shared by the panel and agent and only
// looks at names and sizes: whether the project builds is the build's business.
func ValidateApp(files map[string]string) error {
	if len(files) == 0 || len(files) > MaxAppFiles {
		return fmt.Errorf("worker: an app must contain between 1 and %d files", MaxAppFiles)
	}
	total := 0
	folded := map[string]string{}
	for name, content := range files {
		if err := validAppFile(name); err != nil {
			return err
		}
		if len(content) > MaxAppFileBytes {
			return fmt.Errorf("worker: %s is larger than 1 MiB", name)
		}
		if !utf8.ValidString(content) || strings.ContainsRune(content, 0) {
			return fmt.Errorf("worker: %s is not a text file", name)
		}
		lower := strings.ToLower(name)
		if other, ok := folded[lower]; ok {
			return fmt.Errorf("worker: %s and %s differ only in case", other, name)
		}
		folded[lower] = name
		total += len(name) + len(content)
	}
	if total > MaxAppSourceBytes {
		return errors.New("worker: an app's files must total at most 8 MiB")
	}
	// A file and a directory of the same name cannot both be written out.
	for name := range files {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if _, ok := files[dir]; ok {
				return fmt.Errorf("worker: %s is both a file and a directory", dir)
			}
		}
	}
	return nil
}

func validAppFile(name string) error {
	if name == "" || len(name) > 240 || path.Clean(name) != name || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "-") ||
		strings.ContainsAny(name, "\\\x00") || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("worker: invalid file path %q", name)
	}
	for _, seg := range strings.Split(name, "/") {
		switch seg {
		case "..", ".":
			return fmt.Errorf("worker: invalid file path %q", name)
		case AppDir, ".git", "node_modules":
			return fmt.Errorf("worker: %s/ cannot be part of an app (%s)", seg, name)
		}
	}
	return nil
}

// WriteAppFiles writes a validated file set into the empty directory dir.
func WriteAppFiles(dir string, files map[string]string) error {
	if err := ValidateApp(files); err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		p := filepath.Join(dir, filepath.FromSlash(n))
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			return fmt.Errorf("worker: %w", err)
		}
		if err := os.WriteFile(p, []byte(files[n]), 0600); err != nil {
			return fmt.Errorf("worker: %w", err)
		}
	}
	return nil
}
