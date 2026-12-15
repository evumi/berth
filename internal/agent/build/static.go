package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	bkclient "github.com/moby/buildkit/client"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/exporter/containerimage/exptypes"
	gateway "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/auth/authprovider"
	"github.com/moby/buildkit/session/secrets/secretsprovider"
	"github.com/moby/buildkit/util/progress/progressui"
	"github.com/tonistiigi/fsutil"
	"golang.org/x/sync/errgroup"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/gitsrc"
	"github.com/evumi/berth/internal/staticbundle"
)

// Static builder names reported in BuildResult.builder.
const (
	KindStatic           = "static"
	KindStaticDockerfile = "static-dockerfile"
	KindStaticCommand    = "static-command"
	KindStaticRailpack   = "static-railpack"
)

// SetStaticUploader installs the panel gRPC upload callback after New.
func (b *Builder) SetStaticUploader(fn func(ctx context.Context, target *agentpb.StaticBundleTarget, bundlePath, sha256 string) error) {
	b.daemons.mu.Lock()
	b.cfg.UploadStaticBundle = fn
	b.daemons.mu.Unlock()
}

func (b *Builder) staticUploader() func(ctx context.Context, target *agentpb.StaticBundleTarget, bundlePath, sha256 string) error {
	b.daemons.mu.Lock()
	fn := b.cfg.UploadStaticBundle
	b.daemons.mu.Unlock()
	return fn
}

type resolvedStaticSpec struct {
	outputDir    string
	buildCommand []string
	redirects    []core.StaticRedirect
	headers      []core.StaticHeader
}

// resolveStaticSpec merges service config (from StaticBundleTarget.static_config_json + request fields)
// with berth.json's "static" section. Precedence: service config > berth.json > defaults.
func resolveStaticSpec(req *agentpb.Build, pf *platformFiles) (*resolvedStaticSpec, error) {
	spec := &resolvedStaticSpec{outputDir: "dist"}
	var bjStatic *berthjson.StaticApp
	if pf != nil && pf.haveBerth {
		cfg, err := berthjson.ParseBerth(pf.berth)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", berthjson.FileName, err)
		}
		if cfg.Predeploy != nil {
			return nil, errors.New("static: predeploy commands are not allowed on static sites")
		}
		bjStatic = cfg.Static
	}

	var svcCfg core.StaticConfig
	hasSvcCfg := false
	if raw := req.GetStaticUpload().GetStaticConfigJson(); len(raw) > 0 {
		if err := json.Unmarshal(raw, &svcCfg); err != nil {
			return nil, fmt.Errorf("static: invalid service static config: %w", err)
		}
		hasSvcCfg = true
	}

	// Output directory: request/service config takes precedence over berth.json, else "dist".
	if bjStatic != nil && bjStatic.OutputDir != "" {
		spec.outputDir = bjStatic.OutputDir
	}
	if hasSvcCfg && svcCfg.OutputDir != "" {
		spec.outputDir = svcCfg.OutputDir
	}
	if req.GetStaticOutputDir() != "" {
		spec.outputDir = req.GetStaticOutputDir()
	}
	cleanOut, err := cleanStaticOutputDir(spec.outputDir)
	if err != nil {
		return nil, err
	}
	spec.outputDir = cleanOut

	// Build command (argv-only): request > service config > berth.json.
	if bjStatic != nil && len(bjStatic.BuildCommand) > 0 {
		spec.buildCommand = append([]string(nil), bjStatic.BuildCommand...)
	}
	if hasSvcCfg && len(svcCfg.BuildCommand) > 0 {
		spec.buildCommand = append([]string(nil), svcCfg.BuildCommand...)
	}
	if len(req.GetStaticBuildCommand()) > 0 {
		spec.buildCommand = append([]string(nil), req.GetStaticBuildCommand()...)
	}

	// Redirects are evaluated first-match: service config > berth.json > _redirects (appended by pack).
	if hasSvcCfg {
		spec.redirects = append(spec.redirects, svcCfg.Redirects...)
	}
	if bjStatic != nil {
		spec.redirects = append(spec.redirects, bjStatic.Redirects...)
	}
	// Headers apply sequentially via Header.Set (last wins): _headers (prepended by pack) < berth.json < service config.
	if bjStatic != nil {
		spec.headers = append(spec.headers, bjStatic.Headers...)
	}
	if hasSvcCfg {
		spec.headers = append(spec.headers, svcCfg.Headers...)
	}
	return spec, nil
}

var validStaticSecretKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func cleanStaticOutputDir(dir string) (string, error) {
	dir = strings.TrimSpace(strings.ReplaceAll(dir, "\\", "/"))
	if dir == "" || dir == "." || dir == "./" {
		return ".", nil
	}
	if strings.HasPrefix(dir, "/") {
		return "", fmt.Errorf("static: output_dir %q must be a relative path", dir)
	}
	clean := path.Clean(dir)
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.ContainsRune(clean, 0) {
		return "", fmt.Errorf("static: output_dir %q escapes build directory", dir)
	}
	for _, seg := range strings.Split(clean, "/") {
		switch seg {
		case ".git", "_berth", ".__berth_br", ".__berth_gz":
			return "", fmt.Errorf("static: output_dir %q contains reserved segment %q", dir, seg)
		}
	}
	return clean, nil
}

// projectBuildIndicators are files that indicate a repository requires a build step rather than
// being a pure static directory.
var projectBuildIndicators = []string{
	"Dockerfile",
	"package.json",
	"pnpm-lock.yaml",
	"yarn.lock",
	"package-lock.json",
	"bun.lock",
	"bun.lockb",
	"Cargo.toml",
	"go.mod",
	"pyproject.toml",
	"requirements.txt",
	"Gemfile",
	"composer.json",
	"hugo.toml",
	"hugo.yaml",
	"hugo.json",
	"mkdocs.yml",
	"zola.toml",
	"Makefile",
	"deno.json",
	"deno.jsonc",
	"pom.xml",
	"build.gradle",
}

func isPureStaticRepo(dir, dockerfilePath string, buildCmd []string) bool {
	if dockerfilePath != "" || len(buildCmd) > 0 {
		return false
	}
	for _, f := range projectBuildIndicators {
		if _, err := os.Lstat(filepath.Join(dir, f)); err == nil {
			return false
		}
	}
	return true
}

