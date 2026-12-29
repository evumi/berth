// Package build turns a git source into an image on the node: it clones with internal/gitsrc,
// builds with a per-org buildkitd (Dockerfile frontend, or the Railpack frontend when there is
// no Dockerfile), and loads the result into the local Docker image store or pushes it.
package build

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/docker/cli/cli/config/types"
	bkclient "github.com/moby/buildkit/client"
	"github.com/moby/buildkit/exporter/containerimage/exptypes"
	gateway "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/auth/authprovider"
	"github.com/moby/buildkit/session/secrets/secretsprovider"
	"github.com/moby/buildkit/util/progress/progressui"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/client"
	"github.com/railwayapp/railpack/core/plan"
	"github.com/tonistiigi/fsutil"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/gitsrc"
	"github.com/evumi/berth/internal/workerbundle"
)

// Config configures a Builder. The zero value is usable.
type Config struct {
	// Engine selects the container engine buildkitd runs under when Docker is nil. The zero
	// value is Docker from the environment. BuildKit itself is the same under either engine.
	Engine engine.Config
	// Docker is the local daemon. Nil: from Engine.
	Docker *client.Client
	// Logger for agent-side diagnostics (never build output). Nil: slog.Default().
	Logger *slog.Logger

	// Mode for buildkitd. Empty: ModeAuto.
	Mode Mode
	// Images; empty: the pinned defaults.
	BuildkitImage         string
	BuildkitRootlessImage string
	RailpackFrontend      string
	// NamePrefix of buildkitd containers, volumes and networks. Empty: "berth-buildkit-".
	NamePrefix string
	// Labels added to every buildkitd container, volume and network (tests use this).
	Labels map[string]string
	// buildkitd resource limits. 0: DefaultBuildkitLimits; negative: unlimited.
	BuildkitMemoryBytes int64
	BuildkitNanoCPUs    int64
	BuildkitPidsLimit   int64
	// BuildConcurrency caps BuildKit solve concurrency across all orgs on this agent.
	// 0 defaults to 1; max 64.
	BuildConcurrency int

	// NetworkHook runs after a buildkitd network is created or found, before the daemon starts:
	// the agent refreshes the east-west isolation rules there. Errors are logged.
	NetworkHook func(ctx context.Context) error

	// IdleTimeout after which an unused buildkitd is stopped. Default 15m.
	IdleTimeout time.Duration
	// StartTimeout for buildkitd to answer after start. Default 60s.
	StartTimeout time.Duration

	// Git source limits; defaults from gitsrc.
	CloneTimeout      time.Duration
	CloneStallTimeout time.Duration
	MaxRepoBytes      int64
	// AllowPrivateGit lets clones reach private, CGNAT/mesh and ULA addresses (gitsrc).
	AllowPrivateGit bool
	// DialDeny is refused for clones even with AllowPrivateGit (the agent's deny list of other
	// tenants' containers).
	DialDeny func() ([]netguard.Rule, error)
	// AllowLocalGit permits file:// repo URLs. Tests only.
	AllowLocalGit bool
	// TempDir is the parent for checkouts and plan files. Empty: os.TempDir().
	TempDir string
	// StateDir keeps the node's secrets-hash key (the agent's data directory). Empty: a random
	// key per Builder, so Railpack's secret layers are rebuilt after a restart.
	StateDir string

	// NewRedactor builds the redactor for one build from the values to hide. Nil: NewRedactor.
	// internal/agent/redact can be plugged in here.
	NewRedactor func(values []string) Redactor

	// UploadStaticBundle uploads a built .site packfile to the panel when Build.static_site is
	// true and no direct S3 target is specified. Nil: static builds without S3 fail at upload.
	UploadStaticBundle func(ctx context.Context, target *agentpb.StaticBundleTarget, bundlePath, sha256 string) error
	// StaticDial limits S3 endpoints static builds may dial directly. Zero value: public only.
	StaticDial netguard.Policy
}

