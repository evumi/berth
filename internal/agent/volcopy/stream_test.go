package volcopy

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"path"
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

func naiveMatchExclude(entryPath string, globs []string) bool {
	if len(globs) == 0 {
		return false
	}
	entry := strings.TrimPrefix(path.Clean(entryPath), "./")
	if entry == "" || entry == "." {
		return false
	}
	base := path.Base(entry)
	parts := strings.Split(entry, "/")
	naiveMatchSegments := func(pat, segs []string) bool {
		c := make([]string, 0, len(pat))
		for _, p := range pat {
			if p == "**" && len(c) > 0 && c[len(c)-1] == "**" {
				continue
			}
			c = append(c, p)
		}
		trailing := len(c) > 0 && c[len(c)-1] == "**"
		if trailing {
			c = c[:len(c)-1]
		}
		n := len(segs)
		prev := make([]bool, n+1)
		curr := make([]bool, n+1)
		prev[0] = true
		for _, p := range c {
			clear(curr)
			if p == "**" {
				matched := false
				for j := 0; j <= n; j++ {
					if prev[j] {
						matched = true
					}
					curr[j] = matched
				}
			} else {
				for j := 0; j < n; j++ {
					if prev[j] && matchSegment(p, segs[j]) {
						curr[j+1] = true
					}
				}
			}
			prev, curr = curr, prev
		}
		if trailing {
			for j := 0; j < n; j++ {
				if prev[j] {
					return true
				}
			}
			return false
		}
		return prev[n]
	}
	naiveMatchPath := func(pattern, name string) bool {
		return naiveMatchSegments(strings.Split(pattern, "/"), strings.Split(name, "/"))
	}
	for _, raw := range globs {
		g := strings.TrimSuffix(strings.TrimPrefix(raw, "./"), "/")
		if g == "" {
			continue
		}
		if !strings.Contains(g, "/") {
			if matchSegment(g, base) || naiveMatchPath(g, entry) {
				return true
			}
			for _, seg := range parts {
				if matchSegment(g, seg) {
					return true
				}
			}
			continue
		}
		if naiveMatchPath(g, entry) {
			return true
		}
		for i := 1; i < len(parts); i++ {
			prefix := strings.Join(parts[:i], "/")
			if naiveMatchPath(g, prefix) {
				return true
			}
		}
	}
	return false
}

func TestMatchExcludeMatchesNaiveExhaustive(t *testing.T) {
	globsList := [][]string{
		{"*.tmp", "cache/**", "a/b", "logs/**/*.log", "**/node_modules/**", "thumbs/?/img_*.webp", "foo*", "**", "**/**"},
		{"./cache/", "./a/b/", "x/**/y/**", "a/b/c", "*/bar", "a/*/c", "a/**/**/b"},
		{"", "/", "./", "*", "a?c"},
	}
	paths := []string{
		"", ".", "./", "./cache", "cache", "cache/", "cache/a", "cache/a/b",
		"a", "a/b", "a/b/c", "a/b/c/d", "x/a/b", "x/y", "x/y/z", "x/m/n/y/z", "x/m/n/y",
		"logs/a.log", "logs/2026/a.log", "logs/2026/a.log/sub",
		"node_modules", "node_modules/a", "p/node_modules", "p/node_modules/a/b",
		"thumbs/1/img_01.webp", "thumbs/12/img_01.webp", "thumbs/1/img_01.webp/x",
		"foobar", "dir/foobar/x", "dir/a.tmp", "dir/a.tmp/sub",
		"a//b", "./a/./b/c", "a/b/..", "a/x/c", "a/x/y/c", "abc", "ac", "z/bar/q",
	}
	for _, globs := range globsList {
		for _, g := range globs {
			single := []string{g}
			for _, p := range paths {
				got := MatchExclude(p, single)
				want := naiveMatchExclude(p, single)
				if got != want {
					t.Errorf("MatchExclude(%q, %q) = %v, want %v", p, g, got, want)
				}
			}
		}
		for _, p := range paths {
			got := MatchExclude(p, globs)
			want := naiveMatchExclude(p, globs)
			if got != want {
				t.Errorf("MatchExclude(%q, %v) = %v, want %v", p, globs, got, want)
			}
		}
	}
	// Mutating caller's slice in place must never return stale cached results.
	mut := []string{"*.tmp"}
	if !MatchExclude("a.tmp", mut) || MatchExclude("a.log", mut) {
		t.Fatal("initial match failed")
	}
	mut[0] = "*.log"
	if MatchExclude("a.tmp", mut) || !MatchExclude("a.log", mut) {
		t.Fatal("mutated glob slice used stale cache")
	}
}
