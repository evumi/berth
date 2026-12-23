package workerbundle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/berthjson"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
)

func appRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{"package.json": `{"name":"blog"}`, "bun.lock": "{}", "src/berth/events.ts": "export const queue = () => {}"} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func tanstack() berthjson.WorkerApp {
	return berthjson.WorkerApp{Framework: berthjson.FrameworkTanStackStart, Build: []string{"bun", "run", "build"}, Entry: "dist/server/server.js", Assets: "dist/client", Events: "src/berth/events.ts"}
}

func TestWriteApp(t *testing.T) {
	dir := appRepo(t)
	dfDir, err := WriteApp(dir, App{Config: tanstack(), Database: "libsql", SecretKeys: []string{"VITE_PUBLIC_KEY", "SENTRY_AUTH_TOKEN"}})
	if err != nil {
		t.Fatal(err)
	}
	if dfDir != filepath.Join(dir, AppDir) {
		t.Fatalf("dockerfile dir %s", dfDir)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, AppDir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	df := read("Dockerfile")
	for _, want := range []string{
		"FROM " + BunImage + "\n",
		"COPY --chown=bun:bun package.json bun.lock ./\n",
		`RUN --mount=type=cache,target=/home/bun/.bun/install/cache,uid=1000,gid=1000 --mount=type=secret,id=SENTRY_AUTH_TOKEN,env=SENTRY_AUTH_TOKEN --mount=type=secret,id=VITE_PUBLIC_KEY,env=VITE_PUBLIC_KEY ["bun", "install", "--frozen-lockfile"]`,
		// sorted, as secret mounts, never build args; HMAC cache-busting ARG only
		"ARG BERTH_INSTALL_HASH\n",
		"ARG BERTH_SECRETS_HASH\n",
		`RUN --mount=type=secret,id=SENTRY_AUTH_TOKEN,env=SENTRY_AUTH_TOKEN --mount=type=secret,id=VITE_PUBLIC_KEY,env=VITE_PUBLIC_KEY ["bun", "run", "build"]`,
		`RUN ["test", "-f", "dist/server/server.js"]`,
		`RUN ["test", "-f", "src/berth/events.ts"]`,
		`RUN ["test", "-d", "dist/client"]`,
		"USER bun\n",
		"COPY --chown=bun:bun . .\n",
		"ENV NODE_ENV=production PORT=3000 BERTH_WORKER_DATABASE=libsql\n",
		`CMD ["bun", "run", "--no-install", ".berth/runner.ts"]`,
	} {
		if !strings.Contains(df, want) {
			t.Errorf("Dockerfile lacks %q:\n%s", want, df)
		}
	}
	for _, line := range strings.Split(df, "\n") {
		if strings.HasPrefix(line, "ARG ") && line != "ARG BERTH_SECRETS_HASH" && line != "ARG BERTH_INSTALL_HASH" {
			t.Errorf("Dockerfile must never expose secret keys as ARG (got %q):\n%s", line, df)
		}
	}
	copyManifestIdx := strings.Index(df, "COPY --chown=bun:bun package.json bun.lock ./\n")
	argIdx := strings.Index(df, "ARG BERTH_INSTALL_HASH\n")
	installIdx := strings.Index(df, `["bun", "install", "--frozen-lockfile"]`)
	copyAllIdx := strings.Index(df, "COPY --chown=bun:bun . .\n")
	if copyManifestIdx < 0 || argIdx < copyManifestIdx || installIdx < argIdx || copyAllIdx < installIdx {
		t.Errorf("expected COPY manifests -> ARG BERTH_INSTALL_HASH -> RUN install -> COPY . .:\n%s", df)
	}
	if strings.Contains(df, "BERTH_SQLITE_PATH") {
		t.Errorf("Dockerfile:\n%s", df)
	}
	m := read("manifest.ts")
	for _, want := range []string{`import * as server from "../dist/server/server.js";`, `import * as events from "../src/berth/events.ts";`, "const lifecycle = {};", "fetch: (request: Request) => fetchServer(request)", `export const assets: string | null = "/app/dist/client";`} {
		if !strings.Contains(m, want) {
			t.Errorf("manifest lacks %q:\n%s", want, m)
		}
	}
	runner := read("runner.ts")
	if strings.Contains(runner, "'@evumi/berth") || !strings.Contains(runner, "from './sdk/src/index.ts'") {
		t.Errorf("runner must use the platform SDK copy:\n%s", runner)
	}
	if strings.Contains(read("app.ts"), "'@evumi/berth") {
		t.Error("app.ts imports the app's SDK")
	}
	if _, err := os.Stat(filepath.Join(dir, AppDir, "sdk/src/index.ts")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, AppDir, "router.test.ts")); !os.IsNotExist(err) {
		t.Error("tests copied into the image")
	}
	if !strings.Contains(read("Dockerfile.dockerignore"), "!.berth/**\n.git\n") {
		t.Error("dockerignore")
	}

	// Local SQLite is gone: Workers keep no local data.
	other := appRepo(t)
	if _, err := WriteApp(other, App{Config: tanstack(), Database: "sqlite"}); err == nil {
		t.Error("a sqlite app was written")
	}
}

func TestWriteAppRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(dir string, a *App)
	}{
		"overlay exists":  {func(dir string, a *App) { _ = os.Mkdir(filepath.Join(dir, AppDir), 0o700) }},
		"ignore symlink":  {func(dir string, a *App) { _ = os.Symlink("package.json", filepath.Join(dir, ".dockerignore")) }},
		"overlay symlink": {func(dir string, a *App) { _ = os.Symlink("/tmp", filepath.Join(dir, AppDir)) }},
		"no lockfile":     {func(dir string, a *App) { _ = os.Remove(filepath.Join(dir, "bun.lock")) }},
		"no package":      {func(dir string, a *App) { _ = os.Remove(filepath.Join(dir, "package.json")) }},
		"no entry":        {func(dir string, a *App) { a.Config.Entry = "" }},
		"escaping entry":  {func(dir string, a *App) { a.Config.Entry = "../x.js" }},
		"database":        {func(dir string, a *App) { a.Database = "postgres" }},
		"secret key":      {func(dir string, a *App) { a.SecretKeys = []string{"A,env=B"} }},
		"empty build":     {func(dir string, a *App) { a.Config.Build = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			dir := appRepo(t)
			a := App{Config: tanstack(), Database: "libsql"}
			tc.mutate(dir, &a)
			if _, err := WriteApp(dir, a); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestAppContextBoundary(t *testing.T) {
	dir := appRepo(t)
	if err := os.WriteFile(filepath.Join(dir, ".dockerignore"), []byte("private/\n**\n!src/**\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteApp(dir, App{Config: tanstack(), Database: "libsql"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, AppDir, "Dockerfile.dockerignore"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), "private/\n**\n!src/**\n") {
		t.Fatal("repository exclusions lost")
	}
	for _, p := range []string{AppDir, AppDir + "/sdk", AppDir + "/runner.ts"} {
		st, err := os.Stat(filepath.Join(dir, p))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm()&0077 != 0 {
			t.Fatalf("overlay readable outside owner: %s %v", p, st.Mode())
		}
	}
}

func TestAppIgnorePatterns(t *testing.T) {
	dir := appRepo(t)
	if err := os.WriteFile(filepath.Join(dir, ".dockerignore"), []byte("private/\n.berth/\n!**\nprivate/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteApp(dir, App{Config: tanstack(), Database: "libsql"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, AppDir, "Dockerfile.dockerignore"))
	if err != nil {
		t.Fatal(err)
	}
	patterns, err := ignorefile.ReadAll(strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	matcher, err := patternmatcher.New(patterns)
	if err != nil {
		t.Fatal(err)
	}
	for p, excluded := range map[string]bool{
		".berth/runner.ts": false, ".berth/sdk/src/index.ts": false,
		"private/token": true, ".git/config": true, "sub/.git/config": true,
		"node_modules/a/index.js": true, "sub/node_modules/a/index.js": true,
		".env": true, "sub/.env.production": true, "src/index.ts": false,
	} {
		got, err := matcher.MatchesOrParentMatches(p)
		if err != nil || got != excluded {
			t.Errorf("%s excluded=%v want=%v err=%v", p, got, excluded, err)
		}
	}
}

func TestWriteAppFallsBackToCopyAllForRepoConfigAndPatches(t *testing.T) {
	cases := []struct {
		name  string
		setup func(dir string)
	}{
		{name: ".npmrc", setup: func(dir string) { _ = os.WriteFile(filepath.Join(dir, ".npmrc"), []byte("registry=https://npm.example.com\n"), 0o600) }},
		{name: "bunfig.toml", setup: func(dir string) { _ = os.WriteFile(filepath.Join(dir, "bunfig.toml"), []byte("[install]\n"), 0o600) }},
		{name: "pnpm-workspace.yaml", setup: func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, "pnpm-workspace.yaml"), []byte("packages:\n  - packages/*\n"), 0o600)
		}},
		{name: "patches dir", setup: func(dir string) { _ = os.Mkdir(filepath.Join(dir, "patches"), 0o700) }},
		{name: "pnpm.patchedDependencies", setup: func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"blog","pnpm":{"patchedDependencies":{"a@1.0.0":"patches/a.patch"}}}`), 0o600)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := appRepo(t)
			tc.setup(dir)
			if _, err := WriteApp(dir, App{Config: tanstack(), Database: "libsql", SecretKeys: []string{"NPM_TOKEN"}}); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(filepath.Join(dir, AppDir, "Dockerfile"))
			if err != nil {
				t.Fatal(err)
			}
			df := string(b)
			if strings.Contains(df, "COPY --chown=bun:bun package.json") {
				t.Fatalf("expected fallback to COPY --chown=bun:bun . .:\n%s", df)
			}
			copyAllIdx := strings.Index(df, "COPY --chown=bun:bun . .\n")
			argIdx := strings.Index(df, "ARG BERTH_INSTALL_HASH\n")
			installIdx := strings.Index(df, `["bun", "install", "--frozen-lockfile"]`)
			if copyAllIdx < 0 || argIdx < copyAllIdx || installIdx < argIdx {
				t.Fatalf("expected COPY . . -> ARG BERTH_INSTALL_HASH -> RUN install:\n%s", df)
			}
		})
	}
}
