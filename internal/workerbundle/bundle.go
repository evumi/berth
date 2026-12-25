// Package workerbundle constructs a Worker build context without executing tenant code.
package workerbundle

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	berthsdk "github.com/evumi/berth/sdk/js-berth"
)

const (
	MaxFiles       = 128
	MaxFileBytes   = 256 << 10
	MaxSourceBytes = 1 << 20
	MaxLockBytes   = 1 << 20
	// Pin the runtime as well as the package lock: rebuilding must not silently upgrade Bun.
	BunVersion = "1.5.0"
	BunImage   = "oven/bun:" + BunVersion + "-slim@sha256:87bb0c95059d336a4f0eeb75385e4035a6027e7323ac0d91587c2fa83e44123d"
	EventPath  = "/__berth/events"
)

//go:embed runtime/*.ts
var runtimeFiles embed.FS

type Source struct {
	Files        map[string]string
	Dependencies map[string]string
	Revision     string
	Database     string
	Lockfile     string
}

type Route struct {
	Path string `json:"path"`
	File string `json:"file"`
	// Rest names the catch-all parameter of a functions/.../[...name] route, whose Path ends in /*.
	Rest string `json:"rest,omitempty"`
}

var segmentRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
var paramRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var packageRE = regexp.MustCompile(`^(?:@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`)
var versionRE = regexp.MustCompile(`^[A-Za-z0-9^~<>=*|.+ -]+$`)

// ValidDatabase reports whether d is a Worker database mode. Workers keep no local data: they
// run without a database or on libSQL (D2), so any number of replicas may serve them.
func ValidDatabase(d string) bool { return d == "none" || d == "libsql" }

var errDatabase = errors.New("worker: database must be none or libsql")

