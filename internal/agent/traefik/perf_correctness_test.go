package traefik

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWriteFileIfChangedSkipsUnchangedCerts(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "site.crt")
	content := []byte("-----BEGIN CERTIFICATE-----\nTEST\n-----END CERTIFICATE-----\n")
	if err := writeFileIfChanged(p, content, 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	if err := os.Chtimes(p, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	// Identical content + mode must not rewrite the file.
	if err := writeFileIfChanged(p, content, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(oldTime) {
		t.Fatalf("unchanged cert was rewritten: mtime=%v want=%v", info.ModTime(), oldTime)
	}
	// Changed content must rewrite the file.
	updated := []byte("-----BEGIN CERTIFICATE-----\nUPDATED\n-----END CERTIFICATE-----\n")
	if err := writeFileIfChanged(p, updated, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(updated) {
		t.Fatalf("updated cert mismatch: got %q", got)
	}
}
