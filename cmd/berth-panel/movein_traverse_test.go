package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A node installed by the node installer has /var/lib/berth as 0700 root: the moved panel's own
// user could not reach its data directory below it (mkdir: permission denied, restart loop).
func TestTraversableGrantsSearchOnly(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "var", "lib", "berth")
	if err := os.MkdirAll(filepath.Join(parent, "panel-standby"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := traversable(parent, root); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(parent)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o701 {
		t.Fatalf("mode %o, want 0701 (search for others, nothing else)", got)
	}
	if fi, _ := os.Stat(filepath.Join(parent, "panel-standby")); fi.Mode().Perm() != 0o700 {
		t.Fatal("the data directory itself was opened up")
	}
}
