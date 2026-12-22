package build

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/railwayapp/railpack/core"
	"github.com/railwayapp/railpack/core/logger"
	"github.com/railwayapp/railpack/core/mise"
	"github.com/railwayapp/railpack/core/plan"

	berthcore "github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/gitsrc"
)

// RailpackVersion is the version of github.com/railwayapp/railpack in go.mod. The frontend
// image must match it (Railpack recommends the same version for planning and building);
// TestRailpackVersionMatchesModule enforces this.
const RailpackVersion = "v0.43.0"

// DefaultRailpackFrontend is the Railpack BuildKit frontend, pinned by digest.
const DefaultRailpackFrontend = "ghcr.io/railwayapp/railpack-frontend:" + RailpackVersion +
	"@sha256:355ef61fae6f2551103cd8b10c710cb07167dd353d561f15c69b8d7ac1c676cc"

// railpackPlanFile is the file name the frontend reads from the "dockerfile" local mount.
const railpackPlanFile = "railpack-plan.json"

// secretsHash is HMAC-SHA256 under the org's hash key over the sorted "key=value\n" pairs.
// Railpack mounts it into layers that use secrets so a changed secret value invalidates their
// cache; build steps can read it (/secrets-hash, cache keys), so a plain hash would let them
// guess low-entropy secrets offline. The key never enters the build.
func secretsHash(orgKey []byte, secrets map[string]string) string {
	keys := make([]string, 0, len(secrets))
	for k := range secrets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := hmac.New(sha256.New, orgKey)
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{'='})
		h.Write([]byte(secrets[k]))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// installSecretsHash is secretsHash for the layers that install dependencies: without the
// metadata every deployment changes, so that they are reused until a value they may use changes.
func installSecretsHash(orgKey []byte, secrets map[string]string) string {
	stable := make(map[string]string, len(secrets))
	for k, v := range secrets {
		if !berthcore.PerDeployVariable(k) {
			stable[k] = v
		}
	}
	return secretsHash(orgKey, stable)
}

// setSecretHashes passes both hashes to a Dockerfile Berth generated. Secret mount contents are
// absent from BuildKit's cache keys; these digests (never the values) stand in for them:
// BERTH_INSTALL_HASH before the install step, BERTH_SECRETS_HASH before the build step.
func setSecretHashes(attrs map[string]string, orgKey []byte, secrets map[string][]byte) {
	if len(secrets) == 0 {
		return
	}
	env := make(map[string]string, len(secrets))
	for k, v := range secrets {
		env[k] = string(v)
	}
	attrs["build-arg:BERTH_INSTALL_HASH"] = installSecretsHash(orgKey, env)
	attrs["build-arg:BERTH_SECRETS_HASH"] = secretsHash(orgKey, env)
}

// reuseInstallSteps narrows what invalidates the install steps of a plan. Railpack gives every
// command all variables either way; a step's Secrets only decide whose change runs it again.
// "*", the default of the providers that do not narrow it themselves (Go, Rust, .NET, a Node
// app with install scripts under CI), includes the per-deployment metadata, so dependencies were
// installed again in every deployment. Build steps keep "*": a deployment always builds.
func reuseInstallSteps(p *plan.BuildPlan) {
	stable := slices.DeleteFunc(slices.Clone(p.Secrets), berthcore.PerDeployVariable)
	slices.Sort(stable)
	for i := range p.Steps {
		s := &p.Steps[i]
		if (s.Name == "install" || strings.HasPrefix(s.Name, "install:")) && slices.Contains(s.Secrets, "*") {
			s.Secrets = stable
		}
	}
}

// railpackCacheKey prefixes every mount cache id so caches never cross projects (and, with
// per-org buildkitd, never cross orgs). Preview builds run on the org's preview daemon and are
// further scoped to their environment, so one pull request's caches do not feed another's; the
// production key is unchanged so existing caches stay warm.
func railpackCacheKey(orgID, projectID string, previewEnvID string) string {
	if previewEnvID != "" {
		return orgID + "-" + projectID + "-" + previewEnvID
	}
	return orgID + "-" + projectID
}

