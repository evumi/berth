package workerbundle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validSource() Source {
	return Source{Files: map[string]string{"functions/index.ts": "export const GET = () => ({ok:true})"}, Revision: "wrev_test", Database: "sqlite"}
}

func TestValidateWorkerSource(t *testing.T) {
	for name, mutate := range map[string]func(*Source){
		"escape":          func(s *Source) { s.Files["../escaped.ts"] = "" },
		"backslash":       func(s *Source) { s.Files[`lib\escape.ts`] = "" },
		"dockerfile":      func(s *Source) { s.Files["Dockerfile"] = "FROM evil" },
		"package":         func(s *Source) { s.Files["package.json"] = "{}" },
		"extension":       func(s *Source) { s.Files["functions/data.json"] = "{}" },
		"route collision": func(s *Source) { s.Files["functions/users.ts"] = ""; s.Files["functions/users/index.ts"] = "" },
		"param collision": func(s *Source) { s.Files["functions/[id].ts"] = ""; s.Files["functions/[name].ts"] = "" },
		"duplicate param": func(s *Source) { s.Files["functions/[id]/[id].ts"] = "" },
		"reserved route":  func(s *Source) { s.Files["functions/__berth/events.ts"] = "" },
		"case collision":  func(s *Source) { s.Files["lib/Foo.ts"] = ""; s.Files["lib/foo.ts"] = "" },
		"file limit":      func(s *Source) { s.Files["lib/large.ts"] = strings.Repeat("x", MaxFileBytes+1) },
		"source limit": func(s *Source) {
			for _, n := range []string{"a", "b", "c", "d", "e"} {
				s.Files["lib/"+n+".ts"] = strings.Repeat("x", MaxFileBytes)
			}
		},
		"NUL":              func(s *Source) { s.Files["lib/a.ts"] = "\x00" },
		"local dependency": func(s *Source) { s.Dependencies = map[string]string{"evil": "file:/etc"} },
		"SDK override":     func(s *Source) { s.Dependencies = map[string]string{"@evumi/berth": "latest"} },
		"database":         func(s *Source) { s.Database = "postgres" },
		"events ambiguity": func(s *Source) { s.Files["events.ts"] = ""; s.Files["events.js"] = "" },
	} {
		t.Run(name, func(t *testing.T) {
			s := validSource()
			mutate(&s)
			if _, err := Validate(s); err == nil {
				t.Fatal("accepted invalid source")
			}
		})
	}
}

func TestWorkerContextIsPrivateDeterministicAndDoesNotExecuteSource(t *testing.T) {
	s := validSource()
	s.Files["functions/users/[id].ts"] = "throw new Error('must not run on agent')"
	s.Files["lib/util.ts"] = "export const name = 'shared'"
	s.Files["__interceptor__.ts"] = "export default async (ctx, next) => next(ctx)"
	s.Files["events.ts"] = "export const scheduled = () => {}"
	s.Dependencies = map[string]string{"zod": "4.3.6"}
	routes, err := Validate(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes[1].Path != "/users/:id" {
		t.Fatalf("routes %+v", routes)
	}
	dir, err := Write(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{".", "functions/users/[id].ts", ".berth/manifest.ts", "vendor/berth-sdk/src/index.ts"} {
		st, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm()&0077 != 0 {
			t.Errorf("%s not private: %v", name, st.Mode())
		}
	}
	manifest, err := os.ReadFile(filepath.Join(dir, ".berth/manifest.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(manifest), "lib/util.ts") || !strings.Contains(string(manifest), "../__interceptor__.ts") {
		t.Fatalf("manifest %s", manifest)
	}
	dockerfile, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dockerfile), BunImage) || !strings.Contains(string(dockerfile), `"--no-install"`) || !strings.Contains(string(dockerfile), "USER bun") {
		t.Fatalf("Dockerfile %s", dockerfile)
	}
	s.Lockfile = "{\"lockfileVersion\":1}"
	second, err := Write(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(second)
	dockerfile, _ = os.ReadFile(filepath.Join(second, "Dockerfile"))
	if !strings.Contains(string(dockerfile), "--frozen-lockfile") {
		t.Fatal("lock not frozen")
	}
}
