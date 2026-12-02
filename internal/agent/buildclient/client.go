// Package buildclient manages the on-demand berth-builder subprocess for berth-agent.
// It keeps BuildKit, Railpack, go-git and containerd out of the long-lived berth-agent binary:
// berth-builder starts only when a build or cache operation actually needs it, and exits on
// its own once builds finish and buildkitd containers have been reaped.
package buildclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/moby/moby/client"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/buildwire"
	"github.com/evumi/berth/internal/selfupdate"
	"github.com/evumi/berth/internal/staticbundle"
)

const headerBuilderClosing = "X-Berth-Builder-Closing"

// Config configures the out-of-process builder supervisor.
type Config struct {
	// Binary is the path to berth-builder. Empty resolves to "berth-builder" next to the
	// running berth-agent executable.
	Binary string
	// Args overrides the subcommand args passed before --listen-fd/--callback-sock (tests).
	Args []string
	// DataDir is the agent data directory; sockets live under <DataDir>/run and StateDir
	// defaults to DataDir.
	DataDir string
	// Engine configures the local Docker or Podman socket passed to berth-builder.
	Engine engine.Config
	// Docker is an optional daemon client used for zero-wake CacheUsage checks and orphan
	// buildkitd cleanup while berth-builder is not running.
	Docker *client.Client
	Logger *slog.Logger

	Mode                  buildwire.Mode
	BuildkitImage         string
	BuildkitRootlessImage string
	RailpackFrontend      string
	NamePrefix            string
	Labels                map[string]string
	BuildkitMemoryBytes   int64
	BuildkitNanoCPUs      int64
	BuildkitPidsLimit     int64
	BuildConcurrency      int
	IdleTimeout             time.Duration
	IdleGrace               time.Duration
	StartTimeout            time.Duration
	CloneTimeout            time.Duration
	CloneStallTimeout       time.Duration
	MaxRepoBytes            int64
	AllowPrivateGit         bool
	AllowLocalGit           bool
	AllowPrivateStaticDials bool
	StateDir                string
	TempDir                 string
	JSONLogs                bool

	DialDeny func() ([]netguard.Rule, error)
}

// Client implements agent.Builder, agent.CacheCleaner, agent.CacheMeter, SetNetworkHook and
// SetStaticUploader by lazily spawning berth-builder over private Unix domain sockets.
type Client struct {
	cfg Config
	log *slog.Logger

	mu             sync.Mutex
	proc           *builderProc
	starting       *startWait // non-nil while one goroutine is spawning/initializing
	seq            uint64
	gen            uint64 // incremented by StopIfIdle so an in-flight spawn of a stale binary is discarded
	tmpSockDir     string // created lazily via os.MkdirTemp when DataDir/run is unavailable or too long
	closed         bool
	networkHook    func(context.Context) error
	staticUploader func(context.Context, *agentpb.StaticBundleTarget, string, string) error

	lastActivity atomic.Int64 // UnixNano of last completed build/prune or builder exit

	verMu  sync.Mutex
	verKey versionCacheKey
	verVal string
}

type versionCacheKey struct {
	path  string
	size  int64
	mtime int64
}

type startWait struct {
	done chan struct{}
	proc *builderProc
	err  error
}

type builderProc struct {
	cmd       *exec.Cmd
	sockPath  string
	cbPath    string
	cbSrv     *http.Server
	httpCli   *http.Client
	done      chan struct{}
	waitErr   error
	exitOnce  sync.Once
	activeRPC atomic.Int64
}

// New creates an idle Client. No berth-builder process is started until needed.
func New(cfg Config) *Client {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.NamePrefix == "" {
		cfg.NamePrefix = "berth-buildkit-"
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 15 * time.Minute
	}
	if cfg.IdleGrace <= 0 {
		cfg.IdleGrace = buildwire.DefaultIdleGrace
	}
	if cfg.StateDir == "" {
		cfg.StateDir = cfg.DataDir
	}
	c := &Client{cfg: cfg, log: cfg.Logger}
	if cfg.DataDir != "" {
		c.cleanupStaleSockets()
	}
	return c
}

