// Package pluginhost provides shared agent-side infrastructure for optional
// signed isolated plugins (berth-waf, berth-moe, berth-otel): verified binary
// downloads, Linux namespace/chroot/cgroup v2 process isolation, Unix socket
// setup, RSS inspection, and zero-idle-timer supervision loops.
package pluginhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/selfupdate"
)

const (
	// DefaultMaxBinaryBytes caps a downloaded plugin binary (64 MiB).
	DefaultMaxBinaryBytes int64 = 64 << 20
	// DefaultCgroupPIDsMax bounds processes+threads inside a plugin's cgroup v2.
	DefaultCgroupPIDsMax = 64
)

var (
	validPluginName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	validSHA256Hex  = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// IsolatedSpec describes an isolated plugin child process.
type IsolatedSpec struct {
	// Name is the plugin identifier (e.g. "waf", "moe", "otel").
	// Used for the cgroup name ("berth-" + Name) and default binary path ("/berth-" + Name).
	Name string
	// Root is the host directory used as the process chroot containing the plugin binary.
	Root string
	// Binary is the executable path inside Root (defaults to "/berth-" + Name).
	Binary string
	// Args overrides the default argv slice when non-empty.
	// When empty, argv defaults to ["serve", "--listen-fd", "3"] plus
	// ["--egress-fd", "4"] if EgressFile is set, followed by ExtraArgs.
	Args []string
	// ExtraArgs are appended to default arguments when Args is empty.
	ExtraArgs []string
	// ListenFile is passed to the child as FD 3 (ExtraFiles[0]). Required.
	ListenFile *os.File
	// EgressFile is optionally passed to the child as FD 4 (ExtraFiles[1]).
	EgressFile *os.File
	// CPULimit configures GOMAXPROCS (defaults to 1 when <= 0).
	CPULimit int32
	// MemoryLimitMB configures GOMEMLIMIT and cgroup memory.max (defaults to 128 when <= 0).
	MemoryLimitMB int32
	// PIDsMax configures cgroup pids.max (defaults to DefaultCgroupPIDsMax when <= 0).
	PIDsMax int
	// ExtraEnv appends additional KEY=VALUE environment entries after the standard Go runtime limits.
	ExtraEnv []string
}

func (s IsolatedSpec) normalized() (IsolatedSpec, error) {
	if !validPluginName.MatchString(s.Name) {
		return s, errors.New("invalid plugin name")
	}
	if s.Root == "" {
		return s, errors.New("missing plugin chroot directory")
	}
	if s.ListenFile == nil {
		return s, errors.New("missing plugin listen file descriptor")
	}
	if s.Binary == "" {
		s.Binary = "/berth-" + s.Name
	}
	if s.CPULimit <= 0 {
		s.CPULimit = 1
	}
	if s.MemoryLimitMB <= 0 {
		s.MemoryLimitMB = 128
	}
	if s.PIDsMax <= 0 {
		s.PIDsMax = DefaultCgroupPIDsMax
	}
	return s, nil
}

func (s IsolatedSpec) commandArgs() []string {
	if len(s.Args) > 0 {
		return append([]string(nil), s.Args...)
	}
	args := []string{"serve", "--listen-fd", "3"}
	if s.EgressFile != nil {
		args = append(args, "--egress-fd", "4")
	}
	if len(s.ExtraArgs) > 0 {
		args = append(args, s.ExtraArgs...)
	}
	return args
}

func (s IsolatedSpec) commandEnv() []string {
	env := []string{
		"GOMAXPROCS=" + strconv.Itoa(int(s.CPULimit)),
		"GOMEMLIMIT=" + strconv.Itoa(int(s.MemoryLimitMB)) + "MiB",
		"GODEBUG=madvdontneed=1",
	}
	if len(s.ExtraEnv) > 0 {
		env = append(env, s.ExtraEnv...)
	}
	return env
}

func (s IsolatedSpec) extraFiles() []*os.File {
	if s.EgressFile != nil {
		return []*os.File{s.ListenFile, s.EgressFile}
	}
	return []*os.File{s.ListenFile}
}

// StartIsolated builds and starts an isolated plugin child process.
// It always releases any cgroup directory FD before returning. It does NOT close
// spec.ListenFile or spec.EgressFile; callers should close their copies after
// StartIsolated returns.
func StartIsolated(spec IsolatedSpec) (*exec.Cmd, error) {
	cmd, cleanup, err := BuildIsolatedCommand(spec)
	if err != nil {
		cleanup()
		return nil, err
	}
	err = cmd.Start()
	cleanup()
	if err != nil {
		return nil, fmt.Errorf("%s isolation unavailable on this node: %w", spec.Name, err)
	}
	return cmd, nil
}

// VerifyFileSHA256 reports whether path exists, fits within maxBytes, and matches
// wantSHA256 (64 lowercase hex characters).
func VerifyFileSHA256(path, wantSHA256 string, maxBytes int64) bool {
	if !validSHA256Hex.MatchString(wantSHA256) {
		return false
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBinaryBytes
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxBytes+1))
	if err != nil || n > maxBytes {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == wantSHA256
}

// DownloadBinary downloads rawURL to destPath if destPath does not already match
// wantSHA256. Redirects and cookies are disabled, body size is capped at maxBytes
// (default 64 MiB), SHA-256 is verified during atomic write, and the file is
// installed with mode 0555.
func DownloadBinary(ctx context.Context, client *http.Client, rawURL, destPath, wantSHA256 string, maxBytes int64) error {
	if !validSHA256Hex.MatchString(wantSHA256) {
		return errors.New("invalid plugin SHA-256 digest")
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("invalid plugin download URL")
	}
	if destPath == "" {
		return errors.New("missing plugin destination path")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBinaryBytes
	}
	if VerifyFileSHA256(destPath, wantSHA256, maxBytes) {
		return nil
	}
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create plugin directory: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("build plugin download request: %w", err)
	}
	var c http.Client
	if client != nil {
		c = *client
	} else {
		c.Timeout = 10 * time.Minute
	}
	c.Jar = nil
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("plugin download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("plugin download unavailable: HTTP %d", resp.StatusCode)
	}
	tmp, err := selfupdate.WriteFileSync(dir, ".plugin-*", resp.Body, 0o555, maxBytes, wantSHA256)
	if err != nil {
		return fmt.Errorf("plugin download checksum or size failed: %w", err)
	}
	if err := os.Rename(tmp, destPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("install plugin executable: %w", err)
	}
	return nil
}

