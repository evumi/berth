package docker

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
)

func buildNodePnpmSnapshotTar(b *testing.B, numFiles, numSymlinks int) []byte {
	b.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for i := range 200 {
		dir := fmt.Sprintf("node_modules/.pnpm/pkg-%03d@1.0.0/node_modules/pkg-%03d", i, i)
		if err := tw.WriteHeader(&tar.Header{Name: dir, Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			b.Fatal(err)
		}
	}
	payload := []byte("export default 42;\n")
	for i := range numFiles {
		pkg := i % 200
		name := fmt.Sprintf("node_modules/.pnpm/pkg-%03d@1.0.0/node_modules/pkg-%03d/file-%05d.js", pkg, pkg, i)
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(payload))}); err != nil {
			b.Fatal(err)
		}
		if _, err := tw.Write(payload); err != nil {
			b.Fatal(err)
		}
	}
	for i := range numSymlinks {
		pkg := i % 200
		linkName := fmt.Sprintf("node_modules/bin-link-%04d", i)
		target := fmt.Sprintf(".pnpm/pkg-%03d@1.0.0/node_modules/pkg-%03d/file-%05d.js", pkg, pkg, i)
		if err := tw.WriteHeader(&tar.Header{Name: linkName, Typeflag: tar.TypeSymlink, Mode: 0o777, Linkname: target}); err != nil {
			b.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		b.Fatal(err)
	}
	return buf.Bytes()
}

func BenchmarkSanitizeTarStreamSymlinks(b *testing.B) {
	rawTar := buildNodePnpmSnapshotTar(b, 10000, 2000)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		var entriesDone, benignClosePipe atomic.Bool
		if err := sanitizeTarStream(bytes.NewReader(rawTar), io.Discard, 1<<30, &entriesDone, &benignClosePipe); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkProcRingBufferAppend(b *testing.B) {
	rb := newProcRingBuffer(sandboxProcLogRingBytes)
	line := bytes.Repeat([]byte("a"), 99)
	line = append(line, '\n')
	// Pre-fill ring buffer to full 1 MiB capacity.
	fill := bytes.Repeat(line, sandboxProcLogRingBytes/len(line)+1)
	rb.Append(fill)

	b.SetBytes(int64(len(line)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rb.Append(line)
	}
}
