package workerbundle

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/berthjson"
	berthsdk "github.com/evumi/berth/sdk/js-berth"
)

// AppDir is the platform overlay inside a Git Worker's build directory.
const AppDir = ".berth"

// App is a full-stack Worker: a repository built with its own lockfile and build command,
// served by the same runner as editor Workers.
type App struct {
	Config   berthjson.WorkerApp
	Database string // none | libsql
	// SecretKeys are the build secrets' ids, exposed to the build command as environment
	// variables through BuildKit secret mounts (never build args or image layers).
	SecretKeys []string
	// Editable marks an app whose files live in the panel. Its users cannot regenerate bun.lock
	// after editing package.json, so the first build of a revision installs without
	// --frozen-lockfile; Lockfile, the lock that build produced, pins every later rebuild.
	Editable bool
	Lockfile string
}

var secretKeyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// WriteApp overlays the runner, the platform SDK and a Dockerfile onto the checkout at dir and
// returns the directory holding the Dockerfile. Nothing in the repository is overwritten: a
// repository that already has the overlay directory is refused. Repository code runs only
// inside BuildKit, as for any Git build.
func WriteApp(dir string, a App) (string, error) {
	c := a.Config
	if c.Entry == "" || !berthjson.ValidAppPath(c.Entry) || len(c.Build) == 0 {
		return "", errors.New("worker: berth.json needs a \"worker\" section with an entry module")
	}
	for _, p := range []string{c.Assets, c.Events, c.Interceptor} {
		if p != "" && !berthjson.ValidAppPath(p) {
			return "", errors.New("worker: invalid path in berth.json's worker section")
		}
	}
	if !ValidDatabase(a.Database) {
		return "", errDatabase
	}
	if _, err := os.Lstat(filepath.Join(dir, AppDir)); err == nil {
		return "", fmt.Errorf("worker: the repository must not contain %s/; Berth adds its runner there", AppDir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("worker: %w", err)
	}
	if !regularFile(filepath.Join(dir, "package.json")) {
		return "", errors.New("worker: package.json is missing from the build directory")
	}
	frozen := true
	switch {
	case a.Editable && a.Lockfile != "":
		if len(a.Lockfile) > MaxLockBytes {
			return "", errors.New("worker: the recorded bun.lock is too large")
		}
		if err := os.WriteFile(filepath.Join(dir, "bun.lock"), []byte(a.Lockfile), 0600); err != nil {
			return "", fmt.Errorf("worker: %w", err)
		}
	case a.Editable:
		frozen = false
	// A pinned lockfile makes rebuilds and promotions reproducible, as for editor Workers.
	case !regularFile(filepath.Join(dir, "bun.lock")) && !regularFile(filepath.Join(dir, "bun.lockb")):
		return "", errors.New("worker: commit bun.lock; Git Workers install with --frozen-lockfile")
	}
	keys := append([]string(nil), a.SecretKeys...)
	sort.Strings(keys)
	for _, k := range keys {
		if !secretKeyRE.MatchString(k) {
			return "", errors.New("worker: build variable names must be environment variable names")
		}
	}

	// Preserve the repository's context boundary; reject symlinks before reading host files.
	ignore := ""
	ignorePath := filepath.Join(dir, ".dockerignore")
	if st, err := os.Lstat(ignorePath); err == nil {
		if !st.Mode().IsRegular() || st.Size() > 1<<20 {
			return "", errors.New("worker: .dockerignore must be a regular file of at most 1 MiB")
		}
		b, err := os.ReadFile(ignorePath)
		if err != nil {
			return "", fmt.Errorf("worker: read .dockerignore: %w", err)
		}
		ignore = string(b)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("worker: read .dockerignore: %w", err)
	}
	// Last-match rules keep the platform overlay and exclude credentials and host installs,
	// even when the repository uses a broad negation such as !**.
	ignore += "\n!.berth\n!.berth/**\n.git\n**/.git\nnode_modules\n**/node_modules\n.env\n.env.*\n**/.env\n**/.env.*\n"

	write := func(name, content string) error {
		p := filepath.Join(dir, AppDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			return err
		}
		return os.WriteFile(p, []byte(content), 0600)
	}
	// The runner uses the platform's SDK copy, not whatever version the app depends on.
	sdkImports := strings.NewReplacer("from '@evumi/berth/worker'", "from './sdk/src/worker.ts'", "from '@evumi/berth'", "from './sdk/src/index.ts'")
	err := fs.WalkDir(runtimeFiles, "runtime", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(name, ".test.ts") {
			return err
		}
		b, err := runtimeFiles.ReadFile(name)
		if err != nil {
			return err
		}
		return write(path.Base(name), sdkImports.Replace(string(b)))
	})
	if err != nil {
		return "", fmt.Errorf("worker: %w", err)
	}
	for name, content := range berthsdk.SourceFiles() {
		if err := write("sdk/"+name, content); err != nil {
			return "", fmt.Errorf("worker: %w", err)
		}
	}

	module := func(p string) string { return quoted("../" + p) }
	var m strings.Builder
	if c.Framework == berthjson.FrameworkTanStackStart {
		// Start's second fetch argument is RequestOptions, not Cloudflare's env object.
		// Its server code reads environment variables directly from process.env.
		fmt.Fprintf(&m, "import * as server from %s;\n", module(c.Entry))
		m.WriteString("import { resolveAppFetch } from './app';\nconst fetchServer = resolveAppFetch(server) as (request: Request) => Response | Promise<Response>;\nconst app = { fetch: (request: Request) => fetchServer(request) };\n")
	} else {
		fmt.Fprintf(&m, "import * as app from %s;\n", module(c.Entry))
	}
	if c.Events != "" {
		fmt.Fprintf(&m, "import * as events from %s;\n", module(c.Events))
	} else {
		m.WriteString("const events = {};\n")
	}
	if c.Interceptor != "" {
		fmt.Fprintf(&m, "import * as lifecycle from %s;\n", module(c.Interceptor))
	} else {
		m.WriteString("const lifecycle = {};\n")
	}
	assets := "null"
	if c.Assets != "" {
		assets = quoted("/app/" + c.Assets)
	}
	fmt.Fprintf(&m, "export { app, events, lifecycle };\nexport const assets: string | null = %s;\nexport const entries = [] as const;\n", assets)
	if err := write("manifest.ts", m.String()); err != nil {
		return "", fmt.Errorf("worker: %w", err)
	}

	// Keep the installed dependency graph and source paths: framework SSR output can import
	// external packages, and event/interceptor modules can import arbitrary repository files.
	// Copying only dist (or pruning dev dependencies) would break those valid imports.
	var df strings.Builder
	df.WriteString("FROM " + BunImage + "\nWORKDIR /app\n")
	df.WriteString("RUN [\"chown\", \"bun:bun\", \"/app\"]\n")
	// Install scripts and private registries need the same build secrets as the build step.
	var mounts strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&mounts, " --mount=type=secret,id=%s,env=%s", k, k)
	}
	const bunCacheMount = " --mount=type=cache,target=/home/bun/.bun/install/cache,uid=1000,gid=1000"
	install := []string{"bun", "install"}
	if frozen {
		install = append(install, "--frozen-lockfile")
	}
	if !hasRepoInstallFiles(dir) && simpleAppPackageJSON(filepath.Join(dir, "package.json")) {
		manifests := []string{"package.json"}
		if regularFile(filepath.Join(dir, "bun.lock")) {
			manifests = append(manifests, "bun.lock")
		}
		if regularFile(filepath.Join(dir, "bun.lockb")) {
			manifests = append(manifests, "bun.lockb")
		}
		df.WriteString("USER bun\n")
		df.WriteString("COPY --chown=bun:bun " + strings.Join(manifests, " ") + " ./\n")
		if len(keys) > 0 {
			// HMAC digests passed via build-args (never raw secrets) run a step again when a secret
			// changed; the install step's leaves out what differs in every deployment.
			df.WriteString("ARG BERTH_INSTALL_HASH\n")
		}
		df.WriteString("RUN" + bunCacheMount + mounts.String() + " " + argv(install) + "\n")
		df.WriteString("COPY --chown=bun:bun . .\n")
	} else {
		df.WriteString("COPY --chown=bun:bun . .\nUSER bun\n")
		if len(keys) > 0 {
			df.WriteString("ARG BERTH_INSTALL_HASH\n")
		}
		df.WriteString("RUN" + bunCacheMount + mounts.String() + " " + argv(install) + "\n")
	}
	if len(keys) > 0 {
		df.WriteString("ARG BERTH_SECRETS_HASH\n")
	}
	df.WriteString("RUN" + mounts.String() + " " + argv(c.Build) + "\n")
	// Fail the build, not the first start, when the build did not produce the entry module,
	// optional events/interceptor modules, or assets directory. Combine all checks into one
	// argv-only RUN layer to avoid extra snapshot commits in BuildKit.
	checks := []string{"test", "-f", c.Entry}
	for _, p := range []string{c.Events, c.Interceptor} {
		if p != "" {
			checks = append(checks, "-a", "-f", p)
		}
	}
	if c.Assets != "" {
		checks = append(checks, "-a", "-d", c.Assets)
	}
	df.WriteString("RUN " + argv(checks) + "\n")
	df.WriteString("ENV NODE_ENV=production PORT=3000 BERTH_WORKER_DATABASE=" + a.Database + "\nEXPOSE 3000\nCMD [\"bun\", \"run\", \"--no-install\", \"" + AppDir + "/main.ts\"]\n")
	if err := write("Dockerfile", df.String()); err != nil {
		return "", fmt.Errorf("worker: %w", err)
	}
	// BuildKit prefers <Dockerfile>.dockerignore next to the Dockerfile, so a repository
	// .dockerignore cannot drop the overlay from the context.
	if err := write("Dockerfile.dockerignore", ignore); err != nil {
		return "", fmt.Errorf("worker: %w", err)
	}
	return filepath.Join(dir, AppDir), nil
}