// planRailpack generates the build plan in a cancellable worker and writes it to planDir. env holds every
// variable the build may see (build_env and build_secrets); Railpack records their names (not
// values) in the plan as secrets, and the frontend mounts them from the session.
func planRailpack(ctx context.Context, appDir, planDir string, env map[string]string, out *lineWriter) error {
	if err := checkRailpackEnv(appDir, env); err != nil {
		return err
	}
	if err := checkRailpackSource(appDir); err != nil {
		return err
	}
	if err := checkRailpackPlanningSafety(appDir, env); err != nil {
		return err
	}
	if err := checkPlannerMiseCache(mise.InstallDir); err != nil {
		return err
	}
	if err := runStage(ctx, out, "railpack: preparing mise "+pinnedMiseVersion, func() error {
		return ensureMise(ctx, out)
	}); err != nil {
		return fmt.Errorf("railpack: %w", err)
	}
	return runStageEvery(ctx, out, "generating build plan (detecting the app and resolving tool versions)", 10*time.Second, func() error {
		type result struct {
			res *core.BuildResult
			err error
		}
		res, err := generatePlan(ctx, appDir, env)
		r := result{res: res, err: err}
		if r.res != nil {
			for i, m := range r.res.Logs {
				if i == maxRailpackLogs {
					out.Line(fmt.Sprintf("railpack: (%d more messages)", len(r.res.Logs)-i))
					break
				}
				level := ""
				if m.Level != logger.Info {
					level = " " + string(m.Level)
				}
				out.Line(fmt.Sprintf("railpack%s: %s", level, summarize(out.redact, m.Msg)))
			}
			if len(r.res.DetectedProviders) > 0 && r.res.DetectedProviders[0] != "" {
				out.Line("railpack: detected " + strings.Join(r.res.DetectedProviders, ", "))
			}
		}
		if r.err != nil {
			if ctx.Err() != nil || errors.Is(r.err, context.DeadlineExceeded) || errors.Is(r.err, context.Canceled) {
				return r.err
			}
			return fmt.Errorf("railpack: plan (transient, retry): %s", summarize(out.redact, r.err.Error()))
		}
		if r.res == nil || !r.res.Success || r.res.Plan == nil {
			return errors.New("railpack: could not plan the app (see build log)")
		}
		reuseInstallSteps(r.res.Plan)
		b, err := json.Marshal(r.res.Plan)
		if err != nil {
			return fmt.Errorf("railpack: marshal plan: %w", err)
		}
		if err := os.WriteFile(filepath.Join(planDir, railpackPlanFile), b, 0o600); err != nil {
			return fmt.Errorf("railpack: write plan: %w", err)
		}
		return nil
	})
}

// Railpack and mise messages can quote the files they read (and mise output); only a bounded
// first line of each reaches the build log or the error.
const (
	maxRailpackLogs   = 100
	maxRailpackMsgLen = 300
)

// summarize redacts s before any cut: a value cut to a prefix no longer matches, and its prefix
// would reach the log. It redacts again after dropping control bytes, which could otherwise
// join a value split by one; newlines stay until then, so a multi-line value matches whole.
func summarize(red Redactor, s string) string {
	if red != nil {
		s = string(red.Redact([]byte(s)))
	}
	s = strings.Map(func(r rune) rune {
		if (r < 0x20 && r != '\n' && r != '\r') || r == 0x7f {
			return -1
		}
		return r
	}, s)
	if red != nil {
		s = string(red.Redact([]byte(s)))
	}
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = strings.TrimSpace(s[:i]) + " (...)"
	}
	if len(s) > maxRailpackMsgLen {
		cut := maxRailpackMsgLen
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		// Never between two '*': a cut inside "***" would read as a broken mask.
		for cut > 0 && s[cut-1] == '*' && s[cut] == '*' {
			cut--
		}
		s = s[:cut] + "..."
	}
	return s
}

// railpackPathVars are the RAILPACK_* variables Railpack joins onto the source directory and
// reads on the host while planning.
var railpackPathVars = []string{
	"RAILPACK_CONFIG_FILE",
	"RAILPACK_SHELL_SCRIPT",
	"RAILPACK_STATIC_FILE_ROOT",
	"RAILPACK_GO_WORKSPACE_MODULE",
	"RAILPACK_CARGO_WORKSPACE",
}

