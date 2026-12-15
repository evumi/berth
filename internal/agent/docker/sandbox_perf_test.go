package docker

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/api/types/container"
)

func TestProcRingBufferCircularCorrectness(t *testing.T) {
	const capBytes = 32
	rb := newProcRingBuffer(capBytes)
	var naive []byte
	appendBoth := func(s string) {
		b := []byte(s)
		rb.Append(b)
		naive = append(naive, b...)
		if len(naive) > capBytes {
			naive = naive[len(naive)-capBytes:]
		}
		if got := string(rb.Tail(0)); got != string(naive) {
			t.Fatalf("after %q: Tail(0)=%q want %q", s, got, string(naive))
		}
		for _, k := range []int{1, 5, 16, 31, 32, 64} {
			want := naive
			if k < len(want) {
				want = want[len(want)-k:]
			}
			if got := string(rb.Tail(k)); got != string(want) {
				t.Fatalf("after %q: Tail(%d)=%q want %q", s, k, got, string(want))
			}
		}
	}
	if rb.Tail(10) != nil {
		t.Fatal("empty ring buffer should return nil")
	}
	appendBoth("hello")
	appendBoth("-world-0123456789")
	for i := range 25 {
		appendBoth(fmt.Sprintf("line-%02d\n", i))
	}
	appendBoth("0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
	appendBoth("tail!")
}

func TestSanitizeTarStreamSymlinkSubtreeConflict(t *testing.T) {
	for _, tc := range []struct {
		name  string
		specs []tarSpec
	}{
		{
			name: "symlink replaces implicit ancestor dir",
			specs: []tarSpec{
				{hdr: tar.Header{Name: "pkg/sub/file.txt", Mode: 0o644}, body: []byte("hi")},
				{hdr: tar.Header{Name: "pkg/sub", Typeflag: tar.TypeSymlink, Linkname: "../other"}},
			},
		},
		{
			name: "symlink replaces explicit dir",
			specs: []tarSpec{
				{hdr: tar.Header{Name: "pkg/empty", Typeflag: tar.TypeDir, Mode: 0o755}},
				{hdr: tar.Header{Name: "pkg/empty", Typeflag: tar.TypeSymlink, Linkname: "../other"}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			for _, s := range tc.specs {
				h := s.hdr
				if h.Typeflag == 0 || h.Typeflag == tar.TypeReg {
					h.Typeflag = tar.TypeReg
					h.Size = int64(len(s.body))
				}
				if err := tw.WriteHeader(&h); err != nil {
					t.Fatal(err)
				}
				if len(s.body) > 0 {
					if _, err := tw.Write(s.body); err != nil {
						t.Fatal(err)
					}
				}
			}
			_ = tw.Close()
			var done, broken atomic.Bool
			if err := sanitizeTarStream(bytes.NewReader(buf.Bytes()), io.Discard, 1<<20, &done, &broken); err == nil {
				t.Fatalf("%s: expected conflict error", tc.name)
			}
		})
	}
}

func TestSandboxRedactorCache(t *testing.T) {
	rt := &Runtime{sbxCheckpointDir: t.TempDir()}
	ins1 := container.InspectResponse{
		ID: "cid_1",
		Config: &container.Config{
			Env:    []string{"API_TOKEN=super_secret_token_1"},
			Labels: map[string]string{LabelRedactEnv: "API_TOKEN"},
		},
	}
	r1 := rt.sandboxRedactor("sbx_cache1", ins1, nil)
	r2 := rt.sandboxRedactor("sbx_cache1", ins1, nil)
	if r1 != r2 {
		t.Fatal("expected cached *redact.Redactor pointer reuse when extraEnv is empty")
	}
	if got := r1.String("tok=super_secret_token_1"); got != "tok=***" {
		t.Fatalf("unexpected redaction: %q", got)
	}
	// Adding a runtime secret invalidates the cache.
	if err := rt.rememberSandboxSecrets("sbx_cache1", []string{"runtime_secret_2"}); err != nil {
		t.Fatal(err)
	}
	r3 := rt.sandboxRedactor("sbx_cache1", ins1, nil)
	if r3 == r1 {
		t.Fatal("expected cache invalidation after rememberSandboxSecrets")
	}
	if got := r3.String("a=super_secret_token_1 b=runtime_secret_2"); got != "a=*** b=***" {
		t.Fatalf("unexpected redaction after remember: %q", got)
	}
	// Passing an already-remembered secret still hits the cached redactor.
	r4 := rt.sandboxRedactor("sbx_cache1", ins1, map[string]string{"CTX_KEY": "runtime_secret_2"})
	if r4 != r3 {
		t.Fatal("expected cache hit when extraEnv secrets are a subset of base secrets")
	}
}

func TestSandboxStreamSafeTarExtractScript(t *testing.T) {
	if _, err := exec.LookPath("/bin/sh"); err != nil {
		t.Skip("/bin/sh unavailable")
	}
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar unavailable")
	}

	buildTar := func(t *testing.T, specs []tarSpec) []byte {
		t.Helper()
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, s := range specs {
			h := s.hdr
			if h.Typeflag == 0 || h.Typeflag == tar.TypeReg {
				h.Typeflag = tar.TypeReg
				h.Size = int64(len(s.body))
				if h.Mode == 0 {
					h.Mode = 0o644
				}
			}
			if err := tw.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
			if len(s.body) > 0 {
				if _, err := tw.Write(s.body); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	runExtract := func(t *testing.T, base string, tarData []byte) error {
		t.Helper()
		stage := filepath.Join(base, ".berth-stage-test")
		cmd := exec.Command("/bin/sh", "-c", sandboxStreamSafeTarExtractScript, "--", base, stage)
		cmd.Stdin = bytes.NewReader(tarData)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, string(out))
		}
		if _, statErr := os.Lstat(stage); !os.IsNotExist(statErr) {
			t.Fatalf("staging dir %s not cleaned up", stage)
		}
		return nil
	}

	t.Run("zero subdirectories (top-level files only)", func(t *testing.T) {
		base := t.TempDir()
		tarData := buildTar(t, []tarSpec{
			{hdr: tar.Header{Name: "README.md"}, body: []byte("hello world\n")},
			{hdr: tar.Header{Name: "index.ts"}, body: []byte("export const x = 1;\n")},
		})
		if err := runExtract(t, base, tarData); err != nil {
			t.Fatalf("extract top-level files failed: %v", err)
		}
		for name, want := range map[string]string{
			"README.md": "hello world\n",
			"index.ts":  "export const x = 1;\n",
		} {
			got, err := os.ReadFile(filepath.Join(base, name))
			if err != nil || string(got) != want {
				t.Fatalf("%s = %q (%v), want %q", name, got, err, want)
			}
		}
	})

	t.Run("subdirectories and nested files", func(t *testing.T) {
		base := t.TempDir()
		tarData := buildTar(t, []tarSpec{
			{hdr: tar.Header{Name: "top.txt"}, body: []byte("top")},
			{hdr: tar.Header{Name: "a/b/c.txt"}, body: []byte("nested")},
			{hdr: tar.Header{Name: "empty-dir", Typeflag: tar.TypeDir, Mode: 0o755}},
		})
		if err := runExtract(t, base, tarData); err != nil {
			t.Fatalf("extract with subdirectories failed: %v", err)
		}
		for name, want := range map[string]string{
			"top.txt":   "top",
			"a/b/c.txt": "nested",
		} {
			got, err := os.ReadFile(filepath.Join(base, name))
			if err != nil || string(got) != want {
				t.Fatalf("%s = %q (%v), want %q", name, got, err, want)
			}
		}
		if st, err := os.Stat(filepath.Join(base, "empty-dir")); err != nil || !st.IsDir() {
			t.Fatalf("empty-dir missing or not dir: %v", err)
		}
	})

	t.Run("exact multiple of 200 subdirectories", func(t *testing.T) {
		base := t.TempDir()
		specs := make([]tarSpec, 0, 201)
		for i := range 200 {
			specs = append(specs, tarSpec{
				hdr: tar.Header{Name: fmt.Sprintf("d%03d", i), Typeflag: tar.TypeDir, Mode: 0o755},
			})
		}
		specs = append(specs, tarSpec{hdr: tar.Header{Name: "d199/ok.txt"}, body: []byte("200")})
		if err := runExtract(t, base, buildTar(t, specs)); err != nil {
			t.Fatalf("extract 200 subdirs failed: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(base, "d199", "ok.txt"))
		if err != nil || string(got) != "200" {
			t.Fatalf("d199/ok.txt = %q (%v), want 200", got, err)
		}
	})
}