// SetNetworkHook registers the iptables isolation refresh hook called when berth-builder
// creates or discovers a buildkitd network.
func (c *Client) SetNetworkHook(fn func(context.Context) error) {
	c.mu.Lock()
	c.networkHook = fn
	c.mu.Unlock()
}

// SetStaticUploader registers the agent-side static site bundle uploader called by
// berth-builder after producing a .site bundle.
func (c *Client) SetStaticUploader(fn func(ctx context.Context, target *agentpb.StaticBundleTarget, bundlePath, sha256 string) error) {
	c.mu.Lock()
	c.staticUploader = fn
	c.mu.Unlock()
}

// SetDocker provides a Docker/Podman client for zero-wake CacheUsage checks and orphan
// buildkitd cleanup.
func (c *Client) SetDocker(cli *client.Client) {
	c.mu.Lock()
	c.cfg.Docker = cli
	c.mu.Unlock()
}

// BinaryPath returns the resolved path of the berth-builder executable.
func (c *Client) BinaryPath() (string, error) {
	if c.cfg.Binary != "" {
		return c.cfg.Binary, nil
	}
	exe, err := selfupdate.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(exe), "berth-builder"), nil
}

// BuilderVersion reports the version printed by `berth-builder version`, or "" when the
// binary is absent or unusable. Results are cached by (path, size, mtime).
func (c *Client) BuilderVersion(ctx context.Context) string {
	bin, err := c.BinaryPath()
	if err != nil || bin == "" {
		return ""
	}
	info, err := os.Stat(bin)
	if err != nil || info.IsDir() {
		c.verMu.Lock()
		c.verKey = versionCacheKey{}
		c.verVal = ""
		c.verMu.Unlock()
		return ""
	}
	key := versionCacheKey{path: bin, size: info.Size(), mtime: info.ModTime().UnixNano()}
	c.verMu.Lock()
	if c.verKey == key {
		v := c.verVal
		c.verMu.Unlock()
		return v
	}
	c.verMu.Unlock()

	vctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	v, err := selfupdate.BinaryVersion(vctx, bin, "version")
	if err != nil {
		return ""
	}
	c.verMu.Lock()
	c.verKey = key
	c.verVal = v
	c.verMu.Unlock()
	return v
}

// Running reports whether a berth-builder child process is currently alive.
func (c *Client) Running() bool {
	c.mu.Lock()
	p := c.proc
	c.mu.Unlock()
	if p == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// StopIfIdle shuts down a running berth-builder when no RPCs are in flight, so an updated
// berth-builder binary takes effect immediately on the next build. Any in-flight spawn of
// the previous binary is marked stale via c.gen and replaced before serving RPCs.
func (c *Client) StopIfIdle(ctx context.Context) {
	c.mu.Lock()
	c.gen++
	p := c.proc
	if p == nil || p.activeRPC.Load() > 0 {
		c.mu.Unlock()
		return
	}
	c.proc = nil
	c.mu.Unlock()
	c.stopProc(ctx, p)
}

// Close shuts down any running berth-builder and prevents new spawns.
func (c *Client) Close() {
	c.mu.Lock()
	c.closed = true
	p := c.proc
	c.proc = nil
	tmpDir := c.tmpSockDir
	c.tmpSockDir = ""
	c.mu.Unlock()
	if p != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		c.stopProc(ctx, p)
		cancel()
	}
	c.cleanupStaleSockets()
	if tmpDir != "" {
		_ = os.RemoveAll(tmpDir)
	}
}