// checkRailpackEnv refuses path variables that would make the planner read outside appDir:
// absolute paths, "..", or a symlink out of the checkout. Variables with a path-like suffix are
// checked too, in case a newer Railpack adds one.
func checkRailpackEnv(appDir string, env map[string]string) error {
	for k, v := range env {
		if !strings.HasPrefix(k, "RAILPACK_") {
			continue
		}
		if !slices.Contains(railpackPathVars, k) && !strings.HasSuffix(k, "_FILE") &&
			!strings.HasSuffix(k, "_PATH") && !strings.HasSuffix(k, "_DIR") && !strings.HasSuffix(k, "_ROOT") {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if strings.ContainsRune(v, 0) || filepath.IsAbs(v) || !filepath.IsLocal(filepath.Clean(v)) {
			return fmt.Errorf("railpack: %s must be a relative path inside the source directory", k)
		}
		if _, err := gitsrc.JoinWithin(appDir, v); errors.Is(err, gitsrc.ErrPathEscape) {
			return fmt.Errorf("railpack: %s must be a relative path inside the source directory", k)
		}
	}
	return nil
}

// Railpack joins some paths it reads from the repository onto the source directory and reads
// them on the host (app.App has no confined filesystem: every read is
// os.ReadFile(filepath.Join(source, name)), so it cannot be planned from an os.Root view).
// Globs go through os.DirFS and stay inside; the names below do not. In v0.43.0 that is the
// Rust provider's workspace members and default-members (it reads <member>/Cargo.toml and
// stats <member>/src/...). Go workspaces are found by globbing for go.mod (go.work "use"
// lines are not read), Node workspaces by globbing package.json, and every other provider
// reads fixed names. So the Cargo manifests are checked here, before planning; a Railpack
// upgrade must re-audit the providers.
const maxManifestSize = 1 << 20

// checkRailpackSource refuses Cargo manifests whose member or path entries leave appDir,
// lexically or through a symlink.
func checkRailpackSource(appDir string) error {
	root, err := readCargoManifest(appDir, "Cargo.toml")
	if err != nil || root == nil {
		return err
	}
	members, err := checkCargoManifest(appDir, ".", root)
	if err != nil {
		return err
	}
	for _, m := range members {
		if strings.ContainsAny(m, "*?[") {
			continue // globbed through os.DirFS by Railpack
		}
		mf, err := readCargoManifest(appDir, path.Join(m, "Cargo.toml"))
		if err != nil {
			return err
		}
		if mf != nil {
			if _, err := checkCargoManifest(appDir, m, mf); err != nil {
				return err
			}
		}
	}
	return nil
}

func readCargoManifest(appDir, rel string) (map[string]any, error) {
	p, err := gitsrc.JoinWithin(appDir, rel)
	if errors.Is(err, gitsrc.ErrPathEscape) {
		return nil, fmt.Errorf("railpack: %s leaves the source directory", rel)
	}
	if err != nil {
		return nil, nil // missing: Railpack skips it too
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxManifestSize+1))
	if err != nil || len(b) > maxManifestSize {
		return nil, fmt.Errorf("railpack: %s is unreadable or too large", rel)
	}
	var m map[string]any
	if _, err := toml.Decode(string(b), &m); err != nil {
		return nil, nil // Railpack reports parse errors itself
	}
	return m, nil
}

