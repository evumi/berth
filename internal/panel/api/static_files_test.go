package api

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestVerifiedLocalBundleChecksFileIdentity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bundle.site")
	fixedMod := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

	if err := os.WriteFile(path, []byte("aaaa1111"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fixedMod, fixedMod); err != nil {
		t.Fatal(err)
	}
	st1, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	var cache staticManifestCache
	vk1 := verifiedLocalBundle{
		path:    path,
		sha256:  "deadbeef",
		size:    st1.Size(),
		modNano: st1.ModTime().UnixNano(),
		info:    st1,
	}
	cache.markVerifiedLocal(vk1)
	if !cache.isVerifiedLocal(vk1) {
		t.Fatal("expected exact same file identity to hit verified cache")
	}

	// Replace the file atomically with a new inode that has the exact same path, size, and mtime.
	tmp := filepath.Join(dir, "bundle.tmp")
	if err := os.WriteFile(tmp, []byte("bbbb2222"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, fixedMod, fixedMod); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	st2, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(st1, st2) {
		t.Skip("filesystem reused inode across rename")
	}

	vk2 := verifiedLocalBundle{
		path:    path,
		sha256:  "deadbeef",
		size:    st2.Size(),
		modNano: st2.ModTime().UnixNano(),
		info:    st2,
	}
	if cache.isVerifiedLocal(vk2) {
		t.Fatal("verifiedLocalBundle matched a replaced inode with identical path/size/mtime")
	}
}