// Build executes a Git/Worker/Static build in the on-demand berth-builder process, streaming
// log chunks back as they arrive.
func (c *Client) Build(ctx context.Context, req *agentpb.Build, logFn func(chunk []byte)) (*agentpb.BuildResult, error) {
	rawPB, err := proto.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal build request: %w", err)
	}
	bodyBytes, err := json.Marshal(buildwire.BuildRequest{BuildPB: rawPB})
	if err != nil {
		return nil, err
	}

	for attempt := 0; attempt < 2; attempt++ {
		p, err := c.acquire(ctx)
		if err != nil {
			return nil, err
		}
		res, retry, err := c.doBuild(ctx, p, bodyBytes, logFn)
		p.activeRPC.Add(-1)
		c.lastActivity.Store(time.Now().UnixNano())
		if retry && attempt == 0 {
			c.dropProc(p)
			continue
		}
		return res, err
	}
	return nil, errors.New("berth-builder unavailable")
}

func (c *Client) doBuild(ctx context.Context, p *builderProc, bodyBytes []byte, logFn func(chunk []byte)) (*agentpb.BuildResult, bool, error) {
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://builder/v1/build", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, false, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := p.httpCli.Do(hreq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, true, fmt.Errorf("berth-builder request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get(headerBuilderClosing) == "1" {
		return nil, true, errors.New("berth-builder shutting down")
	}
	if resp.StatusCode != http.StatusOK {
		var er buildwire.ErrorResponse
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&er)
		if er.Error != "" {
			return nil, false, errors.New(er.Error)
		}
		return nil, false, fmt.Errorf("berth-builder build: HTTP %d", resp.StatusCode)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64<<10), buildwire.MaxRequestBytes)
	emitted := false
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev buildwire.BuildEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			return nil, false, fmt.Errorf("berth-builder stream: %w", err)
		}
		switch ev.Type {
		case "log":
			emitted = true
			if logFn != nil && len(ev.Chunk) > 0 {
				logFn(ev.Chunk)
			}
		case "error":
			return nil, false, errors.New(ev.Error)
		case "result":
			var out agentpb.BuildResult
			if err := proto.Unmarshal(ev.ResultPB, &out); err != nil {
				return nil, false, fmt.Errorf("berth-builder result: %w", err)
			}
			return &out, false, nil
		}
	}
	if err := scanner.Err(); err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, !emitted, fmt.Errorf("berth-builder stream: %w", err)
	}
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	return nil, !emitted, errors.New("berth-builder exited before returning a build result")
}

// PruneCache prunes BuildKit cache across all org daemons via berth-builder.
func (c *Client) PruneCache(ctx context.Context, keepBytes int64) (int64, error) {
	payload, err := json.Marshal(buildwire.PruneCacheRequest{KeepBytes: keepBytes})
	if err != nil {
		return 0, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		p, err := c.acquire(ctx)
		if err != nil {
			return 0, err
		}
		var out buildwire.PruneCacheResponse
		retry, callErr := c.doJSON(ctx, p, "/v1/prune-cache", payload, &out)
		p.activeRPC.Add(-1)
		c.lastActivity.Store(time.Now().UnixNano())
		if retry && attempt == 0 {
			c.dropProc(p)
			continue
		}
		if callErr != nil {
			return 0, callErr
		}
		if out.Error != "" {
			return out.FreedBytes, errors.New(out.Error)
		}
		return out.FreedBytes, nil
	}
	return 0, errors.New("berth-builder unavailable")
}

