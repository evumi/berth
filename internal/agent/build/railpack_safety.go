package build

import (
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/railwayapp/railpack/core"
	"github.com/railwayapp/railpack/core/app"
	"github.com/railwayapp/railpack/core/logger"
	"github.com/railwayapp/railpack/core/providers/node"

	"github.com/evumi/berth/internal/gitsrc"
)

// These names resolve to the pinned mise's built-in language tools. Arbitrary package
// names (including registry short names) can select executable asdf/vfox plugins during
// `mise latest`, before BuildKit starts. Re-audit this list when updating mise/Railpack.
var plannerTools = map[string]bool{
	"bun": true, "deno": true, "dotnet": true, "elixir": true, "erlang": true,
	"go": true, "java": true, "node": true, "python": true, "ruby": true,
	"rust": true, "zig": true, "pnpm": true, "yarn": true,
}

var plannerVersion = regexp.MustCompile(`^[A-Za-z0-9*^~<>=][A-Za-z0-9._+*^~<>=| -]*$`)

func safePlannerVersion(version string) bool {
	version = strings.TrimSpace(version)
	if after, ok := strings.CutPrefix(version, "lts/"); ok {
		version = after
	}
	return len(version) > 0 && len(version) <= 128 && plannerVersion.MatchString(version)
}

func safePackageManagerVersion(value string) bool {
	version, integrity, hasIntegrity := strings.Cut(value, "+")
	if !hasIntegrity {
		return safePlannerVersion(value)
	}
	if !safePlannerVersion(version) {
		return false
	}
	algorithm, digest, hasDigest := strings.Cut(integrity, ".")
	length := map[string]int{"sha224": 56, "sha256": 64, "sha384": 96, "sha512": 128}[algorithm]
	if length == 0 {
		return safePlannerVersion(value)
	} // ordinary semver build metadata
	_, err := hex.DecodeString(digest)
	return hasDigest && len(digest) == length && err == nil
}

func plannerSafetyError() error {
	// Never include tenant package names, versions, config contents or paths in errors.
	return errors.New("railpack: host planning allows only built-in language tools and plain version constraints; use a Dockerfile for custom tool backends, plugins, or executable version configuration")
}

// mise v2026.10.14 defaults MISE_PLUGINS_DIR to MISE_DATA_DIR/plugins. A previously
// installed plugin can override a built-in short name even with MISE_NO_CONFIG=1.
// Do not execute or automatically delete it; an administrator must inspect the cache.
func checkPlannerMiseCache(installDir string) error {
	unsafe := errors.New("railpack: mise plugin cache is present or cannot be verified; an administrator must inspect the plugins directory under /tmp/railpack/mise/data before planning can resume (nothing was deleted)")
	dataDir := filepath.Join(installDir, "data")
	for _, dir := range []string{dataDir, filepath.Join(dataDir, "plugins")} {
		stat, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || !stat.IsDir() || stat.Mode()&os.ModeSymlink != 0 {
			return unsafe
		}
	}
	entries, err := os.ReadDir(filepath.Join(dataDir, "plugins"))
	if err != nil || len(entries) != 0 {
		return unsafe
	}
	return nil
}

func checkPlannerPackages(packages map[string]string) error {
	for name, version := range packages {
		if !plannerTools[name] || !safePlannerVersion(version) {
			return plannerSafetyError()
		}
	}
	return nil
}