func (b *Builder) buildStatic(ctx context.Context, req *agentpb.Build, co *gitsrc.Checkout, pf *platformFiles, out *lineWriter) (*agentpb.BuildResult, error) {
	spec, err := resolveStaticSpec(req, pf)
	if err != nil {
		return nil, err
	}

	tmpDir, err := os.MkdirTemp(b.cfg.TempDir, "berth-static-")
	if err != nil {
		return nil, fmt.Errorf("static: temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	bundlePath := filepath.Join(tmpDir, "site.site")

	packOpts := staticbundle.PackOptions{
		Redirects: spec.redirects,
		Headers:   spec.headers,
	}

	var (
		packRes *staticbundle.PackResult
		kind    string
	)

	if isPureStaticRepo(co.Dir, req.GetDockerfilePath(), spec.buildCommand) {
		kind = KindStatic
		out.Line("==> builder: " + kind + " (pure static directory, zero BuildKit)")
		srcDir, err := pickPureStaticDir(co.Dir, spec.outputDir)
		if err != nil {
			return nil, err
		}
		dirOpts := packOpts
		if filepath.Clean(srcDir) == filepath.Clean(co.Dir) {
			dirOpts.Ignore = func(rel string, isDir bool) bool {
				switch rel {
				case ".git", ".gitignore", ".berthignore", berthjson.FileName, berthjson.VercelName:
					return true
				}
				return strings.HasPrefix(rel, ".git/")
			}
		}
		err = runStage(ctx, out, "packing static assets", func() error {
			var perr error
			packRes, perr = staticbundle.PackDir(srcDir, bundlePath, dirOpts)
			return perr
		})
		if err != nil {
			return nil, fmt.Errorf("static: %w", err)
		}
	} else {
		packRes, kind, err = b.buildStaticWithBuildKit(ctx, req, co, spec, bundlePath, packOpts, out)
		if err != nil {
			return nil, err
		}
	}

	out.Line(fmt.Sprintf("==> packed .site bundle: %d files, %d bytes (sha256 %s)", packRes.FileCount, packRes.SizeBytes, packRes.SHA256[:12]))

	if target := req.GetStaticUpload(); target != nil {
		err = runStage(ctx, out, "uploading .site bundle", func() error {
			if target.GetS3() != nil {
				return b.uploadStaticToS3(ctx, target.GetS3(), target.GetObjectKey(), bundlePath)
			}
			uploader := b.staticUploader()
			if uploader == nil {
				return errors.New("static: bundle uploader is not configured on this builder")
			}
			return uploader(ctx, target, bundlePath, packRes.SHA256)
		})
		if err != nil {
			return nil, fmt.Errorf("static: upload bundle: %w", err)
		}
	}

	return &agentpb.BuildResult{
		CommitSha:          co.CommitSHA,
		CommitMessage:      co.CommitMessage,
		Builder:            kind,
		BerthJson:          pf.berth,
		VercelJson:         pf.vercel,
		FoundBerthJson:     pf.haveBerth,
		FoundVercelJson:    pf.haveVercel,
		FilesChecked:       true,
		Platform:           req.GetPlatform(),
		StaticBundleSha256: packRes.SHA256,
		StaticBundleSize:   packRes.SizeBytes,
		StaticFileCount:    int32(packRes.FileCount),
		StaticRulesJson:    packRes.RulesJSON,
	}, nil
}

func pickPureStaticDir(dir, outputDir string) (string, error) {
	if outputDir != "." {
		// Inspect every path segment with Lstat first so no symlink component (even in-repo) is traversed.
		cur := dir
		segs := strings.Split(outputDir, "/")
		for i, seg := range segs {
			cur = filepath.Join(cur, seg)
			fi, err := os.Lstat(cur)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) && outputDir == "dist" && i == 0 {
					// If the default "dist" doesn't exist in a raw HTML repo, serve the checkout root.
					return dir, nil
				}
				return "", fmt.Errorf("static: output directory %q not found", outputDir)
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("static: output directory %q traverses symlink %q", outputDir, seg)
			}
			if !fi.IsDir() {
				return "", fmt.Errorf("static: output directory %q is not a directory", outputDir)
			}
		}
		cand, err := gitsrc.JoinWithin(dir, outputDir)
		if err != nil {
			return "", fmt.Errorf("static: invalid output directory %q: %w", outputDir, err)
		}
		return cand, nil
	}
	return dir, nil
}