// CacheUsage reports buildkitd cache usage. When berth-builder is not running and no
// buildkitd container is currently running, it answers directly from Docker/Podman without
// spawning berth-builder.
func (c *Client) CacheUsage(ctx context.Context) ([]buildwire.CacheUsage, error) {
	if !c.Running() {
		c.mu.Lock()
		dk := c.cfg.Docker
		prefix := c.cfg.NamePrefix
		c.mu.Unlock()
		if dk != nil {
			usage, anyRunning, err := listStoppedBuildkit(ctx, dk, prefix)
			if err == nil && !anyRunning {
				return usage, nil
			}
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		p, err := c.acquire(ctx)
		if err != nil {
			return nil, err
		}
		var out buildwire.CacheUsageResponse
		retry, callErr := c.doJSON(ctx, p, "/v1/cache-usage", []byte("{}"), &out)
		p.activeRPC.Add(-1)
		if retry && attempt == 0 {
			c.dropProc(p)
			continue
		}
		if callErr != nil {
			return nil, callErr
		}
		if out.Error != "" {
			return out.Usage, errors.New(out.Error)
		}
		return out.Usage, nil
	}
	return nil, errors.New("berth-builder unavailable")
}

// PruneTempDirs removes expired build temp directories directly in berth-agent without
// spawning berth-builder.
func (c *Client) PruneTempDirs(maxAge time.Duration) (int, int64, error) {
	return buildwire.PruneTempDirs(c.cfg.TempDir, maxAge, time.Now())
}

// TempUsage measures build temp directories directly in berth-agent without spawning
// berth-builder.
func (c *Client) TempUsage(maxAge time.Duration) (total, reclaimable int64, n int, err error) {
	return buildwire.TempUsage(c.cfg.TempDir, maxAge, time.Now())
}

// ReapOrphanBuildkit stops any running buildkitd containers older than IdleTimeout when no
// berth-builder process is alive (e.g. after a builder crash or an agent restart).
func (c *Client) ReapOrphanBuildkit(ctx context.Context) {
	if c.Running() {
		return
	}
	c.mu.Lock()
	dk := c.cfg.Docker
	prefix := c.cfg.NamePrefix
	idle := c.cfg.IdleTimeout
	c.mu.Unlock()
	if dk == nil {
		return
	}
	list, err := dk.ContainerList(ctx, client.ContainerListOptions{
		Filters: client.Filters{}.Add("label", buildwire.LabelBuildkit+"=1").Add("status", "running"),
	})
	if err != nil {
		return
	}
	for _, s := range list.Items {
		org := s.Labels[buildwire.LabelOrg]
		preview := s.Labels[buildwire.LabelPool] == "preview"
		if org == "" || !hasContainerName(s.Names, buildkitContainerName(prefix, org, preview)) {
			continue
		}
		// Re-check that no builder started while we listed containers.
		if c.Running() {
			return
		}
		info, err := dk.ContainerInspect(ctx, s.ID, client.ContainerInspectOptions{})
		if err != nil || info.Container.State == nil {
			continue
		}
		startedAt, err := time.Parse(time.RFC3339Nano, info.Container.State.StartedAt)
		if err != nil || time.Since(startedAt) <= idle {
			continue
		}
		if last := c.lastActivity.Load(); last > 0 && time.Since(time.Unix(0, last)) <= idle {
			continue
		}
		timeout := 10
		if _, err := dk.ContainerStop(ctx, s.ID, client.ContainerStopOptions{Timeout: &timeout}); err != nil {
			c.log.Warn("orphan buildkitd reap failed", "org", org, "preview", preview, "err", err)
		} else {
			c.log.Info("stopped orphan idle buildkitd", "org", org, "preview", preview)
		}
	}
}

func listStoppedBuildkit(ctx context.Context, dk *client.Client, prefix string) ([]buildwire.CacheUsage, bool, error) {
	list, err := dk.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: client.Filters{}.Add("label", buildwire.LabelBuildkit+"=1"),
	})
	if err != nil {
		return nil, false, err
	}
	var out []buildwire.CacheUsage
	for _, s := range list.Items {
		org := s.Labels[buildwire.LabelOrg]
		preview := s.Labels[buildwire.LabelPool] == "preview"
		if org == "" || !hasContainerName(s.Names, buildkitContainerName(prefix, org, preview)) {
			continue
		}
		if s.State == "running" {
			return nil, true, nil
		}
		out = append(out, buildwire.CacheUsage{Org: org, Preview: preview, Running: false})
	}
	return out, false, nil
}

