package build

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneTempDirs(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-48 * time.Hour)
	mk := func(name string, mod time.Time, file bool) {
		p := filepath.Join(dir, name)
		if file {
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.MkdirAll(p, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(p, "f"), make([]byte, 10), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	mk("berth-src-1", old, false)
	mk("berth-plan-2", old, false)
	mk("berth-app-3", now, false) // a build still running
	mk("berth-other-4", old, false)
	mk("unrelated", old, false)
	mk("berth-src-file", old, true)

	n, bytes, err := pruneTempDirs(dir, 24*time.Hour, now)
	if err != nil || n != 2 || bytes != 20 {
		t.Fatalf("removed %d (%d bytes), err %v", n, bytes, err)
	}
	for name, want := range map[string]bool{"berth-src-1": false, "berth-plan-2": false, "berth-app-3": true,
		"berth-other-4": true, "unrelated": true, "berth-src-file": true} {
		if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != want {
			t.Errorf("%s exists=%v, want %v", name, err == nil, want)
		}
	}
}