// Validate is shared by the panel and agent. It does not inspect or evaluate JavaScript.
func Validate(s Source) ([]Route, error) {
	if len(s.Files) == 0 || len(s.Files) > MaxFiles {
		return nil, errors.New("worker: must contain between 1 and 128 files")
	}
	if s.Database != "" && !ValidDatabase(s.Database) {
		return nil, errDatabase
	}
	if len(s.Revision) > 128 || strings.ContainsAny(s.Revision, "\r\n\x00") {
		return nil, errors.New("worker: invalid revision")
	}
	if len(s.Lockfile) > MaxLockBytes || !utf8.ValidString(s.Lockfile) || strings.ContainsRune(s.Lockfile, 0) {
		return nil, errors.New("worker: invalid or oversized bun.lock")
	}
	if len(s.Dependencies) > 64 {
		return nil, errors.New("worker: at most 64 dependencies are allowed")
	}
	for name, version := range s.Dependencies {
		if name == "@evumi/berth" {
			return nil, errors.New("worker: @evumi/berth is provided by the platform")
		}
		if len(name) > 214 || !packageRE.MatchString(name) || len(version) > 128 || strings.TrimSpace(version) != version || version == "" || !versionRE.MatchString(version) {
			return nil, errors.New("worker: dependencies must use npm package names and registry versions")
		}
	}
	var routes []Route
	total := 0
	files, paths := map[string]bool{}, map[string]string{}
	for name, content := range s.Files {
		if len(name) > 240 || !utf8.ValidString(content) || strings.ContainsRune(content, 0) || len(content) > MaxFileBytes {
			return nil, errors.New("worker: invalid file or file exceeds 256 KiB")
		}
		total += len(name) + len(content)
		if total > MaxSourceBytes {
			return nil, errors.New("worker: source exceeds 1 MiB")
		}
		if name == "" || path.Clean(name) != name || strings.ContainsAny(name, "\\\x00") || strings.HasPrefix(name, "/") {
			return nil, errors.New("worker: invalid file path")
		}
		lower := strings.ToLower(name)
		if files[lower] {
			return nil, errors.New("worker: file paths must not differ only by case")
		}
		files[lower] = true
		parts := strings.Split(name, "/")
		ext := path.Ext(name)
		isRootModule := name == "events.ts" || name == "events.js" || name == "__interceptor__.ts"
		if !isRootModule && (len(parts) < 2 || (parts[0] != "functions" && parts[0] != "lib")) {
			return nil, errors.New("worker: files must be under functions/ or lib/, or be events.ts or __interceptor__.ts")
		}
		if ext != ".ts" && ext != ".js" && !(parts[0] == "lib" && ext == ".json") {
			return nil, errors.New("worker: only .ts/.js files and lib/*.json are supported")
		}
		parts[len(parts)-1] = strings.TrimSuffix(parts[len(parts)-1], ext)
		var routeParts []string
		rest := ""
		parameters := map[string]bool{}
		for i, part := range parts {
			if i == 0 && !isRootModule {
				continue
			}
			if parts[0] == "functions" && strings.HasPrefix(part, "[...") && strings.HasSuffix(part, "]") {
				// A catch-all takes the remaining path, so it can only be the file name itself.
				param := part[4 : len(part)-1]
				if i != len(parts)-1 {
					return nil, errors.New("worker: a [...name] catch-all must be the last path segment")
				}
				if !paramRE.MatchString(param) || parameters[param] {
					return nil, errors.New("worker: invalid or duplicate route parameter")
				}
				parameters[param] = true
				rest = param
				routeParts = append(routeParts, "*")
			} else if parts[0] == "functions" && strings.HasPrefix(part, "[") && strings.HasSuffix(part, "]") {
				param := part[1 : len(part)-1]
				if !paramRE.MatchString(param) || parameters[param] {
					return nil, errors.New("worker: invalid or duplicate route parameter")
				}
				parameters[param] = true
				routeParts = append(routeParts, ":"+param)
			} else {
				if !segmentRE.MatchString(part) {
					return nil, errors.New("worker: unsupported file path segment")
				}
				routeParts = append(routeParts, part)
			}
		}
		if parts[0] != "functions" {
			continue
		}
		if routeParts[len(routeParts)-1] == "index" {
			routeParts = routeParts[:len(routeParts)-1]
		}
		routePath := "/" + strings.Join(routeParts, "/")
		if routePath == "/__berth" || strings.HasPrefix(routePath, "/__berth/") {
			return nil, errors.New("worker: /__berth is reserved for signed platform events")
		}
		shape := make([]string, len(routeParts))
		for i, p := range routeParts {
			if strings.HasPrefix(p, ":") {
				shape[i] = ":"
			} else {
				shape[i] = p
			}
		}
		key := strings.Join(shape, "/")
		if previous, ok := paths[key]; ok {
			return nil, fmt.Errorf("worker: route collision between %s and %s", previous, name)
		}
		paths[key] = name
		routes = append(routes, Route{Path: routePath, File: name, Rest: rest})
	}
	if _, ts := s.Files["events.ts"]; ts {
		if _, js := s.Files["events.js"]; js {
			return nil, errors.New("worker: only one events module is allowed")
		}
	}
	if len(routes) == 0 {
		return nil, errors.New("worker: at least one function is required")
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].Path < routes[j].Path })
	return routes, nil
}