func buildkitContainerName(prefix, org string, preview bool) string {
	if preview {
		return prefix + org + ".preview"
	}
	return prefix + org
}

func hasContainerName(names []string, want string) bool {
	for _, n := range names {
		if strings.TrimPrefix(n, "/") == want {
			return true
		}
	}
	return false
}

// ---- subprocess lifecycle ----

// acquire returns a live berth-builder process with its activeRPC counter already incremented
// under c.mu, preventing StopIfIdle from shutting it down between acquire and RPC dispatch.
func (c *Client) acquire(ctx context.Context) (*builderProc, error) {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, errors.New("builder client closed")
		}
		if c.proc != nil {
			select {
			case <-c.proc.done:
				c.proc = nil
			default:
				p := c.proc
				p.activeRPC.Add(1)
				c.mu.Unlock()
				return p, nil
			}
		}
		if sw := c.starting; sw != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-sw.done:
				if sw.err != nil {
					return nil, sw.err
				}
				continue
			}
		}
		sw := &startWait{done: make(chan struct{})}
		c.starting = sw
		c.seq++
		seq := c.seq
		gen := c.gen
		c.mu.Unlock()

		// Spawn with an independent background context so one caller cancelling mid-startup
		// never fails other concurrent callers waiting on sw.done.
		go func(sw *startWait, seq, gen uint64) {
			p, err := c.spawn(seq)
			c.mu.Lock()
			stale := c.closed || c.gen != gen
			sw.proc, sw.err = p, err
			if err == nil && !stale {
				c.proc = p
			}
			c.starting = nil
			c.mu.Unlock()
			close(sw.done)
			if err == nil && stale {
				shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				c.stopProc(shCtx, p)
				cancel()
			}
		}(sw, seq, gen)

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-sw.done:
			if sw.err != nil {
				return nil, sw.err
			}
			continue
		}
	}
}

func (c *Client) dropProc(p *builderProc) {
	c.mu.Lock()
	if c.proc == p {
		c.proc = nil
	}
	c.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c.stopProc(ctx, p)
	}()
}

func verifyOwnedPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("socket dir %s is not a regular directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("socket dir %s is owned by uid %d, want %d", dir, st.Uid, os.Getuid())
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	return nil
}

