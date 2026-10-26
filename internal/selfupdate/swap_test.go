package selfupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSwapAndRestore(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "berth-panel")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("new"))
	n, err := WriteFileSync(dir, ".new-*", strings.NewReader("new"), 0o755, 1<<20, hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	if err := Swap(exe, n); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new" {
		t.Fatalf("exe = %q", b)
	}
	if b, _ := os.ReadFile(exe + PrevSuffix); string(b) != "old" {
		t.Fatalf("prev = %q", b)
	}
	st, _ := os.Stat(exe)
	if st.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", st.Mode())
	}
	if err := Restore(exe); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Fatalf("restored exe = %q", b)
	}
	// A second swap replaces .prev with the binary that ran before it.
	n, _ = WriteFileSync(dir, ".new-*", strings.NewReader("newer"), 0o755, 0, "")
	if err := Swap(exe, n); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe + PrevSuffix); string(b) != "old" {
		t.Fatalf("prev after 2nd swap = %q", b)
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 2 {
		t.Fatalf("leftover files: %v", left)
	}
}

func TestWriteFileSyncChecksAndLimits(t *testing.T) {
	dir := t.TempDir()
	if _, err := WriteFileSync(dir, "x-*", strings.NewReader("data"), 0o644, 0, strings.Repeat("0", 64)); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("want checksum mismatch, got %v", err)
	}
	if _, err := WriteFileSync(dir, "x-*", strings.NewReader("too long"), 0o644, 3, ""); err == nil {
		t.Fatal("want size error")
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestSwapRefusesOtherDirectory(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	exe := filepath.Join(a, "bin")
	os.WriteFile(exe, []byte("x"), 0o755)
	n := filepath.Join(b, "new")
	os.WriteFile(n, []byte("y"), 0o755)
	if err := Swap(exe, n); err == nil {
		t.Fatal("swap across directories must fail (rename is not atomic there)")
	}
}

func TestCheckWritable(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "bin")
	if err := CheckWritable(exe); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() == 0 {
		t.Skip("root writes everywhere")
	}
	ro := filepath.Join(dir, "ro")
	os.Mkdir(ro, 0o555)
	if err := CheckWritable(filepath.Join(ro, "bin")); err == nil {
		t.Fatal("want ErrNotWritable")
	}
}

func TestSupervised(t *testing.T) {
	t.Setenv("INVOCATION_ID", "")
	t.Setenv("NOTIFY_SOCKET", "")
	t.Setenv("BERTH_SUPERVISED", "")
	if Supervised() {
		t.Fatal("not supervised")
	}
	t.Setenv("INVOCATION_ID", "abc")
	if !Supervised() {
		t.Fatal("systemd sets INVOCATION_ID")
	}
}
