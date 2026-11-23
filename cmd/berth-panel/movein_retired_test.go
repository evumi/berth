package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A node that gave the panel away keeps the retired data directory; moving the panel back to
// it must set that aside, never an unmarked directory or this move's own.
func TestSetAsideRetired(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retired bool
		marker  string
		aside   bool
	}{
		{"retired by an earlier move", true, "pmv_old", true},
		{"this move's own data", true, "pmv_this", false},
		{"no retirement marker", false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "panel")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.retired {
				_ = os.WriteFile(filepath.Join(dir, "retired.json"), []byte(`{"reason":"moved"}`), 0o600)
			}
			if tc.marker != "" {
				_ = os.WriteFile(filepath.Join(dir, moveInMarker), []byte(tc.marker), 0o600)
			}
			if err := setAsideRetired(dir, "pmv_this"); err != nil {
				t.Fatal(err)
			}
			_, err := os.Stat(dir)
			left, _ := filepath.Glob(dir + ".retired-*")
			if gone := os.IsNotExist(err); gone != tc.aside || (len(left) == 1) != tc.aside {
				t.Fatalf("dir gone=%v, set aside=%v; want %v", gone, left, tc.aside)
			}
		})
	}
}
