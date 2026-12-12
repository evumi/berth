package staticbundle

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func makeZip(t *testing.T, files []MemoryFile, mutate func(*zip.FileHeader)) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		h := &zip.FileHeader{Name: f.Path, Method: zip.Deflate}
		if mutate != nil {
			mutate(h)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(f.Data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTar(t *testing.T, files []MemoryFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.Path, Mode: 0o644, Size: int64(len(f.Data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.Data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUploadFormatParity(t *testing.T) {
	files := []MemoryFile{
		{"dist/index.html", bytes.Repeat([]byte("<h1>Site</h1>"), 300)},
		{"dist/assets/app.js", []byte("app")},
		{"dist/_redirects", []byte("/old /new 301\n")},
		{"dist/_headers", []byte("/*\n  X-Test: present\n")},
	}
	opts := PackOptions{StripSingleRoot: true, PromoteSingleHTML: true}
	p := filepath.Join(t.TempDir(), "out.site")
	res, err := PackMemoryFiles(files, p, opts)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := ReadManifest(p)
	if err != nil {
		t.Fatal(err)
	}
	if res.FileCount != 2 || len(manifest.Headers) != 1 || len(manifest.Redirects) != 1 ||
		manifest.Files["index.html"].BrotliSize == 0 || manifest.Files["index.html"].GzipSize == 0 ||
		manifest.Files["assets/app.js"].Size != 3 || res.StrippedRoot != "dist" || res.PromotedHTML != "" {
		t.Fatalf("bad transformed bundle: %+v %+v", res, manifest)
	}
	// Wrapper, order, desktop metadata and transport do not affect publish deduplication.
	files[0], files[1] = files[1], files[0]
	files = append(files, MemoryFile{".DS_Store", nil}, MemoryFile{"__MACOSX/dist/file", nil})
	data := makeZip(t, files, nil)
	z, err := PackZip(bytes.NewReader(data), int64(len(data)), p, opts)
	if err != nil || !reflect.DeepEqual(z, res) {
		t.Fatalf("ZIP mismatch: %v, %+v", err, z)
	}
	ts, err := PackTar(bytes.NewReader(makeTar(t, files)), p, opts)
	if err != nil || !reflect.DeepEqual(ts, res) {
		t.Fatalf("tar mismatch: %v, %+v", err, ts)
	}
	b, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	e, ok := b.Lookup("index.html")
	if !ok {
		t.Fatal("missing index")
	}
	if body, err := io.ReadAll(e.RawReader()); err != nil || !bytes.Equal(body, files[1].Data) {
		t.Fatalf("invalid body: %v", err)
	}
}

func TestUploadTransforms(t *testing.T) {
	for _, tc := range []struct {
		files               []string
		strip, promote      bool
		want, root, renamed string
	}{
		{[]string{"dist/report.HTM"}, true, true, "index.html", "dist", "dist/report.HTM"},
		{[]string{"report.html"}, true, true, "index.html", "", "report.html"},
		{[]string{"dist/report.html"}, false, false, "dist/report.html", "", ""},
		{[]string{"dist/doc.pdf"}, true, true, "doc.pdf", "dist", ""},
		{[]string{"dist/nested/index.html"}, true, false, "nested/index.html", "dist", ""},
		{[]string{"dist/a", "dist2/b"}, true, true, "dist/a", "", ""},
		{[]string{"dist/a", "index.html"}, true, true, "dist/a", "", ""},
	} {
		files := make([]MemoryFile, len(tc.files))
		for i, f := range tc.files {
			files[i].Path = f
		}
		data := makeZip(t, files, nil)
		result, err := PackZip(bytes.NewReader(data), int64(len(data)), filepath.Join(t.TempDir(), "site"), PackOptions{StripSingleRoot: tc.strip, PromoteSingleHTML: tc.promote})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := result.Manifest.Files[tc.want]; !ok || result.StrippedRoot != tc.root || result.PromotedHTML != tc.renamed {
			t.Errorf("%v: %+v, %+v", tc.files, result, result.Manifest.Files)
		}
	}
}

func TestAllUploadFormatsRejectUnsafePaths(t *testing.T) {
	p := filepath.Join(t.TempDir(), "invalid.site")
	opts := PackOptions{StripSingleRoot: true, PromoteSingleHTML: true}
	for _, name := range []string{
		"../escape", "dist/../../file", "/root/file", "C:/file", "a\\b", "a\tfile",
		"a//file", "dist/.git/config", "dist/_berth/auth", "dist/_berth_manifest.json",
		"._berth_br/file", "._berth_gz/file", ".__berth_br/file", ".__berth_gz/file",
		"./dist/index.html", // duplicates first entry on normalization
	} {
		files := []MemoryFile{{"dist/index.html", nil}, {name, []byte("x")}}
		if _, err := PackMemoryFiles(files, p, opts); err == nil {
			t.Errorf("memory accepted %q", name)
		}
		data := makeZip(t, files, nil)
		if _, err := PackZip(bytes.NewReader(data), int64(len(data)), p, opts); err == nil {
			t.Errorf("zip accepted %q", name)
		}
		if _, err := PackTar(bytes.NewReader(makeTar(t, files)), p, opts); err == nil {
			t.Errorf("tar accepted %q", name)
		}
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("invalid output kept: %v", err)
	}
}

func TestPackZipRejectsLinksSpecialFilesAndBombs(t *testing.T) {
	p := filepath.Join(t.TempDir(), "invalid.site")
	for _, tc := range []struct {
		name   string
		mutate func(*zip.FileHeader)
	}{
		{"symlink", func(h *zip.FileHeader) { h.SetMode(os.ModeSymlink | 0o777) }},
		{"device", func(h *zip.FileHeader) { h.SetMode(os.ModeDevice | 0o600) }},
		{"fifo", func(h *zip.FileHeader) { h.SetMode(os.ModeNamedPipe | 0o600) }},
		{"hardlink", func(h *zip.FileHeader) { h.Extra = append([]byte{0x0d, 0, 13, 0}, make([]byte, 13)...) }},
	} {
		data := makeZip(t, []MemoryFile{{"asset", []byte("target")}}, tc.mutate)
		if _, err := PackZip(bytes.NewReader(data), int64(len(data)), p, PackOptions{}); err == nil {
			t.Errorf("accepted %s", tc.name)
		}
	}
	// Spoofed expanded lengths must be rejected both above the cap and when
	// the decoder produces more than the central directory claimed.
	for _, declared := range []uint32{MaxFileBytes + 1, 1} {
		data := makeZip(t, []MemoryFile{{"large", bytes.Repeat([]byte("z"), 1<<16)}}, nil)
		off := bytes.LastIndex(data, []byte{'P', 'K', 1, 2})
		binary.LittleEndian.PutUint32(data[off+24:], declared)
		if _, err := PackZip(bytes.NewReader(data), int64(len(data)), p, PackOptions{}); err == nil {
			t.Errorf("accepted spoofed length %d", declared)
		}
	}
	files := make([]MemoryFile, MaxFiles+1)
	for i := range files {
		files[i].Path = fmt.Sprintf("file-%05d", i)
	}
	data := makeZip(t, files, func(h *zip.FileHeader) { h.Method = zip.Store })
	if _, err := PackZip(bytes.NewReader(data), int64(len(data)), p, PackOptions{}); err == nil || !strings.Contains(err.Error(), "entry limit") {
		t.Fatalf("zip flood: %v", err)
	}
	if _, err := PackMemoryFiles(files, p, PackOptions{}); err == nil {
		t.Fatal("accepted too many in-memory files")
	}
}

func TestTarRejectsCorruptGzipTrailer(t *testing.T) {
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	zw.Write(makeTar(t, []MemoryFile{{"index.html", []byte("hello")}}))
	zw.Close()
	b := compressed.Bytes()
	b[len(b)-1] ^= 1
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := PackTar(r, filepath.Join(t.TempDir(), "bad.site"), PackOptions{StripSingleRoot: true}); err == nil {
		t.Fatal("corrupt gzip trailer accepted")
	}
}

func TestMemoryFilesRejectSizeLimitsBeforeReading(t *testing.T) {
	p := filepath.Join(t.TempDir(), "limit.site")
	buf := make([]byte, MaxFileBytes+1)
	if _, err := PackMemoryFiles([]MemoryFile{{"oversized", buf}}, p, PackOptions{}); err == nil {
		t.Fatal("accepted file larger than 32 MiB")
	}
	var files []MemoryFile
	for i := range MaxBundleBytes / MaxFileBytes {
		files = append(files, MemoryFile{fmt.Sprint(i), buf[:MaxFileBytes]})
	}
	files = append(files, MemoryFile{"overflow", buf[:1]})
	if _, err := PackMemoryFiles(files, p, PackOptions{}); err == nil {
		t.Fatal("accepted files larger than 256 MiB total")
	}
}
