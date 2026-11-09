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

// selfUpdater handles UpdateAgent (ARCHITECTURE §19). The SHA-256 arrives over the mTLS
// stream, so the download itself needs no trust: anything else is refused by the digest.
type selfUpdater struct {
	version string
	log     *slog.Logger
	// exe returns the running binary's path (selfupdate.Executable).
	exe func() (string, error)
	// client downloads the binary; it trusts the system roots plus the panel CA.
	client *http.Client
	// check runs the downloaded binary's `version` (selfupdate.BinaryVersion).
	check func(ctx context.Context, bin string) (string, error)
	// restart ends the agent (Run returns ErrRestart).
	restart func()
	// dataplane reports whether a downloaded binary has the dataplane (`dataplane --protocol`).
	dataplane func(ctx context.Context, bin string) bool

	mu sync.Mutex // one update at a time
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

// apply downloads, verifies and swaps in the new binary. restart is false when the agent
// already runs that version (a retried command after the restart).
func (u *selfUpdater) apply(ctx context.Context, req *agentpb.UpdateAgent) (restart bool, err error) {
	if !u.mu.TryLock() {
		return false, errors.New("an agent update is already running")
	}
	defer u.mu.Unlock()
	want := req.GetVersion()
	if _, ok := selfupdate.Parse(want); !ok {
		return false, fmt.Errorf("invalid version %q", want)
	}
	if want == u.version {
		return false, nil
	}
	if !sha256RE.MatchString(req.GetSha256()) {
		return false, errors.New("invalid sha256")
	}
	src, err := url.Parse(req.GetUrl())
	if err != nil || (src.Scheme != "https" && src.Scheme != "http") || src.Host == "" || src.User != nil {
		return false, errors.New("invalid download URL")
	}
	exe, err := u.exe()
	if err != nil {
		return false, fmt.Errorf("locate the agent binary: %w", err)
	}
	if err := selfupdate.CheckWritable(exe); err != nil {
		return false, fmt.Errorf("%w; run the agent as root (the berth-agent systemd unit) or upgrade it by hand", err)
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, src.String(), nil)
	if err != nil {
		return false, err
	}
	resp, err := u.client.Do(hreq)
	if err != nil {
		return false, fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("download: %s", resp.Status)
	}
	tmp, err := selfupdate.WriteFileSync(filepath.Dir(exe), ".berth-agent.new-*", resp.Body, 0o755, maxAgentBinary, req.GetSha256())
	if err != nil {
		return false, fmt.Errorf("download: %w", err)
	}
	keep := false
	defer func() {
		if !keep {
			os.Remove(tmp)
		}
	}()
	got, err := u.check(ctx, tmp)
	if err != nil {
		return false, fmt.Errorf("the new binary does not start: %w", err)
	}
	if got != want {
		return false, fmt.Errorf("the new binary reports version %q, want %q", got, want)
	}
	// A binary from before the dataplane (a rollback) forwards in-process: the dataplane hands
	// its connections back at the restart instead of keeping them.
	// Also with the forwarder off here: the dataplane's unit must go before that binary runs.
	legacy := u.dataplane != nil && !u.dataplane(ctx, tmp)
	if err := selfupdate.Swap(exe, tmp); err != nil {
		return false, err
	}
	keep = true
	legacyTarget.Store(legacy)
	if legacy && dpCtl.Load() != nil {
		u.log.Info("the new agent binary has no dataplane: the forwarded connections move back into the agent at the restart")
	} else if legacy {
		u.log.Info("the new agent binary has no dataplane: the dataplane is stopped at the restart")
	}
	u.log.Info("agent binary replaced; restarting", "from", u.version, "to", want, "path", exe)
	return true, nil
}

// legacyTarget: the binary swapped in has no dataplane (releaseDataplane runs at the restart).
var legacyTarget atomic.Bool

// restartSoon restarts after the result had a moment to leave the send queue.
func (u *selfUpdater) restartSoon() {
	time.AfterFunc(time.Second, u.restart)
}
