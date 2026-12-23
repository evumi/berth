package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/selfupdate"
)

// ErrRestart is returned by Run after UpdateAgent replaced the binary: the caller exits so the
// supervisor (systemd Restart=always) starts the new one, or re-executes itself.
var ErrRestart = errors.New("agent binary replaced; restarting")

// maxAgentBinary caps an UpdateAgent download.
const maxAgentBinary = 512 << 20

var sha256RE = regexp.MustCompile(`^[a-f0-9]{64}$`)

// downloadRetryDelay scales backoff between transient download retries (e.g. a brief
// ingress Traefik reload while rolling agents).
var downloadRetryDelay = time.Second

// selfUpdater handles UpdateAgent (ARCHITECTURE §19). The SHA-256 arrives over the mTLS
// stream, so the download itself needs no trust: anything else is refused by the digest.
type selfUpdater struct {
	version string
	log     *slog.Logger
	// exe returns the running binary's path (selfupdate.Executable).
	exe func() (string, error)
	// builderExe returns the berth-builder path (defaults to "berth-builder" next to exe).
	builderExe func(agentExe string) string
	// onBuilderUpdated stops an idle old berth-builder so the next build runs the new one.
	onBuilderUpdated func(ctx context.Context)
	// client downloads the binary; it trusts the system roots plus the panel CA.
	client *http.Client
	// check runs the downloaded binary's `version` (selfupdate.BinaryVersion).
	check func(ctx context.Context, bin string) (string, error)
	// restart ends the agent (Run returns ErrRestart).
	restart func()
	// dataplane reports whether a downloaded binary has the dataplane (`dataplane --protocol`).
	dataplane func(ctx context.Context, bin string) bool

	mu sync.Mutex // one update at a time
	// installed is the version swapped in, once the agent is about to restart into it. Another
	// swap would replace the kept previous binary with one that has never run.
	installed string
}

func newSelfUpdater(version string, log *slog.Logger, caPEM func() []byte, restart func()) *selfUpdater {
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if caPEM != nil {
		roots.AppendCertsFromPEM(caPEM())
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	return &selfUpdater{
		version: version, log: log, exe: selfupdate.Executable, restart: restart,
		builderExe: func(agentExe string) string {
			return filepath.Join(filepath.Dir(agentExe), "berth-builder")
		},
		client: &http.Client{Transport: tr, Timeout: 10 * time.Minute},
		check: func(ctx context.Context, bin string) (string, error) {
			return selfupdate.BinaryVersion(ctx, bin, "version")
		},
		dataplane: func(ctx context.Context, bin string) bool {
			_, err := selfupdate.BinaryVersion(ctx, bin, "dataplane", "--protocol")
			return err == nil
		},
	}
}

func validateDownload(rawURL, sha string) (*url.URL, error) {
	if !sha256RE.MatchString(sha) {
		return nil, errors.New("invalid sha256")
	}
	src, err := url.Parse(rawURL)
	if err != nil || (src.Scheme != "https" && src.Scheme != "http") || src.Host == "" || src.User != nil {
		return nil, errors.New("invalid download URL")
	}
	return src, nil
}

func (u *selfUpdater) downloadAndCheck(ctx context.Context, src *url.URL, dir, pattern, sha, wantVersion string) (string, error) {
	const maxAttempts = 4
	var resp *http.Response
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := downloadRetryDelay * time.Duration(1<<(attempt-1))
			select {
			case <-ctx.Done():
				return "", fmt.Errorf("download: %w", ctx.Err())
			case <-time.After(delay):
			}
		}
		hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, src.String(), nil)
		if err != nil {
			return "", err
		}
		r, err := u.client.Do(hreq)
		if err != nil {
			lastErr = fmt.Errorf("download: %w", err)
			if ctx.Err() != nil {
				return "", lastErr
			}
			continue
		}
		if r.StatusCode == http.StatusBadGateway || r.StatusCode == http.StatusServiceUnavailable || r.StatusCode == http.StatusGatewayTimeout {
			_ = r.Body.Close()
			lastErr = fmt.Errorf("download: %s", r.Status)
			continue
		}
		resp = r
		break
	}
	if resp == nil {
		return "", lastErr
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download: %s", resp.Status)
	}
	tmp, err := selfupdate.WriteFileSync(dir, pattern, resp.Body, 0o755, maxAgentBinary, sha)
	if err != nil {
		return "", fmt.Errorf("download: %w", err)
	}
	got, err := u.check(ctx, tmp)
	if err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("the new binary does not start: %w", err)
	}
	if got != wantVersion {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("the new binary reports version %q, want %q", got, wantVersion)
	}
	return tmp, nil
}

