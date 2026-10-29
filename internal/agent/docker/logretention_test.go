package docker

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestPruneLogFiles(t *testing.T) {
	now := time.Now()
	day := 24 * time.Hour
	type file struct {
		suffix string // "" is the active file
		size   int
		age    time.Duration
	}
	tests := []struct {
		name     string
		files    []file
		maxAge   time.Duration
		maxBytes int64
		left     []string
		removed  int
		freed    int64
		empty    bool // the active file was emptied
	}{
		{
			name:   "rotated files past the age go, newer ones stay",
			files:  []file{{"", 10, 0}, {".1", 10, 2 * day}, {".2", 10, 40 * day}, {".3", 10, 50 * day}},
			maxAge: 30 * day, left: []string{"", ".1"}, removed: 2, freed: 20,
		},
		{
			name:     "size counts newest first",
			files:    []file{{"", 10, 0}, {".1", 10, 0}, {".2", 10, 0}, {".3", 10, 0}},
			maxBytes: 25, left: []string{"", ".1"}, removed: 2, freed: 20,
		},
		{
			name:   "an older file past a dropped one goes too",
			files:  []file{{"", 1, 0}, {".1", 1, 40 * day}, {".2", 1, 10 * day}},
			maxAge: 30 * day, left: []string{""}, removed: 2, freed: 2,
		},
		{
			name:   "an idle container's active file is emptied",
			files:  []file{{"", 10, 40 * day}},
			maxAge: 30 * day, left: []string{""}, removed: 1, freed: 10, empty: true,
		},
		{
			name:     "an active file over a lowered cap is emptied",
			files:    []file{{"", 10, 0}, {".1", 5, 0}},
			maxBytes: 8, left: []string{""}, removed: 2, freed: 15, empty: true,
		},
		{
			name:  "no limits leave everything",
			files: []file{{"", 10, 40 * day}, {".1", 10, 50 * day}},
			left:  []string{"", ".1"},
		},
		{
			name:   "compressed and foreign files are left alone",
			files:  []file{{"", 1, 0}, {".1.gz", 100, 50 * day}, {".bak", 100, 50 * day}},
			maxAge: 30 * day, maxBytes: 2, left: []string{"", ".1.gz", ".bak"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "abc-json.log")
			for _, f := range tt.files {
				p := path + f.suffix
				if err := os.WriteFile(p, make([]byte, f.size), 0o600); err != nil {
					t.Fatal(err)
				}
				mt := now.Add(-f.age)
				if err := os.Chtimes(p, mt, mt); err != nil {
					t.Fatal(err)
				}
			}
			n, freed, err := pruneLogFiles(path, tt.maxAge, tt.maxBytes, now)
			if err != nil {
				t.Fatal(err)
			}
			if n != tt.removed || freed != tt.freed {
				t.Fatalf("removed %d files / %d bytes, want %d / %d", n, freed, tt.removed, tt.freed)
			}
			var left []string
			for _, f := range tt.files {
				if _, err := os.Stat(path + f.suffix); err == nil {
					left = append(left, f.suffix)
				}
			}
			if !slices.Equal(left, tt.left) {
				t.Fatalf("left %q, want %q", left, tt.left)
			}
			if fi, _ := os.Stat(path); (fi.Size() == 0) != tt.empty && tt.files[0].size > 0 {
				t.Fatalf("active file size %d, emptied want %v", fi.Size(), tt.empty)
			}
		})
	}
}

func TestPruneLogFilesRefusesOtherPaths(t *testing.T) {
	for _, p := range []string{"relative-json.log", "/etc/passwd"} {
		if _, _, err := pruneLogFiles(p, time.Hour, 1, time.Now()); err == nil {
			t.Fatalf("%s: no error", p)
		}
	}
	if n, _, err := pruneLogFiles("", time.Hour, 1, time.Now()); n != 0 || err != nil {
		t.Fatal("an empty path (not json-file) must be skipped")
	}
}