func (b *Builder) buildStaticWithBuildKit(
	ctx context.Context,
	req *agentpb.Build,
	co *gitsrc.Checkout,
	spec *resolvedStaticSpec,
	bundlePath string,
	packOpts staticbundle.PackOptions,
	out *lineWriter,
) (*staticbundle.PackResult, string, error) {
	solve := bkclient.SolveOpt{
		LocalMounts:         map[string]fsutil.FS{},
		FrontendAttrs:       map[string]string{},
		SharedKey:           req.GetOrgId() + "/" + req.GetServiceId(),
		AllowedEntitlements: nil,
	}
	if p := req.GetPlatform(); p != "" {
		solve.FrontendAttrs["platform"] = p
	}
	ctxFS, err := fsutil.NewFS(co.Dir)
	if err != nil {
		return nil, "", fmt.Errorf("static: context: %w", err)
	}
	solve.LocalMounts["context"] = ctxFS

	// Hard Rule 4: build secrets go ONLY into BuildKit secret mounts, never build args.
	secrets := map[string][]byte{}
	for k, v := range req.GetBuildSecrets() {
		secrets[k] = []byte(v)
	}

	var kind string
	sel, err := selectStaticFrontend(co.Root, co.Dir, req.GetDockerfilePath(), spec.buildCommand)
	if err != nil {
		return nil, "", err
	}

	switch sel.Kind {
	case KindDockerfile:
		kind = KindStaticDockerfile
		dfFS, err := fsutil.NewFS(sel.DockerfileDir)
		if err != nil {
			return nil, "", fmt.Errorf("static: dockerfile dir: %w", err)
		}
		solve.LocalMounts["dockerfile"] = dfFS
		solve.Frontend = "dockerfile.v0"
		solve.FrontendAttrs["filename"] = sel.DockerfileName
		for k, v := range req.GetBuildEnv() {
			solve.FrontendAttrs["build-arg:"+k] = v
		}

	case KindStaticCommand:
		kind = KindStaticCommand
		dfDir, err := os.MkdirTemp(b.cfg.TempDir, "berth-static-df-")
		if err != nil {
			return nil, "", fmt.Errorf("static: command dockerfile dir: %w", err)
		}
		defer os.RemoveAll(dfDir)
		for k, v := range req.GetBuildEnv() {
			secrets[k] = []byte(v)
		}
		keys := make([]string, 0, len(secrets))
		for k := range secrets {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		dfContent, err := generateStaticCommandDockerfile(co.Dir, spec.buildCommand, keys)
		if err != nil {
			return nil, "", err
		}
		if err := os.WriteFile(filepath.Join(dfDir, "Dockerfile"), []byte(dfContent), 0o600); err != nil {
			return nil, "", fmt.Errorf("static: write dockerfile: %w", err)
		}
		dfFS, err := fsutil.NewFS(dfDir)
		if err != nil {
			return nil, "", fmt.Errorf("static: command dockerfile fs: %w", err)
		}
		solve.LocalMounts["dockerfile"] = dfFS
		solve.Frontend = "dockerfile.v0"
		solve.FrontendAttrs["filename"] = "Dockerfile"
		if len(secrets) > 0 {
			// Secret mount contents are absent from BuildKit cache keys. Pass an org-scoped
			// HMAC digest (never raw values) so install layers stay cached across code-only
			// edits while install and build steps invalidate whenever any secret changes.
			env := make(map[string]string, len(secrets))
			for k, v := range secrets {
				env[k] = string(v)
			}
			solve.FrontendAttrs["build-arg:BERTH_SECRETS_HASH"] = secretsHash(b.orgHashKey(req.GetOrgId()), env)
		}

	default:
		kind = KindStaticRailpack
		planDir, err := os.MkdirTemp(b.cfg.TempDir, "berth-plan-")
		if err != nil {
			return nil, "", fmt.Errorf("static: plan dir: %w", err)
		}
		defer os.RemoveAll(planDir)
		env := map[string]string{}
		maps.Copy(env, req.GetBuildEnv())
		maps.Copy(env, req.GetBuildSecrets())
		if err := planRailpack(ctx, co.Dir, planDir, env, out); err != nil {
			return nil, "", err
		}
		for k, v := range env {
			secrets[k] = []byte(v)
		}
		planFS, err := fsutil.NewFS(planDir)
		if err != nil {
			return nil, "", fmt.Errorf("static: plan dir: %w", err)
		}
		solve.LocalMounts["dockerfile"] = planFS
		solve.Frontend = "gateway.v0"
		solve.FrontendAttrs["source"] = b.cfg.RailpackFrontend
		solve.FrontendAttrs["filename"] = railpackPlanFile
		solve.FrontendAttrs["build-arg:cache-key"] = railpackCacheKey(req.GetOrgId(), req.GetProjectId(), previewEnv(req))
		solve.FrontendAttrs["build-arg:secrets-hash"] = secretsHash(b.orgHashKey(req.GetOrgId()), env)
	}

	out.Line("==> builder: " + kind)

	solve.Session = []session.Attachable{
		secretsprovider.FromMap(secrets),
		authprovider.NewDockerAuthProvider(authprovider.DockerAuthProviderConfig{
			AuthConfigProvider: registryAuth(req.GetPush()),
		}),
	}

	var bk *bkclient.Client
	var release func()
	err = runStage(ctx, out, "preparing BuildKit", func() error {
		var aerr error
		bk, release, aerr = b.daemons.acquire(ctx, pool{org: req.GetOrgId(), preview: req.GetPreview()}, out)
		return aerr
	})
	if err != nil {
		return nil, "", err
	}
	defer release()

	pr, pw := io.Pipe()
	solve.Exports = []bkclient.ExportEntry{{
		Type:   bkclient.ExporterTar,
		Output: func(map[string]string) (io.WriteCloser, error) { return pw, nil },
	}}

	type packOutcome struct {
		res *staticbundle.PackResult
		err error
	}
	packCh := make(chan packOutcome, 1)
	go func() {
		res, perr := staticbundle.PackTar(pr, bundlePath, packOpts)
		_, _ = io.Copy(io.Discard, pr)
		_ = pr.Close()
		packCh <- packOutcome{res: res, err: perr}
	}()
	defer pw.Close()

	err = runStage(ctx, out, "building static site and exporting "+spec.outputDir, func() error {
		status := make(chan *bkclient.SolveStatus)
		display, err := progressui.NewDisplay(out, progressui.PlainMode)
		if err != nil {
			return err
		}
		eg, egCtx := errgroup.WithContext(ctx)
		inner := gateway.SolveRequest{Frontend: solve.Frontend, FrontendOpt: solve.FrontendAttrs}
		solve.Frontend, solve.FrontendAttrs = "", nil
		eg.Go(func() error {
			_, err := bk.Build(egCtx, solve, "berth-static", func(ctx context.Context, c gateway.Client) (*gateway.Result, error) {
				res, err := c.Solve(ctx, inner)
				if err != nil {
					return nil, err
				}
				ref, err := res.SingleRef()
				if err != nil {
					return nil, fmt.Errorf("static: build result ref: %w", err)
				}
				srcPath, err := locateOutputDirInRef(ctx, ref, imageWorkDir(res), spec.outputDir)
				if err != nil {
					return nil, err
				}
				st, err := ref.ToState()
				if err != nil {
					return nil, fmt.Errorf("static: build result state: %w", err)
				}
				outSt := llb.Scratch().File(llb.Copy(st, srcPath, "/", &llb.CopyInfo{
					CopyDirContentsOnly: true,
					FollowSymlinks:      false,
				}))
				def, err := outSt.Marshal(ctx)
				if err != nil {
					return nil, fmt.Errorf("static: marshal output copy: %w", err)
				}
				return c.Solve(ctx, gateway.SolveRequest{Definition: def.ToPB()})
			}, status)
			return err
		})
		eg.Go(func() error {
			_, err := display.UpdateFrom(context.WithoutCancel(egCtx), status)
			return err
		})
		if err := eg.Wait(); err != nil {
			_ = pw.CloseWithError(err)
			if ctx.Err() != nil {
				return fmt.Errorf("build: %w", ctx.Err())
			}
			return fmt.Errorf("build: %w", err)
		}
		_ = pw.Close()
		return nil
	})
	if err != nil {
		<-packCh
		return nil, "", err
	}
	outcome := <-packCh
	if outcome.err != nil {
		return nil, "", fmt.Errorf("static: pack tar export: %w", outcome.err)
	}
	return outcome.res, kind, nil
}

func selectStaticFrontend(root, dir, dockerfilePath string, buildCmd []string) (selection, error) {
	if dockerfilePath != "" {
		return selectBuilder(root, dir, dockerfilePath)
	}
	if _, err := os.Lstat(filepath.Join(dir, "Dockerfile")); err == nil {
		return selectBuilder(root, dir, "Dockerfile")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return selection{}, fmt.Errorf("build: stat Dockerfile: %w", err)
	}
	if len(buildCmd) > 0 {
		return selection{Kind: KindStaticCommand}, nil
	}
	return selection{Kind: KindRailpack}, nil
}

// generateStaticCommandDockerfile produces a Dockerfile using BuildKit exec-form RUN arrays
// and --mount=type=secret (Hard Rules 1 & 4: never sh -c, never build args for secrets).
func generateStaticCommandDockerfile(dir string, buildCmd []string, secretKeys []string) (string, error) {
	for _, k := range secretKeys {
		if !validStaticSecretKeyRe.MatchString(k) {
			return "", fmt.Errorf("static: invalid build secret key %q", k)
		}
	}
	var df strings.Builder
	fileExists := func(name string) bool {
		_, err := os.Lstat(filepath.Join(dir, name))
		return err == nil
	}
	baseImage := "node:22-alpine"
	var install []string
	var cacheMount string
	var manifests []string
	checkSimplePkgJSON := false
	switch {
	case fileExists("bun.lock") || fileExists("bun.lockb"):
		baseImage = "oven/bun:1-alpine"
		install = []string{"bun", "install", "--frozen-lockfile"}
		cacheMount = " --mount=type=cache,target=/root/.bun/install/cache"
		if fileExists("package.json") {
			manifests = append(manifests, "package.json")
			if fileExists("bun.lock") {
				manifests = append(manifests, "bun.lock")
			}
			if fileExists("bun.lockb") {
				manifests = append(manifests, "bun.lockb")
			}
			checkSimplePkgJSON = true
		}
	case fileExists("pnpm-lock.yaml"):
		baseImage = "node:22-alpine"
		install = []string{"pnpm", "install", "--frozen-lockfile"}
		cacheMount = " --mount=type=cache,target=/root/.local/share/pnpm/store"
		if fileExists("package.json") {
			manifests = []string{"package.json", "pnpm-lock.yaml"}
			checkSimplePkgJSON = true
		}
	case fileExists("yarn.lock"):
		baseImage = "node:22-alpine"
		install = []string{"yarn", "install", "--frozen-lockfile"}
		cacheMount = " --mount=type=cache,target=/usr/local/share/.cache/yarn"
		if fileExists("package.json") {
			manifests = []string{"package.json", "yarn.lock"}
			checkSimplePkgJSON = true
		}
	case fileExists("package-lock.json"):
		baseImage = "node:22-alpine"
		install = []string{"npm", "ci"}
		cacheMount = " --mount=type=cache,target=/root/.npm"
		if fileExists("package.json") {
			manifests = []string{"package.json", "package-lock.json"}
			checkSimplePkgJSON = true
		}
	case fileExists("package.json"):
		baseImage = "node:22-alpine"
		install = []string{"npm", "install"}
		cacheMount = " --mount=type=cache,target=/root/.npm"
		manifests = []string{"package.json"}
		checkSimplePkgJSON = true
	case fileExists("pyproject.toml") || fileExists("requirements.txt"):
		baseImage = "python:3.12-alpine"
		if fileExists("requirements.txt") {
			install = []string{"pip", "install", "-r", "requirements.txt"}
			cacheMount = " --mount=type=cache,target=/root/.cache/pip"
			if !fileExists("pyproject.toml") && isSimpleRequirementsTxt(filepath.Join(dir, "requirements.txt")) {
				manifests = []string{"requirements.txt"}
			}
		}
	}
	if checkSimplePkgJSON && (hasRepoInstallFiles(dir) || !isSimplePackageJSON(filepath.Join(dir, "package.json"))) {
		manifests = nil
	}

	df.WriteString("# syntax=docker/dockerfile:1\n")
	df.WriteString("FROM " + baseImage + "\n")
	df.WriteString("WORKDIR /app\n")
	if fileExists("pnpm-lock.yaml") {
		df.WriteString("RUN [\"corepack\", \"enable\"]\n")
	}

	var mounts strings.Builder
	for _, k := range secretKeys {
		fmt.Fprintf(&mounts, " --mount=type=secret,id=%s,env=%s", k, k)
	}
	if len(manifests) > 0 && len(install) > 0 {
		df.WriteString("COPY " + strings.Join(manifests, " ") + " ./\n")
		if len(secretKeys) > 0 {
			df.WriteString("ARG BERTH_SECRETS_HASH\n")
		}
		df.WriteString("RUN" + cacheMount + mounts.String() + " " + jsonArgv(install) + "\n")
		df.WriteString("COPY . .\n")
	} else {
		df.WriteString("COPY . .\n")
		if len(secretKeys) > 0 {
			df.WriteString("ARG BERTH_SECRETS_HASH\n")
		}
		if len(install) > 0 {
			df.WriteString("RUN" + cacheMount + mounts.String() + " " + jsonArgv(install) + "\n")
		}
	}
	df.WriteString("RUN" + mounts.String() + " " + jsonArgv(buildCmd) + "\n")
	return df.String(), nil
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

// isSimpleRequirementsTxt reports whether requirements.txt can safely run pip install before
// COPY . . (no -r/--requirement, -c/--constraint, -e/--editable, file:, or local relative paths).
func isSimpleRequirementsTxt(p string) bool {
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 1<<20 {
		return false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return false
	}
	for _, raw := range strings.Split(string(b), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Strip inline comments (pip treats whitespace + # as a comment).
		if idx := strings.Index(line, " #"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if idx := strings.Index(line, "\t#"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		if strings.Contains(strings.ToLower(line), "file:") {
			return false
		}
		for _, tok := range strings.Fields(line) {
			switch {
			case tok == "-r", strings.HasPrefix(tok, "-r"),
				tok == "--requirement", strings.HasPrefix(tok, "--requirement="),
				tok == "-c", strings.HasPrefix(tok, "-c"),
				tok == "--constraint", strings.HasPrefix(tok, "--constraint="),
				tok == "-e", strings.HasPrefix(tok, "-e"),
				tok == "--editable", strings.HasPrefix(tok, "--editable="),
				tok == ".", tok == "..",
				strings.HasPrefix(tok, "./"), strings.HasPrefix(tok, "../"),
				strings.Contains(tok, "=./"), strings.Contains(tok, "=../"):
				return false
			}
		}
	}
	return true
}

// isSimplePackageJSON reports whether package.json can safely install before copying the
// rest of the repository (no workspaces, patches, lifecycle scripts, or local path deps).
func isSimplePackageJSON(p string) bool {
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

func jsonArgv(argv []string) string {
	b, _ := json.Marshal(argv)
	return string(b)
}

func imageWorkDir(res *gateway.Result) string {
	for k, v := range res.Metadata {
		if k != exptypes.ExporterImageConfigKey && !strings.HasPrefix(k, exptypes.ExporterImageConfigKey+"/") {
			continue
		}
		var img struct {
			Config struct {
				WorkingDir string `json:"WorkingDir"`
			} `json:"config"`
		}
		if json.Unmarshal(v, &img) == nil && img.Config.WorkingDir != "" {
			return path.Clean("/" + img.Config.WorkingDir)
		}
	}
	return "/"
}

func locateOutputDirInRef(ctx context.Context, ref gateway.Reference, workDir, outputDir string) (string, error) {
	candidates := []string{}
	add := func(p string) {
		p = path.Clean("/" + p)
		for _, c := range candidates {
			if c == p {
				return
			}
		}
		candidates = append(candidates, p)
	}
	if outputDir == "." {
		add(workDir)
	} else {
		add(path.Join(workDir, outputDir))
		add(path.Join("/app", outputDir))
		add("/" + outputDir)
	}
	for _, cand := range candidates {
		st, err := ref.StatFile(ctx, gateway.StatRequest{Path: cand})
		if err == nil && st != nil && fs.FileMode(st.Mode).IsDir() {
			return cand, nil
		}
	}
	return "", fmt.Errorf("static: output directory %q not found in build filesystem (checked %s)", outputDir, strings.Join(candidates, ", "))
}

func (b *Builder) uploadStaticToS3(ctx context.Context, target *agentpb.S3Target, objectKey, bundlePath string) error {
	if target == nil || target.GetEndpoint() == "" || target.GetBucket() == "" || objectKey == "" {
		return errors.New("static: incomplete S3 upload target")
	}
	u, err := url.Parse(target.GetEndpoint())
	if err != nil || u.Host == "" {
		return errors.New("static: invalid S3 endpoint")
	}
	if u.Scheme != "https" && !b.cfg.StaticDial.AllowLocal {
		return errors.New("static: S3 endpoint must use https")
	}
	d := &net.Dialer{
		Timeout:        30 * time.Second,
		KeepAlive:      30 * time.Second,
		ControlContext: b.cfg.StaticDial.Control,
	}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           d.DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
	}
	defer tr.CloseIdleConnections()
	region := target.GetRegion()
	if region == "" {
		region = "us-east-1"
	}
	cli, err := minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(target.GetAccessKey(), target.GetSecretKey(), ""),
		Secure:       u.Scheme == "https",
		Region:       region,
		BucketLookup: minio.BucketLookupPath,
		Transport:    tr,
	})
	if err != nil {
		return err
	}
	f, err := os.Open(bundlePath)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	_, err = cli.PutObject(ctx, target.GetBucket(), objectKey, f, st.Size(), minio.PutObjectOptions{
		ContentType: "application/vnd.berth.site+zip",
		NumThreads:  1,
	})
	return err
}