// ListenUnix creates a 0600 Unix domain socket at path (removing any stale socket
// first) and returns both the listener and its dup'd *os.File suitable for
// passing via IsolatedSpec.ListenFile or EgressFile.
func ListenUnix(path string) (*net.UnixListener, *os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, nil, err
	}
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, nil, err
	}
	_ = os.Chmod(path, 0o600)
	uln, ok := ln.(*net.UnixListener)
	if !ok {
		_ = ln.Close()
		return nil, nil, errors.New("unexpected listener type")
	}
	f, err := uln.File()
	if err != nil {
		_ = uln.Close()
		return nil, nil, err
	}
	return uln, f, nil
}

// ValidatePluginCommand validates standard Set*Plugin parameters on an agent.
func ValidatePluginCommand(name, version, agentVersion, sha256Hex, rawURL string, cpuLimit, memoryLimitMB int32) error {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return fmt.Errorf("%s isolation requires a Linux root agent", name)
	}
	if !selfupdate.IsRelease(version) || version != agentVersion {
		return fmt.Errorf("%s plugin version must match agent", name)
	}
	if !validSHA256Hex.MatchString(sha256Hex) || cpuLimit < 1 || cpuLimit > 64 || memoryLimitMB < 64 || memoryLimitMB > 4096 {
		return fmt.Errorf("invalid %s plugin limits or checksum", name)
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("invalid %s plugin URL", name)
	}
	return nil
}

// ProcessRSS returns the resident set size in bytes of pid from /proc/<pid>/statm,
// or 0 if unavailable (for example on non-Linux hosts or after process exit).
func ProcessRSS(pid int) uint64 {
	if pid <= 0 {
		return 0
	}
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "statm"))
	if err != nil {
		return 0
	}
	var size, rss uint64
	if _, err := fmt.Sscanf(string(b), "%d %d", &size, &rss); err != nil {
		return 0
	}
	return rss * uint64(os.Getpagesize())
}
