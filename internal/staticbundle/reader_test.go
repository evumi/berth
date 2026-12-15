package staticbundle

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenFileAndReadManifestFileNoTOCTOUOrFDClose(t *testing.T) {
	src := t.TempDir()
	mustWrite(t, filepath.Join(src, "index.html"), "<h1>immutable</h1>")
	bundlePath := filepath.Join(t.TempDir(), "site.site")
	if _, err := PackDir(src, bundlePath, PackOptions{}); err != nil {
		t.Fatalf("PackDir: %v", err)
	}

	f, err := os.Open(bundlePath)
	if err != nil {
		t.Fatalf("os.Open: %v", err)
	}
	defer f.Close()

	// Drain the file cursor to EOF (as SHA-256 verification does) and unlink the path on disk
	// to prove OpenFile and ReadManifestFile read strictly via ReaderAt on f, never re-opening by path.
	if _, err := io.Copy(io.Discard, f); err != nil {
		t.Fatalf("drain f: %v", err)
	}
	if err := os.Remove(bundlePath); err != nil {
		t.Fatalf("remove path: %v", err)
	}

	m, err := ReadManifestFile(f)
	if err != nil {
		t.Fatalf("ReadManifestFile: %v", err)
	}
	if m.FileCount != 1 {
		t.Fatalf("FileCount = %d, want 1", m.FileCount)
	}
	if _, err := f.Stat(); err != nil {
		t.Fatalf("ReadManifestFile closed caller's *os.File: %v", err)
	}

	b, err := OpenFile(f)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	e, ok := b.Lookup("index.html")
	if !ok {
		t.Fatal("missing index.html")
	}
	got, err := io.ReadAll(e.RawReader())
	if err != nil {
		t.Fatalf("RawReader: %v", err)
	}
	if string(got) != "<h1>immutable</h1>" {
		t.Fatalf("got %q, want %q", got, "<h1>immutable</h1>")
	}
	if err := b.Close(); err != nil {
		t.Fatalf("Bundle.Close: %v", err)
	}
	if _, err := f.Stat(); err != nil {
		t.Fatalf("OpenFile().Close() closed caller's *os.File: %v", err)
	}

	// OpenFile(nil) returns an error cleanly.
	if _, err := OpenFile(nil); err == nil {
		t.Fatal("OpenFile(nil) = nil, want error")
	}
}
