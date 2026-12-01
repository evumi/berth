package volcopy

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
)

func TestMatchExclude(t *testing.T) {
	cases := []struct {
		path  string
		globs []string
		want  bool
	}{
		{"cache/a.bin", []string{"cache/**"}, true},
		{"cache/sub/deep/x.bin", []string{"cache/**"}, true},
		{"cache", []string{"cache/**"}, false},
		{"cache", []string{"cache"}, true},
		{"cache/a.bin", []string{"cache"}, true},
		{"data/file.tmp", []string{"*.tmp"}, true},
		{"file.tmp", []string{"*.tmp"}, true},
		{"data/file.txt", []string{"*.tmp"}, false},
		{"app/node_modules/pkg/index.js", []string{"**/node_modules/**"}, true},
		{"node_modules/x.js", []string{"**/node_modules/**"}, true},
		{"logs/2026-01.log", []string{"logs/*.log"}, true},
		{"logs/sub/2026-01.log", []string{"logs/*.log"}, false},
		{"logs/sub/2026-01.log", []string{"logs/**/*.log"}, true},
		{".", []string{"*"}, false},
	}
	for _, tc := range cases {
		if got := MatchExclude(tc.path, tc.globs); got != tc.want {
			t.Errorf("MatchExclude(%q, %v) = %v, want %v", tc.path, tc.globs, got, tc.want)
		}
	}
}

func TestValidateExcludeGlobs(t *testing.T) {
	if err := ValidateExcludeGlobs([]string{"cache/**", "*.tmp", "logs/2026-*.log"}); err != nil {
		t.Fatalf("valid globs rejected: %v", err)
	}
	for _, bad := range [][]string{
		{""},
		{"/etc/passwd"},
		{"../escape"},
		{`a\b`},
		{"bad\x00glob"},
	} {
		if err := ValidateExcludeGlobs(bad); err == nil {
			t.Errorf("expected error for %v", bad)
		}
	}
}

func TestExportToWriterOnlineSkipsUnusedAndExcludesGlobs(t *testing.T) {
	vol := testVolume
	fd := newFake(t)
	fd.volumes[vol] = volume.Volume{Name: vol, Driver: "local"}
	// Simulate an active running container mounting the volume.
	fd.busy = true
	fd.source = buildTar(t, []tarEntry{
		{name: "data", dir: true},
		{name: "data/keep.txt", body: "hello"},
		{name: "data/cache", dir: true},
		{name: "data/cache/drop.bin", body: "cached"},
		{name: "data/scratch.tmp", body: "temp"},
	})

	r := &Runner{Docker: fd}
	ctx := context.Background()

	// Quiesce mode (SkipUnusedCheck=false) must refuse while container is running.
	var out bytes.Buffer
	if _, err := r.ExportToWriter(ctx, vol, ExportOptions{SkipUnusedCheck: false}, &out); err == nil {
		t.Fatal("quiesce export succeeded while container running")
	}

	// Online mode (SkipUnusedCheck=true) succeeds and filters exclude globs.
	out.Reset()
	n, err := r.ExportToWriter(ctx, vol, ExportOptions{
		SkipUnusedCheck: true,
		ExcludeGlobs:    []string{"cache/**", "*.tmp"},
	}, &out)
	if err != nil {
		t.Fatalf("online export failed: %v", err)
	}
	if n == 0 {
		t.Fatal("expected non-zero tar bytes")
	}

	// Inspect output tar: only "." and "keep.txt" and "cache" dir (or not cache/drop.bin or scratch.tmp).
	got := map[string]string{}
	tr := tar.NewReader(&out)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		got[h.Name] = string(b)
	}
	if got["keep.txt"] != "hello" {
		t.Fatalf("missing keep.txt: %v", got)
	}
	if _, ok := got["cache/drop.bin"]; ok {
		t.Fatalf("cache/drop.bin should have been excluded: %v", got)
	}
	if _, ok := got["scratch.tmp"]; ok {
		t.Fatalf("scratch.tmp should have been excluded: %v", got)
	}
}

func TestImportFromReaderRollbackOnStreamError(t *testing.T) {
	vol := "berth-org_a-svc_a-env_a-data-g1"
	fd := newFake(t)
	r := &Runner{Docker: fd}

	// Build a tar followed by an injected error simulating a SHA-256 verification failure.
	goodTar := buildTar(t, []tarEntry{
		{name: ".", dir: true},
		{name: "file.txt", body: "content"},
	})
	badReader := io.MultiReader(bytes.NewReader(goodTar), errReader{err: errors.New("sha256 mismatch")})

	owner, _, err := r.ImportFromReader(context.Background(), vol, map[string]string{"berth.managed": "1"}, badReader)
	if err == nil {
		t.Fatal("expected error from failing reader")
	}
	if owner != "" {
		t.Fatalf("expected empty owner on failure, got %q", owner)
	}
	if _, err := fd.VolumeInspect(context.Background(), vol, client.VolumeInspectOptions{}); err == nil {
		t.Fatal("failed import left destination volume behind")
	}
}

type tarEntry struct {
	name string
	dir  bool
	body string
}

func buildTar(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		if e.dir {
			if err := tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(e.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestMatchExcludePolynomialWorstCase(t *testing.T) {
	// Adversarial nested '**' pattern that caused exponential backtracking in recursive matchers.
	pattern := "**/a/**/a/**/a/**/a/**/a/**/a/**/a/**/a/**/a/**/a/**/b"
	path := strings.Repeat("a/", 30) + "c"
	start := time.Now()
	if MatchExclude(path, []string{pattern}) {
		t.Fatal("expected non-match")
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("MatchExclude took %v on adversarial glob (expected <1ms)", elapsed)
	}
	// Verify matching still works accurately on multi-globstar paths.
	if !MatchExclude(strings.Repeat("a/", 15)+"b", []string{pattern}) {
		t.Fatal("expected match for valid nested path")
	}
	// Trailing '**' still preserves parent dir while excluding descendants.
	if MatchExclude("cache", []string{"cache/**"}) {
		t.Fatal("cache/** must preserve parent cache/ dir")
	}
	if !MatchExclude("cache/sub/file.bin", []string{"cache/**"}) {
		t.Fatal("cache/** must match descendants")
	}
}
