package staticbundle

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestArtifactPatchRepackAndRules(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, "original.site")
	files := []MemoryFile{
		{"nested/report.html", bytes.Repeat([]byte("report"), 2000)},
		{"notes.md", []byte("summary")},
		{RedirectsFile, []byte("/old /new 301\n")},
		{HeadersFile, []byte("/*\n  X-Test: original\n")},
	}
	opts := PackOptions{
		Redirects: []core.StaticRedirect{{From: "/service", To: "/other", Status: 302}},
		Headers:   []core.StaticHeader{{Path: "/*", Headers: map[string]string{"X-Service": "yes"}}},
	}
	start, err := PackMemoryFiles(files, original, opts)
	if err != nil {
		t.Fatal(err)
	}
	source, err := Open(original)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	patch := func(upsert []MemoryFile, remove []string, settings PackOptions) *PackResult {
		t.Helper()
		p, err := source.Patch(filepath.Join(t.TempDir(), "patched.site"), upsert, remove, settings)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	same := patch(files[1:2], nil, opts)
	if same.SHA256 != start.SHA256 || !bytes.Equal(start.RulesJSON, same.RulesJSON) {
		t.Fatal("no-op changed the snapshot")
	}
	repacked := patch(nil, []string{"notes.md"}, PackOptions{StripSingleRoot: true, PromoteSingleHTML: true})
	m := repacked.Manifest
	if len(m.Redirects) != 1 || m.Redirects[0].From != "/old" || len(m.Headers) != 1 || m.Files["nested/report.html"].BrotliSize == 0 {
		t.Fatalf("repacking lost original paths, compression or file rules: %+v", m)
	}
	cleared := patch(nil, []string{HeadersFile, RedirectsFile}, opts)
	if len(cleared.Manifest.Headers) != 1 || len(cleared.Manifest.Redirects) != 1 || cleared.Manifest.Redirects[0].From != "/service" {
		t.Fatal("removing repository rules must preserve only service rules")
	}
	for _, key := range []string{"notes.md", ".git/config", "_berth/state/x", "../secret", "a//b"} {
		if _, err := source.Patch(filepath.Join(t.TempDir(), "bad.site"), files[1:2], []string{key}, opts); err == nil {
			t.Errorf("accepted duplicate or unsafe path %q", key)
		}
	}
}

func TestLegacyBundlePatchNoDuplicateRulesAndDeterministicCompile(t *testing.T) {
	dir := t.TempDir()
	origPath := filepath.Join(dir, "orig.site")
	files := []MemoryFile{
		{"index.html", []byte("<html><body>hello</body></html>")},
		{RedirectsFile, []byte("/file-old /file-new 301\n")},
		{HeadersFile, []byte("/assets/*\n  X-File-A: 1\n  X-File-B: 2\n")},
	}
	opts := PackOptions{
		Redirects: []core.StaticRedirect{
			{From: "/svc-a", To: "/dest-a", Status: 302},
			{From: "/svc-b/:id", To: "/dest-b/:id", Status: 301, Force: true},
		},
		Headers: []core.StaticHeader{
			{
				Path: "/*",
				Headers: map[string]string{
					"X-Frame-Options":        "DENY",
					"X-Content-Type-Options": "nosniff",
					"Referrer-Policy":        "strict-origin-when-cross-origin",
					"Permissions-Policy":     "geolocation=()",
				},
			},
		},
	}
	first, err := PackMemoryFiles(files, origPath, opts)
	if err != nil {
		t.Fatal(err)
	}
	// Deterministic HeaderRule.compile(): repeated packs produce deeply equal Manifests.
	for range 15 {
		again, err := PackMemoryFiles(files, filepath.Join(t.TempDir(), "again.site"), opts)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(first.Manifest, again.Manifest) {
			t.Fatalf("non-deterministic compiled Manifest across packs")
		}
	}

	// Create a legacy bundle by stripping rule_sources from _berth_manifest.json.
	legacyPath := filepath.Join(dir, "legacy.site")
	zr, err := zip.OpenReader(origPath)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	outFile, err := os.Create(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(outFile)
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if f.Name == ManifestName {
			var raw map[string]any
			if err := json.Unmarshal(data, &raw); err != nil {
				t.Fatal(err)
			}
			delete(raw, "rule_sources")
			data, err = json.Marshal(raw)
			if err != nil {
				t.Fatal(err)
			}
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: f.Name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := outFile.Close(); err != nil {
		t.Fatal(err)
	}

	legacy, err := Open(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if legacy.Manifest().RuleSources != nil {
		t.Fatalf("expected legacy manifest without rule_sources, got %+v", legacy.Manifest().RuleSources)
	}

	patched, err := legacy.Patch(
		filepath.Join(dir, "patched.site"),
		[]MemoryFile{{Path: "extra.txt", Data: []byte("added")}},
		nil,
		opts,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(patched.Manifest.Redirects) != 3 {
		t.Fatalf("legacy patch duplicated redirects: got %d (%+v), want 3", len(patched.Manifest.Redirects), patched.Manifest.Redirects)
	}
	if len(patched.Manifest.Headers) != 2 {
		t.Fatalf("legacy patch duplicated headers: got %d (%+v), want 2", len(patched.Manifest.Headers), patched.Manifest.Headers)
	}
	if patched.Manifest.RuleSources == nil || patched.Manifest.RuleSources.Redirects != 1 || patched.Manifest.RuleSources.Headers != 1 {
		t.Fatalf("unexpected migrated rule_sources: %+v", patched.Manifest.RuleSources)
	}
}