// Write creates a private context in parent. The caller owns removal, including on build failure.
func Write(parent string, s Source) (string, error) {
	routes, err := Validate(s)
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(parent, "berth-worker-")
	if err != nil {
		return "", fmt.Errorf("worker: context: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	write := func(name, content string) error {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			return err
		}
		return os.WriteFile(p, []byte(content), 0600)
	}
	for name, content := range s.Files {
		if err := write(name, content); err != nil {
			return "", err
		}
	}
	err = fs.WalkDir(runtimeFiles, "runtime", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || strings.HasSuffix(name, ".test.ts") {
			return nil
		}
		b, err := runtimeFiles.ReadFile(name)
		if err != nil {
			return err
		}
		return write(".berth/"+path.Base(name), string(b))
	})
	if err != nil {
		return "", err
	}
	for name, content := range berthsdk.SourceFiles() {
		if err := write("vendor/berth-sdk/"+name, content); err != nil {
			return "", err
		}
	}
	sdkPackage := map[string]any{"name": "@evumi/berth", "version": "0.0.7", "type": "module", "exports": map[string]string{".": "./src/index.ts", "./documents": "./src/documents.ts", "./documents/bun": "./src/documents/bun.ts", "./documents/libsql": "./src/documents/libsql.ts", "./worker": "./src/worker.ts"}}
	b, _ := json.Marshal(sdkPackage)
	if err := write("vendor/berth-sdk/package.json", string(b)); err != nil {
		return "", err
	}
	deps := make(map[string]string, len(s.Dependencies)+1)
	maps.Copy(deps, s.Dependencies)
	deps["@evumi/berth"] = "file:./vendor/berth-sdk"
	b, _ = json.MarshalIndent(map[string]any{"name": "berth-worker", "version": "1.0.0", "private": true, "type": "module", "dependencies": deps}, "", "  ")
	if err := write("package.json", string(b)+"\n"); err != nil {
		return "", err
	}
	if err := write("tsconfig.json", `{"compilerOptions":{"target":"ESNext","module":"Preserve","moduleResolution":"bundler","strict":true,"noEmit":true,"baseUrl":".","paths":{"@/*":["./*"]}}}`); err != nil {
		return "", err
	}
	if s.Lockfile != "" {
		if err := write("bun.lock", s.Lockfile); err != nil {
			return "", err
		}
	}
	var manifest strings.Builder
	for i, r := range routes {
		fmt.Fprintf(&manifest, "import * as m%d from %s;\n", i, quoted("../"+r.File))
	}
	event := ""
	for _, name := range []string{"events.ts", "events.js"} {
		if _, exists := s.Files[name]; exists {
			event = name
		}
	}
	if event != "" {
		fmt.Fprintf(&manifest, "import * as events from %s;\n", quoted("../"+event))
	} else {
		manifest.WriteString("const events = {};\n")
	}
	if _, exists := s.Files["__interceptor__.ts"]; exists {
		manifest.WriteString("import * as lifecycle from '../__interceptor__.ts';\n")
	} else {
		manifest.WriteString("const lifecycle = {};\n")
	}
	manifest.WriteString("export { events, lifecycle };\nexport const app = null;\nexport const assets: string | null = null;\nexport const entries = [\n")
	for i, r := range routes {
		if r.Rest != "" {
			fmt.Fprintf(&manifest, "  { path: %s, file: %s, rest: %s, handlers: m%d },\n", quoted(r.Path), quoted(r.File), quoted(r.Rest), i)
		} else {
			fmt.Fprintf(&manifest, "  { path: %s, file: %s, handlers: m%d },\n", quoted(r.Path), quoted(r.File), i)
		}
	}
	manifest.WriteString("] as const;\n")
	if err := write(".berth/manifest.ts", manifest.String()); err != nil {
		return "", err
	}
	const bunCacheMount = "--mount=type=cache,target=/home/bun/.bun/install/cache,uid=1000,gid=1000"
	install := `RUN ` + bunCacheMount + ` ["bun", "install", "--ignore-scripts"]`
	copyManifests := "COPY --chown=bun:bun package.json ./\n"
	if s.Lockfile != "" {
		install = `RUN ` + bunCacheMount + ` ["bun", "install", "--ignore-scripts", "--frozen-lockfile"]`
		copyManifests = "COPY --chown=bun:bun package.json bun.lock ./\n"
	}
	copyManifests += "COPY --chown=bun:bun vendor/berth-sdk ./vendor/berth-sdk\n"
	database := s.Database
	if database == "" {
		database = "none"
	}
	dockerfile := "FROM " + BunImage + "\nWORKDIR /app\nRUN [\"chown\", \"bun:bun\", \"/app\"]\nUSER bun\n" +
		copyManifests + install + "\nCOPY --chown=bun:bun . .\nENV NODE_ENV=production PORT=3000 BERTH_WORKER_DATABASE=" + database + "\nEXPOSE 3000\nCMD [\"bun\", \"run\", \"--no-install\", \".berth/runner.ts\"]\n"
	if err := write("Dockerfile", dockerfile); err != nil {
		return "", err
	}
	ok = true
	return dir, nil
}

func quoted(s string) string { b, _ := json.Marshal(s); return string(b) }