// checkCargoManifest checks the paths of the manifest in dir (relative to appDir) and returns
// its workspace members and default members, relative to appDir.
func checkCargoManifest(appDir, dir string, m map[string]any) ([]string, error) {
	manifest := path.Join(dir, "Cargo.toml")
	check := func(field, p string) error {
		bad := fmt.Errorf("railpack: %s in %s must stay inside the source directory", field, manifest)
		p = strings.ReplaceAll(p, `\`, "/")
		if p == "" || strings.ContainsRune(p, 0) || path.IsAbs(p) || filepath.IsAbs(p) {
			return bad
		}
		rel := path.Join(dir, p)
		if !filepath.IsLocal(filepath.FromSlash(rel)) {
			return bad
		}
		if strings.ContainsAny(p, "*?[") {
			return nil
		}
		if _, err := gitsrc.JoinWithin(appDir, rel); errors.Is(err, gitsrc.ErrPathEscape) {
			return bad
		}
		return nil
	}
	var members []string
	if ws, ok := m["workspace"].(map[string]any); ok {
		for _, key := range []string{"members", "default-members", "exclude"} {
			list, _ := ws[key].([]any)
			for _, v := range list {
				p, ok := v.(string)
				if !ok {
					continue
				}
				if err := check("workspace."+key, p); err != nil {
					return nil, err
				}
				if key != "exclude" {
					members = append(members, path.Join(dir, strings.ReplaceAll(p, `\`, "/")))
				}
			}
		}
	}
	if pkg, ok := m["package"].(map[string]any); ok {
		if p, ok := pkg["workspace"].(string); ok {
			if err := check("package.workspace", p); err != nil {
				return nil, err
			}
		}
	}
	// Every other "path" key outside [package] and metadata tables: path dependencies
	// (dependencies, target.*, workspace.dependencies, patch.*, replace), [lib] and [[bin]].
	var walk func(field string, v any) error
	walk = func(field string, v any) error {
		switch t := v.(type) {
		case map[string]any:
			for k, c := range t {
				if k == "metadata" {
					continue // free-form tool data
				}
				if p, ok := c.(string); ok && k == "path" {
					if err := check(field+".path", p); err != nil {
						return err
					}
					continue
				}
				if err := walk(field+"."+k, c); err != nil {
					return err
				}
			}
		case []map[string]any:
			for _, c := range t {
				if err := walk(field, c); err != nil {
					return err
				}
			}
		case []any:
			for _, c := range t {
				if err := walk(field, c); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for k, v := range m {
		if k == "package" {
			continue
		}
		if err := walk(k, v); err != nil {
			return nil, err
		}
	}
	return members, nil
}

// ---- mise ----
//
// Railpack's planner runs the mise binary on the host to resolve tool versions, and downloads
// it to mise.InstallDir without verifying it. We install it ourselves first, from the pinned
// release with a checksum, and refuse to run a binary at that path that does not match.

type miseArtifact struct {
	archiveSHA256 string // release tarball, from the release's SHASUMS256.txt
	binarySHA256  string // mise/bin/mise inside it
}

const pinnedMiseVersion = "2026.10.14"

var pinnedMise = map[string]miseArtifact{
	"amd64": {
		archiveSHA256: "0f95d528ad0b8c54f7022be2ff22a36be149123ff9b27bdaa216d349a9f59c17",
		binarySHA256:  "b0e388c8014f9ac14a5ddf7a4042b0db28043f7f9ce485ffc2521bff02247f8e",
	},
	"arm64": {
		archiveSHA256: "8f7fa64c3d08ba515aac501f18f6f43c00c381793185380fd1a92c411c00cdde",
		binarySHA256:  "c71eec4d0015f6ced74ac9d5cd755b56674df04e899d0d1566d533c95511ae6c",
	},
}

var miseGate = make(chan struct{}, 1)

func ensureMise(ctx context.Context, out *lineWriter) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	select {
	case miseGate <- struct{}{}:
	default:
		started := time.Now()
		out.Line("waiting for another build to finish preparing mise")
		stop := waitNotice(ctx, out, "waiting for another build to finish preparing mise", 15*time.Second)
		select {
		case miseGate <- struct{}{}:
			stop()
			out.Line(fmt.Sprintf("mise: preparation lock acquired after %s", elapsed(time.Since(started))))
		case <-ctx.Done():
			stop()
			return fmt.Errorf("waiting for mise installation: %w", context.Cause(ctx))
		}
	}
	defer func() { <-miseGate }()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("waiting for mise installation: %w", context.Cause(ctx))
	}

	if v := strings.TrimSpace(mise.Version); v != pinnedMiseVersion {
		return fmt.Errorf("mise version %q from railpack is not pinned here (want %q)", v, pinnedMiseVersion)
	}
	art, ok := pinnedMise[runtime.GOARCH]
	if !ok || runtime.GOOS != "linux" {
		return fmt.Errorf("no pinned mise build for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	// Only the node operator's environment can choose a public release mirror.
	mirror := os.Getenv(githubReleaseMirrorEnv)
	asset, downloadURL, err := miseReleaseURL(runtime.GOARCH, mirror)
	if err != nil {
		out.Line("mise: " + err.Error())
		return err
	}
	dir := mise.InstallDir
	if err := ensurePrivateDir(filepath.Dir(dir)); err != nil {
		return err
	}
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}
	bin := filepath.Join(dir, "mise-"+mise.Version)
	if fi, err := os.Lstat(bin); err == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", bin)
		}
		sum, err := fileSHA256(bin)
		if err != nil {
			return err
		}
		if sum != art.binarySHA256 {
			return fmt.Errorf("%s does not match the pinned mise checksum; remove it", bin)
		}
		out.Line("mise: using the verified cached binary")
		return nil
	}

	out.Line("mise: downloading and verifying " + asset)
	if strings.TrimSpace(mirror) != "" {
		out.Line("mise: using the public release mirror configured by " + githubReleaseMirrorEnv)
	}
	return downloadMiseRelease(ctx, out, releaseHTTPClient(nil), downloadURL, dir, bin, art)
}

func extractMise(archive io.Reader, dir, bin, wantSHA string) error {
	gz, err := gzip.NewReader(archive)
	if err != nil {
		return fmt.Errorf("extract mise: %w", err)
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return errors.New("extract mise: binary not found in archive")
		}
		if err != nil {
			return fmt.Errorf("extract mise: %w", err)
		}
		if hdr.Name != "mise/bin/mise" || hdr.Typeflag != tar.TypeReg {
			continue
		}
		tmp, err := os.CreateTemp(dir, ".mise-bin-*")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		h := sha256.New()
		_, err = io.Copy(io.MultiWriter(tmp, h), io.LimitReader(tr, 512<<20))
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("extract mise: %w", err)
		}
		if hex.EncodeToString(h.Sum(nil)) != wantSHA {
			return errors.New("extract mise: binary checksum mismatch")
		}
		if err := os.Chmod(tmp.Name(), 0o755); err != nil {
			return err
		}
		return os.Rename(tmp.Name(), bin)
	}
}

// ensurePrivateDir creates dir (0755) or checks that an existing one is a real directory owned
// by us and not writable by others, since the mise binary in it is executed.
func ensurePrivateDir(dir string) error {
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is group or world writable", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s is owned by another user", dir)
	}
	return nil
}

func fileSHA256(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
