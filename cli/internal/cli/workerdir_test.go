package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for p, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestPackWorkerDir(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"index.js":                "export default 1\n",
		"lib/util.ts":             "export const x = 1\n",
		"package.json":            `{"name":"w"}`,
		".git/HEAD":               "ref: refs/heads/main\n",
		"node_modules/x/index.js": "nope",
		"src/.berth/runner.js":    "nope",
		"lib/.DS_Store":           "nope",
		"docs/notes/deep/file.md": "# hi\n",
	})
	if err := os.Symlink(filepath.Join(dir, "index.js"), filepath.Join(dir, "link.js")); err != nil {
		t.Skip("symlinks unsupported:", err)
	}
	files, err := packWorkerDir(dir, workerEditorLimits)
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range files {
		paths = append(paths, f["path"])
	}
	want := []string{"docs/notes/deep/file.md", "index.js", "lib/util.ts", "package.json"}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("paths %v, want %v", paths, want)
	}
	if files[1]["content"] != "export default 1\n" {
		t.Fatalf("content %q", files[1]["content"])
	}
}

func TestPackWorkerDirLimits(t *testing.T) {
	t.Run("binary", func(t *testing.T) {
		dir := writeTree(t, map[string]string{"a.js": "ok", "img.png": "\x89PNG\x00\x01"})
		if _, err := packWorkerDir(dir, workerAppLimits); err == nil || !strings.Contains(err.Error(), "img.png is not a text file") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("file too large", func(t *testing.T) {
		dir := writeTree(t, map[string]string{"big.js": strings.Repeat("a", 256<<10+1)})
		if _, err := packWorkerDir(dir, workerEditorLimits); err == nil || !strings.Contains(err.Error(), "at most 262144 bytes") {
			t.Fatalf("err = %v", err)
		}
		if _, err := packWorkerDir(dir, workerAppLimits); err != nil {
			t.Fatalf("app limit: %v", err)
		}
	})
	t.Run("total too large", func(t *testing.T) {
		files := map[string]string{}
		for i := range 5 {
			files[string(rune('a'+i))+".js"] = strings.Repeat("b", 250<<10)
		}
		dir := writeTree(t, files)
		if _, err := packWorkerDir(dir, workerEditorLimits); err == nil || !strings.Contains(err.Error(), "in total") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("too many files", func(t *testing.T) {
		files := map[string]string{}
		for i := range 129 {
			files["f"+string(rune('0'+i%10))+"/"+strings.Repeat("x", i%7+1)+string(rune('a'+i%26))+".js"] = "1"
		}
		// Ensure 129 distinct paths.
		files = map[string]string{}
		for i := 0; i < 129; i++ {
			files[filepath.ToSlash(filepath.Join("d", "f"+itoa(i)+".js"))] = "1"
		}
		dir := writeTree(t, files)
		if _, err := packWorkerDir(dir, workerEditorLimits); err == nil || !strings.Contains(err.Error(), "more than 128 files") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("empty", func(t *testing.T) {
		dir := writeTree(t, map[string]string{".git/x": "1"})
		if _, err := packWorkerDir(dir, workerEditorLimits); err == nil || !strings.Contains(err.Error(), "no text files") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("not a directory", func(t *testing.T) {
		dir := writeTree(t, map[string]string{"f": "1"})
		if _, err := packWorkerDir(filepath.Join(dir, "f"), workerEditorLimits); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestWorkerSaveFromDir(t *testing.T) {
	dir := writeTree(t, map[string]string{"index.js": "1", "node_modules/x.js": "2"})
	got, _ := runCase(t, specCase{spec: "worker save", args: []string{"worker", "save", "--org", "org_1", "--project", "prj_1", "--dir", dir, "--revision", "abc", "--database", "libsql"}, method: "PUT", uri: prj + "/worker",
		body: `{"revision":"abc","database":"libsql","files":[{"path":"index.js","content":"1"}],"dependencies":{}}`})
	var body map[string]any
	if err := json.Unmarshal(got.body, &body); err != nil {
		t.Fatal(err)
	}
	runCase(t, specCase{spec: "worker save", args: []string{"worker", "save", "--org", "org_1", "--project", "prj_1", "--dir", dir, "--revision", "abc", "--app"}, method: "PUT", uri: prj + "/worker",
		body: `{"revision":"abc","files":[{"path":"index.js","content":"1"}],"dependencies":{}}`})
	runCase(t, specCase{args: []string{"worker", "save", "--org", "org_1", "--project", "prj_1", "--revision", "abc"}, errContains: "--dir or --data-file"})
	runCase(t, specCase{args: []string{"worker", "save", "--org", "org_1", "--project", "prj_1", "--dir", dir}, errContains: "--revision is required"})
	runCase(t, specCase{args: []string{"worker", "save", "--org", "org_1", "--project", "prj_1", "--dir", dir, "--revision", "abc", "--data-file", "@FILE@"}, file: `{"files":[]}`, errContains: "exclusive"})
}