// DefaultBuildkitLimits are the per-daemon limits when Config leaves them 0: memory
// min(4 GiB, half the host), min(2, half the host's) CPUs (at least one), 4096 pids. Without
// them one build can fork-bomb or starve the node it shares with user containers.
func DefaultBuildkitLimits() (memBytes, nanoCPUs, pids int64) {
	memBytes = 4 << 30
	if total := hostMemBytes(); total > 0 && total/2 < memBytes {
		memBytes = total / 2
	}
	cpus := int64(runtime.NumCPU()) * 1e9 / 2
	cpus = min(max(cpus, 1e9), 2e9)
	return memBytes, cpus, 4096
}

// hostMemBytes reads MemTotal from /proc/meminfo; 0 when unknown.
func hostMemBytes() int64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[0] == "MemTotal:" {
			kb, err := strconv.ParseInt(f[1], 10, 64)
			if err != nil {
				return 0
			}
			return kb << 10
		}
	}
	return 0
}

// SetNetworkHook sets Config.NetworkHook after New (the agent creates its isolation manager
// after the builder).
func (b *Builder) SetNetworkHook(fn func(ctx context.Context) error) {
	b.daemons.mu.Lock()
	b.cfg.NetworkHook = fn
	b.daemons.mu.Unlock()
}

// Builder runs builds. It is safe for concurrent use.
type Builder struct {
	cfg     Config
	docker  *client.Client
	ownsCli bool
	log     *slog.Logger
	daemons *daemons
	slots   chan struct{}
	// sources bounds the builds that hold a checkout but no build slot yet.
	sources chan struct{}
	hashKey []byte // see secretsHash
}