func (c *Client) sockDir() (string, error) {
	if c.cfg.DataDir != "" {
		dir := filepath.Join(c.cfg.DataDir, "run")
		// Unix domain socket paths are capped at 104 bytes on Darwin / 108 on Linux.
		if len(filepath.Join(dir, "builder-cb-9999999-999.sock")) < 96 {
			if fi, err := os.Lstat(dir); err == nil {
				if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
					return "", fmt.Errorf("socket dir %s is not a regular directory", dir)
				}
			} else if !os.IsNotExist(err) {
				return "", err
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return "", err
			}
			if err := verifyOwnedPrivateDir(dir); err != nil {
				return "", err
			}
			return dir, nil
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tmpSockDir != "" {
		if err := verifyOwnedPrivateDir(c.tmpSockDir); err == nil {
			return c.tmpSockDir, nil
		}
		c.tmpSockDir = ""
	}
	dir, err := os.MkdirTemp("", "berth-bld-*")
	if err != nil {
		return "", err
	}
	if err := verifyOwnedPrivateDir(dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	c.tmpSockDir = dir
	return dir, nil
}

func (c *Client) cleanupStaleSockets() {
	if c.cfg.DataDir == "" {
		return
	}
	dir := filepath.Join(c.cfg.DataDir, "run")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if (strings.HasPrefix(name, "builder-") || strings.HasPrefix(name, "builder-cb-")) && strings.HasSuffix(name, ".sock") {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// builderEnv constructs an explicit allowlisted environment for berth-builder so unrelated
// parent secrets (such as BERTH_JOIN_TOKEN or operator env vars) never enter its /proc/environ.
func builderEnv() []string {
	allow := []string{
		"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL",
		"GOMEMLIMIT", "GOGC", "GOMAXPROCS",
		"DOCKER_HOST", "CONTAINER_HOST", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
		"SSL_CERT_FILE", "SSL_CERT_DIR",
		"BERTH_GITHUB_RELEASE_MIRROR",
	}
	out := make([]string, 0, len(allow))
	hasPath := false
	for _, k := range allow {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+v)
			if k == "PATH" {
				hasPath = true
			}
		}
	}
	if !hasPath {
		out = append(out, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	return out
}

func (c *Client) spawn(seq uint64) (*builderProc, error) {
	bin, err := c.BinaryPath()
	if err != nil {
		return nil, fmt.Errorf("locate berth-builder: %w", err)
	}
	if _, err := os.Stat(bin); err != nil {
		return nil, fmt.Errorf("berth-builder binary not found at %s (install or upgrade the node agent)", bin)
	}
	dir, err := c.sockDir()
	if err != nil {
		return nil, fmt.Errorf("builder socket dir: %w", err)
	}
	pid := os.Getpid()
	sockPath := filepath.Join(dir, fmt.Sprintf("builder-%d-%d.sock", pid, seq))
	cbPath := filepath.Join(dir, fmt.Sprintf("builder-cb-%d-%d.sock", pid, seq))
	_ = os.Remove(sockPath)
	_ = os.Remove(cbPath)

	bl, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listen builder socket: %w", err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = bl.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("chmod builder socket: %w", err)
	}
	ul := bl.(*net.UnixListener)
	// Keep the socket file on disk when the parent closes its listener copy after File().
	ul.SetUnlinkOnClose(false)
	blFile, err := ul.File()
	_ = bl.Close()
	if err != nil {
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("dup builder listener fd: %w", err)
	}

	cbl, err := net.Listen("unix", cbPath)
	if err != nil {
		_ = blFile.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("listen builder callback socket: %w", err)
	}
	if err := os.Chmod(cbPath, 0o600); err != nil {
		_ = cbl.Close()
		_ = blFile.Close()
		_ = os.Remove(sockPath)
		_ = os.Remove(cbPath)
		return nil, fmt.Errorf("chmod builder callback socket: %w", err)
	}
	cbSrv := c.newCallbackServer()
	go func() {
		_ = cbSrv.Serve(cbl)
	}()

	args := append([]string(nil), c.cfg.Args...)
	if len(args) == 0 {
		args = []string{"serve"}
	}
	args = append(args, "--listen-fd", "3", "--callback-sock", cbPath)
	if c.cfg.JSONLogs {
		args = append(args, "--json-logs")
	}

	cmd := exec.Command(bin, args...)
	cmd.Env = builderEnv()
	cmd.ExtraFiles = []*os.File{blFile}
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	setParentDeathSignal(cmd)

	if err := cmd.Start(); err != nil {
		_ = blFile.Close()
		_ = cbSrv.Close()
		_ = os.Remove(sockPath)
		_ = os.Remove(cbPath)
		return nil, fmt.Errorf("start berth-builder: %w", err)
	}
	// Parent no longer needs the listener FD now that the child inherited it.
	_ = blFile.Close()

	p := &builderProc{
		cmd:      cmd,
		sockPath: sockPath,
		cbPath:   cbPath,
		cbSrv:    cbSrv,
		done:     make(chan struct{}),
		httpCli: &http.Client{
			Transport: &http.Transport{
				DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(dctx, "unix", sockPath)
				},
			},
		},
	}

	go func() {
		p.waitErr = cmd.Wait()
		_ = cbSrv.Close()
		_ = os.Remove(sockPath)
		_ = os.Remove(cbPath)
		c.lastActivity.Store(time.Now().UnixNano())
		c.mu.Lock()
		if c.proc == p {
			c.proc = nil
		}
		c.mu.Unlock()
		close(p.done)
	}()

	initCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.sendInit(initCtx, p); err != nil {
		shCtx, shCancel := context.WithTimeout(context.Background(), 5*time.Second)
		c.stopProc(shCtx, p)
		shCancel()
		return nil, fmt.Errorf("initialize berth-builder: %w", err)
	}
	c.log.Info("started on-demand berth-builder", "pid", cmd.Process.Pid)
	return p, nil
}

func (c *Client) sendInit(ctx context.Context, p *builderProc) error {
	c.mu.Lock()
	hasHook := c.networkHook != nil
	hasStatic := c.staticUploader != nil
	c.mu.Unlock()

	req := buildwire.InitRequest{
		Protocol:                buildwire.Protocol,
		EngineKind:              string(c.cfg.Engine.Kind),
		EngineSocket:            c.cfg.Engine.Socket,
		Mode:                    c.cfg.Mode,
		BuildkitImage:           c.cfg.BuildkitImage,
		BuildkitRootlessImage:   c.cfg.BuildkitRootlessImage,
		RailpackFrontend:        c.cfg.RailpackFrontend,
		NamePrefix:              c.cfg.NamePrefix,
		Labels:                  c.cfg.Labels,
		BuildkitMemoryBytes:     c.cfg.BuildkitMemoryBytes,
		BuildkitNanoCPUs:        c.cfg.BuildkitNanoCPUs,
		BuildkitPidsLimit:       c.cfg.BuildkitPidsLimit,
		BuildConcurrency:        c.cfg.BuildConcurrency,
		IdleTimeoutNS:           int64(c.cfg.IdleTimeout),
		IdleGraceNS:             int64(c.cfg.IdleGrace),
		StartTimeoutNS:          int64(c.cfg.StartTimeout),
		CloneTimeoutNS:          int64(c.cfg.CloneTimeout),
		CloneStallTimeoutNS:     int64(c.cfg.CloneStallTimeout),
		MaxRepoBytes:            c.cfg.MaxRepoBytes,
		AllowPrivateGit:         c.cfg.AllowPrivateGit,
		AllowLocalGit:           c.cfg.AllowLocalGit,
		AllowPrivateStaticDials: c.cfg.AllowPrivateStaticDials,
		StateDir:                c.cfg.StateDir,
		TempDir:                 c.cfg.TempDir,
		HasNetworkHook:          hasHook,
		HasDialDeny:             c.cfg.DialDeny != nil,
		HasStaticUploader:       hasStatic,
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	var out buildwire.InitResponse
	retry, err := c.doJSON(ctx, p, "/v1/init", payload, &out)
	if err != nil {
		if retry {
			return fmt.Errorf("builder closed during init: %w", err)
		}
		return err
	}
	if out.Protocol != buildwire.Protocol {
		return fmt.Errorf("protocol mismatch: builder=%d want=%d", out.Protocol, buildwire.Protocol)
	}
	return nil
}

func (c *Client) doJSON(ctx context.Context, p *builderProc, endpoint string, payload []byte, out any) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://builder"+endpoint, bytes.NewReader(payload))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.httpCli.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return true, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get(headerBuilderClosing) == "1" {
		return true, errors.New("berth-builder shutting down")
	}
	if resp.StatusCode != http.StatusOK {
		var er buildwire.ErrorResponse
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&er)
		if er.Error != "" {
			return false, errors.New(er.Error)
		}
		return false, fmt.Errorf("berth-builder %s: HTTP %d", endpoint, resp.StatusCode)
	}
	if out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out); err != nil {
			return false, err
		}
	}
	return false, nil
}