func argv(a []string) string {
	parts := make([]string, len(a))
	for i, s := range a {
		parts[i] = quoted(s)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func regularFile(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode().IsRegular()
}

// hasRepoInstallFiles reports whether dir contains package-manager config, workspace, or patch
// files that must be present before running dependency install.
func hasRepoInstallFiles(dir string) bool {
	for _, name := range []string{
		".npmrc",
		"bunfig.toml",
		".yarnrc",
		".yarnrc.yml",
		".yarn",
		"pnpm-workspace.yaml",
		".pnpmfile.cjs",
		"patches",
	} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

// simpleAppPackageJSON reports whether package.json can safely run bun install from manifests
// alone before COPY . . (no workspaces, patches, lifecycle scripts, or local path dependencies).
func simpleAppPackageJSON(p string) bool {
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 1<<20 {
		return false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	var pkg struct {
		Workspaces          any            `json:"workspaces"`
		PatchedDependencies map[string]any `json:"patchedDependencies"`
		Pnpm                struct {
			PatchedDependencies map[string]any `json:"patchedDependencies"`
		} `json:"pnpm"`
		Scripts              map[string]string `json:"scripts"`
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
		PeerDependencies     map[string]string `json:"peerDependencies"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		return false
	}
	if pkg.Workspaces != nil || len(pkg.PatchedDependencies) > 0 || len(pkg.Pnpm.PatchedDependencies) > 0 {
		return false
	}
	for _, hook := range []string{"preinstall", "install", "postinstall", "prepare"} {
		if pkg.Scripts[hook] != "" {
			return false
		}
	}
	for _, deps := range []map[string]string{pkg.Dependencies, pkg.DevDependencies, pkg.OptionalDependencies, pkg.PeerDependencies} {
		for _, spec := range deps {
			for _, prefix := range []string{"file:", "link:", "workspace:", "portal:", "./", "../"} {
				if strings.HasPrefix(spec, prefix) {
					return false
				}
			}
		}
	}
	return true
}