func installBinary(dst, tmp string) error {
	if _, err := os.Stat(dst); err == nil {
		return selfupdate.Swap(dst, tmp)
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.Rename(tmp, dst)
}

// apply downloads, verifies and swaps in the new binary (and berth-builder when provided).
// restart is false when the agent already runs that version (including a builder-only sync
// after upgrading from a pre-split monolithic agent).
func (u *selfUpdater) apply(ctx context.Context, req *agentpb.UpdateAgent) (restart bool, err error) {
	if !u.mu.TryLock() {
		return false, errors.New("an agent update is already running")
	}
	defer u.mu.Unlock()
	if u.installed != "" {
		return false, fmt.Errorf("version %s is installed and the agent is restarting", u.installed)
	}
	want := req.GetVersion()
	if _, ok := selfupdate.Parse(want); !ok {
		return false, fmt.Errorf("invalid version %q", want)
	}

	hasBuilder := req.GetBuilderUrl() != "" || req.GetBuilderSha256() != ""
	var builderURL *url.URL
	if hasBuilder {
		builderURL, err = validateDownload(req.GetBuilderUrl(), req.GetBuilderSha256())
		if err != nil {
			return false, fmt.Errorf("builder: %w", err)
		}
	}

	// Same agent version: skip replacing berth-agent; if builder is requested and missing or
	// out of date, install berth-builder in place with no agent restart.
	if want == u.version {
		if !hasBuilder {
			return false, nil
		}
		exe, err := u.exe()
		if err != nil {
			return false, fmt.Errorf("locate the agent binary: %w", err)
		}
		builderDst := u.resolveBuilderExe(exe)
		if curSum, err := selfupdate.FileSHA256(builderDst); err == nil && strings.EqualFold(curSum, req.GetBuilderSha256()) {
			return false, nil
		}
		if err := selfupdate.CheckWritable(builderDst); err != nil {
			return false, fmt.Errorf("%w; run the agent as root (the berth-agent systemd unit) or upgrade it by hand", err)
		}
		tmpBuilder, err := u.downloadAndCheck(ctx, builderURL, filepath.Dir(builderDst), ".berth-builder.new-*", req.GetBuilderSha256(), want)
		if err != nil {
			return false, fmt.Errorf("builder %w", err)
		}
		if err := installBinary(builderDst, tmpBuilder); err != nil {
			_ = os.Remove(tmpBuilder)
			return false, fmt.Errorf("install builder: %w", err)
		}
		if u.onBuilderUpdated != nil {
			u.onBuilderUpdated(ctx)
		}
		u.log.Info("berth-builder installed", "version", want, "path", builderDst)
		return false, nil
	}

	src, err := validateDownload(req.GetUrl(), req.GetSha256())
	if err != nil {
		return false, err
	}
	exe, err := u.exe()
	if err != nil {
		return false, fmt.Errorf("locate the agent binary: %w", err)
	}
	if err := selfupdate.CheckWritable(exe); err != nil {
		return false, fmt.Errorf("%w; run the agent as root (the berth-agent systemd unit) or upgrade it by hand", err)
	}

	// Stage and verify berth-builder (when supplied) before touching berth-agent so a broken
	// download leaves both binaries untouched.
	var builderDst, tmpBuilder string
	keepBuilder := false
	if hasBuilder {
		builderDst = u.resolveBuilderExe(exe)
		if err := selfupdate.CheckWritable(builderDst); err != nil {
			return false, fmt.Errorf("%w; run the agent as root (the berth-agent systemd unit) or upgrade it by hand", err)
		}
		tmpBuilder, err = u.downloadAndCheck(ctx, builderURL, filepath.Dir(builderDst), ".berth-builder.new-*", req.GetBuilderSha256(), want)
		if err != nil {
			return false, fmt.Errorf("builder %w", err)
		}
		defer func() {
			if !keepBuilder && tmpBuilder != "" {
				_ = os.Remove(tmpBuilder)
			}
		}()
	}

	tmp, err := u.downloadAndCheck(ctx, src, filepath.Dir(exe), ".berth-agent.new-*", req.GetSha256(), want)
	if err != nil {
		return false, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmp)
		}
	}()

	// A binary from before the dataplane (a rollback) forwards in-process: the dataplane hands
	// its connections back at the restart instead of keeping them.
	// Also with the forwarder off here: the dataplane's unit must go before that binary runs.
	legacy := u.dataplane != nil && !u.dataplane(ctx, tmp)
	builderExisted := false
	if tmpBuilder != "" {
		if _, statErr := os.Stat(builderDst); statErr == nil {
			builderExisted = true
		}
		if err := installBinary(builderDst, tmpBuilder); err != nil {
			return false, fmt.Errorf("install builder: %w", err)
		}
		keepBuilder = true
	}
	if err := selfupdate.Swap(exe, tmp); err != nil {
		if tmpBuilder != "" {
			if builderExisted {
				_ = selfupdate.Restore(builderDst)
			} else {
				_ = os.Remove(builderDst)
			}
		}
		return false, err
	}
	if tmpBuilder != "" && u.onBuilderUpdated != nil {
		u.onBuilderUpdated(ctx)
	}
	keep = true
	u.installed = want
	legacyTarget.Store(legacy)
	if legacy && dpCtl.Load() != nil {
		u.log.Info("the new agent binary has no dataplane: the forwarded connections move back into the agent at the restart")
	} else if legacy {
		u.log.Info("the new agent binary has no dataplane: the dataplane is stopped at the restart")
	}
	u.log.Info("agent binary replaced; restarting", "from", u.version, "to", want, "path", exe, "builder_updated", tmpBuilder != "")
	return true, nil
}

func (u *selfUpdater) resolveBuilderExe(agentExe string) string {
	p := filepath.Join(filepath.Dir(agentExe), "berth-builder")
	if u.builderExe != nil {
		if custom := u.builderExe(agentExe); custom != "" {
			p = custom
		}
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return p
}

// legacyTarget: the binary swapped in has no dataplane (releaseDataplane runs at the restart).
var legacyTarget atomic.Bool

// restartSoon restarts after the result had a moment to leave the send queue.
func (u *selfUpdater) restartSoon() {
	time.AfterFunc(time.Second, u.restart)
}
