package workerbundle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateApp(t *testing.T) {
	ok := map[string]string{"package.json": "{}", "berth.json": "{}", "src/routes/index.tsx": "export {}", ".env.example": "A=1"}
	if err := ValidateApp(ok); err != nil {
		t.Fatalf("valid app: %v", err)
	}
	many := map[string]string{}
	for i := 0; i <= MaxAppFiles; i++ {
		many[strings.Repeat("a", 1+i%200)+"/"+string(rune('a'+i%26))+strings.Repeat("b", i/26)] = ""
	}
	big := map[string]string{}
	for i := 0; i < 9; i++ {
		big[string(rune('a'+i))] = strings.Repeat("x", MaxAppFileBytes)
	}
	cases := map[string]map[string]string{
		"empty":          {},
		"too many":       many,
		"too large":      {"a.txt": strings.Repeat("x", MaxAppFileBytes+1)},
		"total":          big,
		"binary":         {"logo.png": "\x89PNG\x00"},
		"invalid utf8":   {"a.txt": "\xff\xfe"},
		"absolute":       {"/etc/passwd": "x"},
		"dotdot":         {"../x": "x"},
		"unclean":        {"a//b": "x"},
		"backslash":      {"a\\b": "x"},
		"dash":           {"-rf": "x"},
		"control":        {"a\nb": "x"},
		"platform dir":   {".berth/runner.ts": "x"},
		"git dir":        {"src/.git/config": "x"},
		"node_modules":   {"node_modules/x/index.js": "x"},
		"case collision": {"README.md": "a", "readme.md": "b"},
		"file and dir":   {"src": "x", "src/a.ts": "y"},
	}
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			if err := ValidateApp(files); err == nil {
				t.Fatal("want an error")
			}
		})
	}
}

func TestWriteAppFiles(t *testing.T) {
	dir := t.TempDir()
	if err := WriteAppFiles(dir, map[string]string{"package.json": "{}", "src/db/schema.ts": "export {}"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "src", "db", "schema.ts"))
	if err != nil || string(b) != "export {}" {
		t.Fatalf("schema.ts: %q %v", b, err)
	}
	if err := WriteAppFiles(t.TempDir(), map[string]string{"../escape": "x"}); err == nil {
		t.Fatal("an invalid set must not be written")
	}
}

func TestWriteAppEditableLockfile(t *testing.T) {
	dockerfile := func(a App) (string, string) {
		t.Helper()
		dir := appRepo(t)
		if err := os.Remove(filepath.Join(dir, "bun.lock")); err != nil {
			t.Fatal(err)
		}
		dfDir, err := WriteApp(dir, a)
		if err != nil {
			t.Fatal(err)
		}
		df, err := os.ReadFile(filepath.Join(dfDir, "Dockerfile"))
		if err != nil {
			t.Fatal(err)
		}
		lock, _ := os.ReadFile(filepath.Join(dir, "bun.lock"))
		return string(df), string(lock)
	}
	// The first build of a revision may resolve: users cannot regenerate bun.lock in the panel.
	df, _ := dockerfile(App{Config: tanstack(), Database: "libsql", Editable: true})
	if strings.Contains(df, "--frozen-lockfile") || !strings.Contains(df, `["bun", "install"]`) {
		t.Errorf("first build must install without a frozen lockfile:\n%s", df)
	}
	// Later builds of the revision are pinned to the lock the first one produced.
	df, lock := dockerfile(App{Config: tanstack(), Database: "libsql", Editable: true, Lockfile: `{"lockfileVersion":1}`})
	if !strings.Contains(df, `["bun", "install", "--frozen-lockfile"]`) || lock != `{"lockfileVersion":1}` {
		t.Errorf("rebuild must use the recorded lock (%q):\n%s", lock, df)
	}
	if _, err := WriteApp(appRepo(t), App{Config: tanstack(), Database: "libsql", Editable: true, Lockfile: strings.Repeat("x", MaxLockBytes+1)}); err == nil {
		t.Error("an oversized recorded lock must be refused")
	}
	// A Git Worker still has to commit its lock.
	dir := appRepo(t)
	os.Remove(filepath.Join(dir, "bun.lock"))
	if _, err := WriteApp(dir, App{Config: tanstack(), Database: "libsql"}); err == nil {
		t.Error("a Git app without bun.lock must be refused")
	}
}