// New validates cfg, applies defaults and starts the idle reaper.
func New(cfg Config) (*Builder, error) {
	if cfg.BuildConcurrency == 0 {
		cfg.BuildConcurrency = 1
	}
	if cfg.BuildConcurrency < 1 || cfg.BuildConcurrency > 64 {
		return nil, errors.New("build: concurrency must be between 1 and 64")
	}
	if cfg.Mode == "" {
		cfg.Mode = ModeAuto
	}
	switch cfg.Mode {
	case ModeAuto, ModeRootless, ModeStandard:
	default:
		return nil, fmt.Errorf("build: unknown buildkit mode %q", cfg.Mode)
	}
	if cfg.BuildkitImage == "" {
		cfg.BuildkitImage = DefaultBuildkitImage
	}
	if cfg.BuildkitRootlessImage == "" {
		cfg.BuildkitRootlessImage = DefaultBuildkitRootlessImage
	}
	if cfg.RailpackFrontend == "" {
		cfg.RailpackFrontend = DefaultRailpackFrontend
	}
	if cfg.NamePrefix == "" {
		cfg.NamePrefix = "berth-buildkit-"
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 15 * time.Minute
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = 60 * time.Second
	}
	if cfg.NewRedactor == nil {
		cfg.NewRedactor = NewRedactor
	}
	mem, cpus, pids := DefaultBuildkitLimits()
	if cfg.BuildkitMemoryBytes == 0 {
		cfg.BuildkitMemoryBytes = mem
	}
	if cfg.BuildkitNanoCPUs == 0 {
		cfg.BuildkitNanoCPUs = cpus
	}
	if cfg.BuildkitPidsLimit == 0 {
		cfg.BuildkitPidsLimit = pids
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	b := &Builder{cfg: cfg, docker: cfg.Docker, log: cfg.Logger, slots: make(chan struct{}, cfg.BuildConcurrency),
		sources: make(chan struct{}, cfg.BuildConcurrency+1)}
	if b.docker == nil {
		c, err := cfg.Engine.NewClient()
		if err != nil {
			return nil, fmt.Errorf("build: docker client: %w", err)
		}
		b.docker, b.ownsCli = c, true
	}
	if cfg.StateDir != "" {
		key, err := loadHashKey(cfg.StateDir)
		if err != nil {
			b.log.Warn("build secrets-hash key unavailable; using a temporary one", "err", err)
		}
		b.hashKey = key
	}
	if b.hashKey == nil {
		b.hashKey = make([]byte, 32)
		if _, err := rand.Read(b.hashKey); err != nil {
			return nil, err
		}
	}
	b.daemons = newDaemons(b.docker, &b.cfg, b.log)
	b.daemons.startReaper()
	return b, nil
}

// Close stops the idle reaper. Running buildkitd containers are left to the next agent process.
func (b *Builder) Close() error {
	b.daemons.close()
	if b.ownsCli {
		return b.docker.Close()
	}
	return nil
}

// ReapIdle stops idle buildkitd containers now instead of waiting for the next tick.
func (b *Builder) ReapIdle(ctx context.Context) { b.daemons.reap(ctx) }

var idRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

// previewEnv is the environment a preview build's caches are scoped to; "" for production.
func previewEnv(req *agentpb.Build) string {
	if req.GetPreview() {
		return req.GetEnvironmentId()
	}
	return ""
}

// Build clones req.repo_url at req.ref, builds it in the org's buildkitd and produces req.image.
// Build output goes to log, line-buffered and redacted. The returned error is redacted too.
func (b *Builder) Build(ctx context.Context, req *agentpb.Build, log func(chunk []byte)) (*agentpb.BuildResult, error) {
	var hide []string
	if req != nil {
		hide = append(hide, req.GetRedact()...)
		hide = append(hide, req.GetGitToken())
		if req.GetGitToken() != "" {
			hide = append(hide, gitsrc.BasicAuthUser+":"+req.GetGitToken())
			if u := req.GetGitUser(); u != "" && u != gitsrc.BasicAuthUser {
				hide = append(hide, u+":"+req.GetGitToken())
			}
		}
		for k, v := range req.GetBuildSecrets() {
			if !core.PublicLogVariable(k, v) {
				hide = append(hide, v)
			}
		}
		if p := req.GetPush(); p != nil {
			hide = append(hide, p.GetPassword())
		}
		if su := req.GetStaticUpload(); su != nil {
			hide = append(hide, su.GetToken())
			if s3t := su.GetS3(); s3t != nil {
				hide = append(hide, s3t.GetSecretKey())
			}
		}
	}
	red := b.cfg.NewRedactor(hide)
	out := newLineWriter(red, log)
	defer out.Flush()

	res, err := b.build(ctx, req, out)
	if err != nil {
		msg := string(red.Redact([]byte(gitsrc.Scrub(err.Error(), req.GetGitToken()))))
		out.Line("error: " + msg)
		return nil, &buildError{msg: msg, cause: err}
	}
	return res, nil
}

func (b *Builder) build(ctx context.Context, req *agentpb.Build, out *lineWriter) (*agentpb.BuildResult, error) {
	if req == nil {
		return nil, errors.New("build: nil request")
	}
	if !idRe.MatchString(req.GetOrgId()) {
		return nil, errors.New("build: invalid org id")
	}
	if !idRe.MatchString(req.GetProjectId()) {
		return nil, errors.New("build: invalid project id")
	}
	if req.GetPreview() && !idRe.MatchString(req.GetEnvironmentId()) {
		return nil, errors.New("build: invalid preview environment id")
	}
	if !req.GetStaticSite() && (req.GetImage() == "" || strings.ContainsAny(req.GetImage(), " \t\r\n,=")) {
		return nil, errors.New("build: invalid image name")
	}
	for k := range req.GetBuildSecrets() {
		if !envKeyRe.MatchString(k) {
			return nil, fmt.Errorf("build: invalid build secret name %q", k)
		}
	}
	for k := range req.GetBuildEnv() {
		if !envKeyRe.MatchString(k) {
			return nil, fmt.Errorf("build: invalid build env name %q", k)
		}
		if _, dup := req.GetBuildSecrets()[k]; dup {
			return nil, fmt.Errorf("build: %q is both a build secret and build env", k)
		}
	}

	if err := validPlatform(req.GetPlatform()); err != nil {
		return nil, err
	}
	worker, err := validateBuildSource(req, b.cfg.AllowLocalGit)
	if err != nil {
		return nil, err
	}
	// Held until the build slot is taken, so queued builds cannot pile up checkouts and planners.
	releaseSource, err := b.acquireSourceSlot(ctx, out)
	if err != nil {
		return nil, err
	}
	defer releaseSource()
	co, cleanup, err := b.prepareSource(ctx, req, worker, out)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	// Resolve metadata after checkout; Ref may have been a moving branch name.
	// Copy the map so callers retain their original request snapshot.
	req = proto.Clone(req).(*agentpb.Build)
	buildEnv := resolvedBuildEnv(req, co.CommitSHA)
	req.BuildEnv = buildEnv
	out.Line(fmt.Sprintf("==> commit %s %s", co.CommitSHA, co.CommitMessage))

	pf, err := readPlatformFiles(co.Root, co.Dir)
	if err != nil {
		return nil, err
	}
	switch {
	case pf.haveBerth:
		out.Line("==> berth.json found (crons, predeploy)")
	case pf.haveVercel:
		out.Line("==> vercel.json found (crons)")
	}

	if req.GetStaticSite() {
		return b.buildStatic(ctx, req, co, pf, releaseSource, out)
	}

	var sel selection
	if req.GetWorkerApp() {
		sel, err = appSelection(req, co.Dir, pf)
	} else {
		sel, err = selectBuilder(co.Root, co.Dir, req.GetDockerfilePath())
	}
	if err != nil {
		return nil, err
	}
	if worker {
		sel.Kind = KindWorker
	}
	out.Line("==> builder: " + sel.Kind)

	solve := bkclient.SolveOpt{
		LocalMounts:         map[string]fsutil.FS{},
		FrontendAttrs:       map[string]string{},
		SharedKey:           req.GetOrgId() + "/" + req.GetServiceId(),
		AllowedEntitlements: nil, // no network.host, no security.insecure
	}
	// Both frontends read "platform" from the attrs; an empty value keeps the node's own platform.
	if p := req.GetPlatform(); p != "" {
		solve.FrontendAttrs["platform"] = p
	}
	ctxFS, err := fsutil.NewFS(co.Dir)
	if err != nil {
		return nil, fmt.Errorf("build: context: %w", err)
	}
	solve.LocalMounts["context"] = ctxFS

	// Every secret reaches the build only through the session secrets provider.
	secrets := map[string][]byte{}
	for k, v := range req.GetBuildSecrets() {
		secrets[k] = []byte(v)
	}
	if req.GetWorkerApp() {
		for k, v := range buildEnv {
			secrets[k] = []byte(v)
		}
	}

	var (
		rpPlan *plan.BuildPlan
		rpEnv  map[string]string
	)
	switch sel.Kind {
	case KindDockerfile, KindWorker:
		dfFS, err := fsutil.NewFS(sel.DockerfileDir)
		if err != nil {
			return nil, fmt.Errorf("build: dockerfile dir: %w", err)
		}
		solve.LocalMounts["dockerfile"] = dfFS
		solve.Frontend = "dockerfile.v0"
		solve.FrontendAttrs["filename"] = sel.DockerfileName
		applyDockerfileBuildArgs(solve.FrontendAttrs, req, secrets, b.orgHashKey(req.GetOrgId()))
	case KindRailpack:
		// Railpack reads its configuration (RAILPACK_*) and the app's build-time variables from
		// one environment; it lists their names in the plan and the LLB mounts each from
		// the session as a secret, so non-secret build env travels the same way.
		rpEnv = map[string]string{}
		maps.Copy(rpEnv, req.GetBuildEnv())
		maps.Copy(rpEnv, req.GetBuildSecrets())
		rpPlan, err = planRailpackPlan(ctx, co.Dir, rpEnv, out)
		if err != nil {
			return nil, err
		}
		for k, v := range rpEnv {
			secrets[k] = []byte(v)
		}
	}

	solve.Session = []session.Attachable{
		secretsprovider.FromMap(secrets),
		authprovider.NewDockerAuthProvider(authprovider.DockerAuthProviderConfig{
			AuthConfigProvider: registryAuth(req.GetPush()),
		}),
	}

	// Acquire the node's CPU build slot only for the BuildKit solve/export phase so
	// network-bound git clones and planning do not stall queued builds.
	releaseSlot, err := b.acquireBuildSlot(ctx, out)
	if err != nil {
		return nil, err
	}
	defer releaseSlot()
	releaseSource()

	var bk *bkclient.Client
	var release func()
	err = runStage(ctx, out, "preparing BuildKit", func() error {
		var err error
		bk, release, err = b.daemons.acquireWithCA(ctx, pool{org: req.GetOrgId(), preview: req.GetPreview()}, pushRegistryCA(req.GetPush()), out)
		return err
	})
	if err != nil {
		return nil, err
	}
	defer release()

	push := req.GetPush()
	loadErr := make(chan error, 1)
	if push.GetServer() == "" {
		pr, pw := io.Pipe()
		solve.Exports = []bkclient.ExportEntry{{
			Type:   bkclient.ExporterDocker,
			Attrs:  map[string]string{"name": req.GetImage()},
			Output: func(map[string]string) (io.WriteCloser, error) { return pw, nil },
		}}
		go func() { loadErr <- b.loadImage(ctx, pr) }()
		defer pw.Close()
		defer pr.Close()
	} else {
		solve.Exports = []bkclient.ExportEntry{{
			Type:  bkclient.ExporterImage,
			Attrs: map[string]string{"name": req.GetImage(), "push": "true"},
		}}
		_, noCache := solve.FrontendAttrs["no-cache"]
		solve.CacheImports, solve.CacheExports = remoteRegistryCache(push, req.GetCacheRef(), noCache)
		loadErr <- nil
	}

	var workerLock string
	err = runStage(ctx, out, "building and exporting "+req.GetImage(), func() error {
		status := make(chan *bkclient.SolveStatus)
		display, err := progressui.NewDisplay(out, progressui.PlainMode)
		if err != nil {
			return err
		}
		eg, egCtx := errgroup.WithContext(ctx)
		// The frontend (or in-process Railpack LLB) runs nested in a gateway build so the image
		// config can be stamped with the org (a Dockerfile LABEL must not claim another org).
		cacheImports := gatewayCacheImports(solve.CacheImports)
		inner := gateway.SolveRequest{
			Frontend:     solve.Frontend,
			FrontendOpt:  solve.FrontendAttrs,
			CacheImports: cacheImports,
		}
		_, noCache := solve.FrontendAttrs["no-cache"]
		solve.Frontend, solve.FrontendAttrs = "", nil
		stamp := map[string]string{LabelImageOrg: req.GetOrgId()}
		eg.Go(func() error {
			_, err := bk.Build(egCtx, solve, "berth", func(ctx context.Context, c gateway.Client) (*gateway.Result, error) {
				var (
					res *gateway.Result
					err error
				)
				if rpPlan != nil {
					pbDef, imgBytes, lerr := buildRailpackLLB(ctx, rpPlan, railpackLLBOpts{
						Platform:  req.GetPlatform(),
						OrgKey:    b.orgHashKey(req.GetOrgId()),
						Env:       rpEnv,
						CacheKey:  railpackCacheKey(req.GetOrgId(), req.GetProjectId(), previewEnv(req)),
						SessionID: c.BuildOpts().SessionID,
						NoCache:   noCache,
					})
					if lerr != nil {
						return nil, lerr
					}
					res, err = c.Solve(ctx, gateway.SolveRequest{
						Definition:   pbDef,
						CacheImports: cacheImports,
					})
					if err != nil {
						return nil, err
					}
					res.AddMeta(exptypes.ExporterImageConfigKey, imgBytes)
				} else {
					res, err = c.Solve(ctx, inner)
					if err != nil {
						return nil, err
					}
				}
				if err := labelImageConfig(res, stamp); err != nil {
					return nil, err
				}
				// An editable app reports the lock its install resolved, so the panel can pin it.
				if worker || editableApp(req) {
					ref, err := res.SingleRef()
					if err != nil {
						return nil, fmt.Errorf("worker: build result: %w", err)
					}
					lock, err := ref.ReadFile(ctx, gateway.ReadRequest{Filename: "/app/bun.lock", Range: &gateway.FileRange{Length: workerbundle.MaxLockBytes + 1}})
					if err != nil {
						return nil, fmt.Errorf("worker: read generated lockfile: %w", err)
					}
					if len(lock) > workerbundle.MaxLockBytes {
						return nil, errors.New("worker: generated lockfile exceeds 1 MiB")
					}
					workerLock = string(lock)
				}
				return res, nil
			}, status)
			return err
		})
		eg.Go(func() error {
			// The display drains status until Solve closes it; its warnings are already printed.
			_, err := display.UpdateFrom(context.WithoutCancel(egCtx), status)
			return err
		})
		if err := eg.Wait(); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("build: %w", ctx.Err())
			}
			return fmt.Errorf("build: %w", err)
		}
		if err := <-loadErr; err != nil {
			return fmt.Errorf("build: load image: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out.Line("==> built " + req.GetImage())

	return &agentpb.BuildResult{
		Image:           req.GetImage(),
		CommitSha:       co.CommitSHA,
		CommitMessage:   co.CommitMessage,
		Builder:         sel.Kind,
		BerthJson:       pf.berth,
		VercelJson:      pf.vercel,
		FoundBerthJson:  pf.haveBerth,
		FoundVercelJson: pf.haveVercel,
		FilesChecked:    true,
		WorkerLockfile:  workerLock,
		Platform:        req.GetPlatform(),
	}, nil
}

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// validPlatform accepts "" (the node's own platform) or a platform the panel may ask for.
func validPlatform(p string) error {
	switch p {
	case "", "linux/amd64", "linux/arm64":
		return nil
	}
	return fmt.Errorf("build: unsupported platform %q", p)
}

// loadImage streams a docker-format tarball into the daemon's image store.
func (b *Builder) loadImage(ctx context.Context, r *io.PipeReader) error {
	res, err := b.docker.ImageLoad(ctx, r, client.ImageLoadWithQuiet(true))
	if err != nil {
		_ = r.CloseWithError(err)
		return err
	}
	defer res.Close()
	// Drain whatever is left so the exporter never blocks on a dead reader.
	defer io.Copy(io.Discard, r) //nolint:errcheck
	dec := json.NewDecoder(res)
	for {
		var m jsonstream.Message
		if err := dec.Decode(&m); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if m.Error != nil {
			return errors.New(m.Error.Message)
		}
	}
}

// registryAuth answers BuildKit's credential requests: the push registry gets the push
// credentials; everything else (base image pulls) is anonymous.
func registryAuth(push *agentpb.RegistryAuth) authprovider.AuthConfigProvider {
	return func(_ context.Context, host string, _ []string, _ authprovider.ExpireCachedAuthCheck) (types.AuthConfig, error) {
		if push == nil || push.GetServer() == "" || !sameRegistry(host, push.GetServer()) {
			return types.AuthConfig{}, nil
		}
		return types.AuthConfig{
			Username:      push.GetUsername(),
			Password:      push.GetPassword(),
			ServerAddress: push.GetServer(),
		}, nil
	}
}

func pushRegistryCA(push *agentpb.RegistryAuth) *registryCA {
	if push == nil || strings.TrimSpace(push.GetServer()) == "" || strings.TrimSpace(push.GetCaPem()) == "" {
		return nil
	}
	return &registryCA{server: push.GetServer(), caPEM: []byte(push.GetCaPem())}
}

func sameRegistry(host, server string) bool {
	norm := func(s string) string {
		s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
		s = strings.TrimSuffix(s, "/")
		if i := strings.IndexByte(s, '/'); i >= 0 {
			s = s[:i]
		}
		return strings.ToLower(s)
	}
	return norm(host) == norm(server)
}

// remoteRegistryCache configures BuildKit registry-backed layer cache import/export for ephemeral
// elastic builders, strictly restricted to the push registry host and disabled under no-cache.
func remoteRegistryCache(push *agentpb.RegistryAuth, cacheRef string, noCache bool) ([]bkclient.CacheOptionsEntry, []bkclient.CacheOptionsEntry) {
	cacheRef = strings.TrimSpace(cacheRef)
	if noCache || push == nil || push.GetServer() == "" || cacheRef == "" {
		return nil, nil
	}
	if strings.ContainsAny(cacheRef, ", \t\r\n") {
		return nil, nil
	}
	if !sameRegistry(cacheRef, push.GetServer()) {
		return nil, nil
	}
	imports := []bkclient.CacheOptionsEntry{{
		Type:  "registry",
		Attrs: map[string]string{"ref": cacheRef},
	}}
	exports := []bkclient.CacheOptionsEntry{{
		Type: "registry",
		Attrs: map[string]string{
			"ref":          cacheRef,
			"mode":         "max",
			"ignore-error": "true",
		},
	}}
	return imports, exports
}

func gatewayCacheImports(in []bkclient.CacheOptionsEntry) []gateway.CacheOptionsEntry {
	if len(in) == 0 {
		return nil
	}
	out := make([]gateway.CacheOptionsEntry, len(in))
	for i, e := range in {
		out[i] = gateway.CacheOptionsEntry{
			Type:  e.Type,
			Attrs: maps.Clone(e.Attrs),
		}
	}
	return out
}

// LabelImageOrg on every image the builder produces names the org it was built for; the agent
// runs a local berth/ image only for a container of the same org (internal/agent/docker).
const LabelImageOrg = "berth.org"

// labelImageConfig sets labels in every image config of a frontend result, overriding labels
// the build itself set. A result without an image config is refused: the image would be
// unlabelled and unusable anyway.
func labelImageConfig(res *gateway.Result, labels map[string]string) error {
	found := false
	for k, v := range res.Metadata {
		if k != exptypes.ExporterImageConfigKey && !strings.HasPrefix(k, exptypes.ExporterImageConfigKey+"/") {
			continue
		}
		var img map[string]json.RawMessage
		if err := json.Unmarshal(v, &img); err != nil {
			return fmt.Errorf("build: image config: %w", err)
		}
		var cfg map[string]json.RawMessage
		if raw, ok := img["config"]; ok && string(raw) != "null" {
			if err := json.Unmarshal(raw, &cfg); err != nil {
				return fmt.Errorf("build: image config: %w", err)
			}
		}
		if cfg == nil {
			cfg = map[string]json.RawMessage{}
		}
		existing := map[string]string{}
		if raw, ok := cfg["Labels"]; ok && string(raw) != "null" {
			if err := json.Unmarshal(raw, &existing); err != nil {
				return fmt.Errorf("build: image labels: %w", err)
			}
		}
		maps.Copy(existing, labels)
		var err error
		if cfg["Labels"], err = json.Marshal(existing); err != nil {
			return err
		}
		if img["config"], err = json.Marshal(cfg); err != nil {
			return err
		}
		if res.Metadata[k], err = json.Marshal(img); err != nil {
			return err
		}
		found = true
	}
	if !found {
		return errors.New("build: the frontend returned no image config")
	}
	return nil
}

// buildError carries a redacted message. Unwrap is deliberately absent so callers cannot reach
// the unredacted cause; Is still matches context errors.
type buildError struct {
	msg   string
	cause error
}

func (e *buildError) Error() string { return e.msg }

func (e *buildError) Is(target error) bool {
	if target == context.Canceled || target == context.DeadlineExceeded {
		return errors.Is(e.cause, target)
	}
	return false
}

// Old panels do not send deployment metadata: preserve their request semantics.
func resolvedBuildEnv(req *agentpb.Build, sha string) map[string]string {
	env := make(map[string]string, len(req.GetBuildEnv())+1)
	maps.Copy(env, req.GetBuildEnv())
	if env["BERTH"] == "1" {
		delete(env, "BERTH_GIT_COMMIT_SHA")
		if req.GetRepoUrl() != "" && sha != "" {
			env["BERTH_GIT_COMMIT_SHA"] = sha
		}
	}
	return env
}

// applyDockerfileBuildArgs populates BuildKit dockerfile.v0 build-args from BuildEnv and then
// computes the secret hashes last so a user BuildEnv key of the same name can never spoof them.
func applyDockerfileBuildArgs(attrs map[string]string, req *agentpb.Build, secrets map[string][]byte, orgKey []byte) {
	for k, v := range req.GetBuildEnv() {
		attrs["build-arg:"+k] = v
	}
	if req.GetWorkerApp() {
		setSecretHashes(attrs, orgKey, secrets)
	}
}