// checkRailpackPlanningSafety runs before any mise command, including in the worker.
// The upstream config reader preserves JSONC/merge semantics without executing tools.
// MISE_SAFE protects `mise list`'s repository reads; it is NOT inherited by upstream's
// `latest`/`ls-remote`, whose explicit env also disables all config files. Therefore this
// allowlist, rather than a worker env variable, protects host version resolution.
func checkRailpackPlanningSafety(dir string, env map[string]string) error {
	for pkg := range strings.FieldsSeq(env["RAILPACK_PACKAGES"]) {
		name, version, hasVersion := strings.Cut(pkg, "@")
		if !plannerTools[name] || (hasVersion && !safePlannerVersion(version)) {
			return plannerSafetyError()
		}
	}
	for name, value := range env {
		if strings.HasPrefix(name, "RAILPACK_") && strings.HasSuffix(name, "_VERSION") && value != "" && !safePlannerVersion(value) {
			return plannerSafetyError()
		}
	}
	a, err := app.NewApp(dir)
	if err != nil {
		return errors.New("railpack: cannot inspect source directory")
	}
	e := app.NewEnvironment(&env)
	if err := checkPlannerPackages(core.GenerateConfigFromEnvironment(e).Packages); err != nil {
		return err
	}
	configName := strings.TrimSpace(env["RAILPACK_CONFIG_FILE"])
	if configName == "" {
		configName = "railpack.json"
	}
	if _, err := plannerSourceFile(dir, configName); err != nil {
		return err
	}
	cfg, err := core.GenerateConfigFromFile(a, e, &core.GenerateBuildPlanOptions{}, logger.NewLogger())
	if err != nil {
		return errors.New("railpack: cannot safely read the build configuration")
	}
	if err := checkPlannerPackages(cfg.Packages); err != nil {
		return err
	}
	// Node's package metadata and idiomatic version files are also passed to mise as
	// argv values. Refuse inline backend options/templates, not normal semver ranges.
	for _, manifest := range node.PackageManifestFiles {
		b, err := plannerSourceFile(dir, manifest)
		if err != nil {
			return err
		}
		if b == nil {
			continue
		}
		var pkg struct {
			Engines        map[string]string `json:"engines"`
			PackageManager string            `json:"packageManager"`
		}
		if err := a.ReadJSON(manifest, &pkg); err != nil {
			return plannerSafetyError()
		} else {
			for tool, version := range pkg.Engines {
				if plannerTools[tool] && !safePlannerVersion(version) {
					return plannerSafetyError()
				}
			}
			if pkg.PackageManager != "" {
				tool, version, ok := strings.Cut(pkg.PackageManager, "@")
				if !ok || (tool != "npm" && tool != "pnpm" && tool != "yarn" && tool != "bun") || !safePackageManagerVersion(version) {
					return plannerSafetyError()
				}
			}
		}
		break // match the provider's package.json > package.json5 precedence
	}
	for _, name := range []string{".node-version", ".nvmrc", ".bun-version", ".python-version", ".ruby-version", ".go-version", ".java-version", ".erlang-version", ".elixir-version", ".deno-version", ".dotnet-version", ".yarn-version", ".pnpm-version"} {
		b, err := plannerSourceFile(dir, name)
		if err != nil {
			return err
		}
		for _, version := range idiomaticVersionLines(string(b)) {
			if !safePlannerVersion(version) {
				return plannerSafetyError()
			}
		}
	}
	if b, err := plannerSourceFile(dir, ".tool-versions"); err != nil {
		return err
	} else {
		for _, line := range idiomaticVersionLines(string(b)) {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			if len(fields) < 2 || !plannerTools[fields[0]] {
				return plannerSafetyError()
			}
			for _, version := range fields[1:] {
				if !safePlannerVersion(version) {
					return plannerSafetyError()
				}
			}
		}
	}
	// These are mise's app-local configuration locations in pinned Railpack v0.43.0.
	for _, pattern := range []string{"mise.toml", ".mise.toml", "mise/config.toml", ".mise/config.toml", ".config/mise.toml", ".config/mise/config.toml", ".config/mise/mise.toml", ".config/mise/mise.local.toml", "mise.*.toml", ".mise.*.toml", ".config/mise.*.toml", "mise/config.*.toml", ".mise/config.*.toml", ".config/mise/config.*.toml", "mise/conf.d/*.toml", ".mise/conf.d/*.toml", ".config/mise/conf.d/*.toml"} {
		matches, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, match := range matches {
			rel, _ := filepath.Rel(dir, match)
			b, err := plannerSourceFile(dir, rel)
			if err != nil {
				return err
			}
			rawText := string(b)
			// Refuse Tera template syntax anywhere in mise config before host planning runs.
			if strings.Contains(rawText, "{{") || strings.Contains(rawText, "{%") {
				return plannerSafetyError()
			}
			var config map[string]any
			if _, err := toml.Decode(rawText, &config); err != nil {
				return plannerSafetyError()
			}
			// Strict top-level allowlist: only declarative [tools] entries are permitted on the host;
			// [env], [hooks], [tasks], [settings], [vars], [plugins], [alias], [tool_alias], etc.
			// can carry executable directives or override mise behavior.
			for key := range config {
				if key != "tools" {
					return plannerSafetyError()
				}
			}
			if rawTools, exists := config["tools"]; exists {
				tools, ok := rawTools.(map[string]any)
				if !ok {
					return plannerSafetyError()
				}
				for tool, raw := range tools {
					if !plannerTools[tool] {
						return plannerSafetyError()
					}
					// A plain {version="..."} table is declarative too. Additional options
					// can change a backend, execute hooks, or pass environment to plugins.
					if table, ok := raw.(map[string]any); ok && len(table) == 1 {
						raw = table["version"]
					}
					version, ok := raw.(string)
					if !ok || !safePlannerVersion(version) {
						return plannerSafetyError()
					}
				}
			}
		}
	}
	return nil
}

// mise's idiomatic parser accepts a BOM and comments, including on .nvmrc version lines.
func idiomaticVersionLines(contents string) []string {
	var out []string
	for line := range strings.SplitSeq(strings.TrimPrefix(contents, "\ufeff"), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}
		for i, char := range line {
			if char == '#' && i > 0 {
				previous, _ := utf8.DecodeLastRuneInString(line[:i])
				if unicode.IsSpace(previous) {
					line = line[:i]
					break
				}
			}
		}
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func plannerSourceFile(dir, name string) ([]byte, error) {
	clean, err := gitsrc.CleanRelPath(name)
	if err != nil {
		return nil, plannerSafetyError()
	}
	if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(clean))); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, plannerSafetyError()
	}
	path, err := gitsrc.JoinWithin(dir, name)
	if err != nil {
		return nil, plannerSafetyError()
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, plannerSafetyError()
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() > maxManifestSize {
		return nil, plannerSafetyError()
	}
	b, err := io.ReadAll(io.LimitReader(f, maxManifestSize+1))
	if err != nil || len(b) > maxManifestSize {
		return nil, plannerSafetyError()
	}
	return b, nil
}