func (c *Client) stopProc(ctx context.Context, p *builderProc) {
	p.exitOnce.Do(func() {
		select {
		case <-p.done:
			return
		default:
		}
		reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, _ = c.doJSON(reqCtx, p, "/v1/shutdown", []byte("{}"), nil)
		cancel()
		select {
		case <-p.done:
			return
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
		}
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Signal(syscall.SIGTERM)
		}
		select {
		case <-p.done:
			return
		case <-time.After(2 * time.Second):
		}
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		<-p.done
	})
}

// ---- agent-side callback server ----

func (c *Client) newCallbackServer() *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/network-hook", c.handleNetworkHook)
	mux.HandleFunc("POST /v1/dial-deny", c.handleDialDeny)
	mux.HandleFunc("POST /v1/upload-static", c.handleUploadStatic)
	return &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
}

func (c *Client) handleNetworkHook(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	fn := c.networkHook
	c.mu.Unlock()
	if fn == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := fn(r.Context()); err != nil {
		writeJSON(w, http.StatusInternalServerError, buildwire.ErrorResponse{Error: err.Error()})
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (c *Client) handleDialDeny(w http.ResponseWriter, _ *http.Request) {
	if c.cfg.DialDeny == nil {
		writeJSON(w, http.StatusOK, buildwire.DialDenyResponse{})
		return
	}
	rules, err := c.cfg.DialDeny()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, buildwire.DialDenyResponse{Error: err.Error()})
		return
	}
	out := make([]buildwire.DialDenyRule, 0, len(rules))
	for _, r := range rules {
		out = append(out, buildwire.DialDenyRule{
			Prefix:  r.Prefix.String(),
			MinPort: r.MinPort,
			MaxPort: r.MaxPort,
		})
	}
	writeJSON(w, http.StatusOK, buildwire.DialDenyResponse{Rules: out})
}

