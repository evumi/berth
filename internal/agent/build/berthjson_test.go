package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadPlatformFiles(t *testing.T) {
	write := func(t *testing.T, p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	good := `{"crons":[{"name":"a","schedule":"@daily","command":["true"]}],"predeploy":["npm","run","migrate"]}`

	t.Run("none", func(t *testing.T) {
		root := t.TempDir()
		p, err := readPlatformFiles(root, root)
		if err != nil || p.haveBerth || p.haveVercel {
			t.Fatalf("%+v %v", p, err)
		}
	})
	t.Run("subdir first, root fallback", func(t *testing.T) {
		root := t.TempDir()
		sub := filepath.Join(root, "app")
		write(t, filepath.Join(root, "berth.json"), `{"crons":[]}`)
		write(t, filepath.Join(sub, "berth.json"), good)
		write(t, filepath.Join(root, "vercel.json"), `{"crons":[{"path":"/api/x","schedule":"0 * * * *"}]}`)
		p, err := readPlatformFiles(root, sub)
		if err != nil || string(p.berth) != good || !p.haveVercel || !strings.Contains(string(p.vercel), "/api/x") {
			t.Fatalf("%+v %v", p, err)
		}
	})
	t.Run("symlink refused", func(t *testing.T) {
		root := t.TempDir()
		write(t, filepath.Join(root, "other.json"), good)
		if err := os.Symlink("other.json", filepath.Join(root, "berth.json")); err != nil {
			t.Fatal(err)
		}
		if _, err := readPlatformFiles(root, root); err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("directory refused", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "vercel.json"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := readPlatformFiles(root, root); err == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("too large", func(t *testing.T) {
		root := t.TempDir()
		write(t, filepath.Join(root, "berth.json"), `{"x":"`+strings.Repeat("a", 70<<10)+`"}`)
		if _, err := readPlatformFiles(root, root); err == nil || !strings.Contains(err.Error(), "larger than 64 KB") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("invalid fails with the parse error", func(t *testing.T) {
		root := t.TempDir()
		write(t, filepath.Join(root, "berth.json"), `{"crons":[{"name":"a","schedule":"61 * * * *","command":["x"]}]}`)
		_, err := readPlatformFiles(root, root)
		if err == nil || !strings.HasPrefix(err.Error(), "berth.json: crons[0].schedule") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("invalid vercel.json ignored when berth.json exists", func(t *testing.T) {
		root := t.TempDir()
		write(t, filepath.Join(root, "berth.json"), good)
		write(t, filepath.Join(root, "vercel.json"), `{not json`)
		if _, err := readPlatformFiles(root, root); err != nil {
			t.Fatal(err)
		}
	})
}
