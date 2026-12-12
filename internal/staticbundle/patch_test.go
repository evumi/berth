package staticbundle

import (
	"bytes"
	"path/filepath"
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