func (c *Client) validateStaticBundlePath(rawPath string) (string, error) {
	if rawPath == "" || !filepath.IsAbs(rawPath) {
		return "", errors.New("bundle path must be absolute")
	}
	clean := filepath.Clean(rawPath)
	tempRoot := c.cfg.TempDir
	if tempRoot == "" {
		tempRoot = os.TempDir()
	}
	tempRoot = filepath.Clean(tempRoot)
	if resolvedRoot, err := filepath.EvalSymlinks(tempRoot); err == nil {
		tempRoot = resolvedRoot
	}
	parent := filepath.Dir(clean)
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", fmt.Errorf("resolve bundle directory: %w", err)
	}
	rel, err := filepath.Rel(tempRoot, resolvedParent)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "", errors.New("bundle path must reside inside build temp directory")
	}
	topSeg := strings.SplitN(rel, string(os.PathSeparator), 2)[0]
	if !strings.HasPrefix(topSeg, "berth-static-") {
		return "", errors.New("bundle path must reside inside a berth-static-* directory")
	}
	safePath := filepath.Join(resolvedParent, filepath.Base(clean))
	fi, err := os.Lstat(safePath)
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return "", errors.New("bundle path must be a regular non-symlink file")
	}
	if fi.Size() <= 0 || fi.Size() > staticbundle.MaxBundleBytes {
		return "", fmt.Errorf("bundle size %d out of bounds", fi.Size())
	}
	return safePath, nil
}

func (c *Client) handleUploadStatic(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	fn := c.staticUploader
	c.mu.Unlock()
	if fn == nil {
		writeJSON(w, http.StatusPreconditionFailed, buildwire.ErrorResponse{Error: "static uploader not configured"})
		return
	}
	var req buildwire.UploadStaticRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, buildwire.ErrorResponse{Error: err.Error()})
		return
	}
	safePath, err := c.validateStaticBundlePath(req.BundlePath)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, buildwire.ErrorResponse{Error: err.Error()})
		return
	}
	var target agentpb.StaticBundleTarget
	if err := proto.Unmarshal(req.TargetPB, &target); err != nil {
		writeJSON(w, http.StatusBadRequest, buildwire.ErrorResponse{Error: err.Error()})
		return
	}
	upCtx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	if err := fn(upCtx, &target, safePath, req.SHA256); err != nil {
		writeJSON(w, http.StatusInternalServerError, buildwire.ErrorResponse{Error: err.Error()})
		return
	}
	w.WriteHeader(http.StatusOK)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
