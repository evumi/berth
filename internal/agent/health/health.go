// Package health runs the start-up health check of a freshly started instance.
package health

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Defaults match core.Service.Defaults so a zero field behaves like the platform default.
const (
	DefaultInterval     = 2 * time.Second
	DefaultTimeout      = 2 * time.Second
	DefaultThreshold    = 2
	DefaultStartTimeout = 120 * time.Second
)

// Start-up cadence. The first probe runs as soon as the check starts (the container was just
// started). A failed probe is retried after StartupRetry, each following gap StartupGrowth times
// longer, up to the configured interval: an app that is up within a few hundred milliseconds is
// seen at once, and one that boots for a while is probed at most once per interval after about
// ten seconds (the check lags the app by at most a quarter of its boot time, or one interval).
// A passed probe is confirmed StartupConfirm later (at most one interval), so the default
// threshold of 2 costs 200 ms instead of two intervals. The interval itself is for a backend
// that keeps failing; nothing probes faster once an instance is healthy.
const (
	StartupRetry   = 100 * time.Millisecond
	StartupConfirm = 200 * time.Millisecond
	StartupGrowth  = 1.25
)

// tcpCloseWait is how long a TCP probe waits for the peer to hang up after connecting. Docker's
// userland proxy accepts on a published port even when nothing listens in the container yet,
// then closes at once; a real server keeps the connection open (or speaks first).
const tcpCloseWait = 100 * time.Millisecond

// ContainerState reports whether a container is still running, so a crashed instance fails fast
// instead of after the whole start timeout.
type ContainerState interface {
	ContainerRunning(ctx context.Context, containerID string) (running bool, detail string, err error)
}

// ContainerRestarter is implemented by a ContainerState that can start a container again that
// exited with code 0. Such an app (a configuration saved, a first-run setup done) expects its
// supervisor to start it again, and the engine's on-failure policy does not.
type ContainerRestarter interface {
	// RestartCleanExit starts the container again when it is stopped after exit code 0 and
	// reports whether it did. A container the engine runs or restarts, or that exited with
	// another code, is left alone.
	RestartCleanExit(ctx context.Context, containerID string) (restarted bool, err error)
}

// MaxCleanExitRestarts bounds the restarts of one start-up check (CheckHealth.restart_exited);
// the panel's runtime recovery has its own budget afterwards.
const MaxCleanExitRestarts = 3

type noticeKey struct{}

// WithNotice makes Check report what it does besides probing (a restart of an exited
// container) to fn, one human line each; the dispatcher turns them into deployment log lines.
func WithNotice(ctx context.Context, fn func(string)) context.Context {
	return context.WithValue(ctx, noticeKey{}, fn)
}

// ContainerEnv is implemented by a ContainerState that can read one variable of a managed
// container's environment (the password an engine probe authenticates with).
type ContainerEnv interface {
	ContainerEnv(ctx context.Context, containerID, key string) (value string, ok bool, err error)
}

// ContainerSecrets is implemented by a ContainerState that knows the values to redact from a
// managed container's output (its secret env variables). Probe details can echo what a backend
// sent, so they are redacted with these before they leave the agent (rule 5).
type ContainerSecrets interface {
	ContainerSecrets(ctx context.Context, containerID string) ([]string, error)
}

// Checker probes backends. The zero value is usable.
type Checker struct {
	State ContainerState // optional
	// unit lets tests run with sub-second intervals; zero means time.Second.
	Unit time.Duration

	trOnce sync.Once
	tr     *http.Transport
}

func (c *Checker) httpTransport() *http.Transport {
	c.trOnce.Do(func() {
		c.tr = &http.Transport{
			Proxy:               nil, // probes go straight to the backend, never through HTTP_PROXY
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     30 * time.Second,
		}
	})
	return c.tr
}

// engineProbes are the readiness probes selected by CheckHealth.probe.
var engineProbes = map[string]func(ctx context.Context, addr string, timeout time.Duration, password string) error{
	"postgres": probePostgres,
	"mysql":    probeMySQL,
	"redis":    probeRedis,
	"mongodb":  probeMongo,
}

// nextGap returns the wait before the next probe. After a pass it is confirm; after a failure it
// is failGap, which starts at retry and grows by StartupGrowth up to interval.
func nextGap(passed bool, failGap, retry, confirm, interval time.Duration) (gap, nextFailGap time.Duration) {
	if passed {
		return min(confirm, interval), failGap
	}
	if failGap <= 0 {
		failGap = retry
	}
	gap = min(failGap, interval)
	return gap, min(time.Duration(float64(gap)*StartupGrowth), interval)
}

// Check probes req.BackendAddr until it passes HealthyThreshold times in a row or
// StartTimeoutSeconds elapse. It never returns an error for an unhealthy backend; the result
// says healthy=false with a detail instead.
func (c *Checker) Check(ctx context.Context, req *agentpb.CheckHealth) *agentpb.HealthResult {
	var password string
	res := c.check(ctx, req, &password)
	// Healthy details are fixed format strings ("healthy after N probes") containing no external
	// output, so skip ContainerSecrets Docker inspection and redactor compilation on success.
	if !res.GetHealthy() {
		res.Detail = clip(c.redactor(ctx, req, password).String(res.Detail), maxDetail)
	}
	return res
}

// maxDetail bounds a result's detail (a health command's output can be 4 KiB).
const maxDetail = 300

// clip shortens s to at most n bytes on a rune boundary. Run it after redaction only.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// redactor redacts the probe password and every secret value of the container.
func (c *Checker) redactor(ctx context.Context, req *agentpb.CheckHealth, password string) *redact.Redactor {
	vals := []string{password}
	if cs, ok := c.State.(ContainerSecrets); ok && req.GetContainerId() != "" {
		if v, err := cs.ContainerSecrets(context.WithoutCancel(ctx), req.GetContainerId()); err == nil {
			vals = append(vals, v...)
		}
	}
	return redact.New(vals)
}

func (c *Checker) check(ctx context.Context, req *agentpb.CheckHealth, pw *string) *agentpb.HealthResult {
	unit := c.Unit
	if unit == 0 {
		unit = time.Second
	}
	// scale maps a real-time default onto unit. Dividing first keeps def*unit from overflowing
	// int64 (60s * 1s in nanoseconds does).
	scale := func(def time.Duration) time.Duration {
		if unit == time.Second {
			return def
		}
		return time.Duration(float64(def) * float64(unit) / float64(time.Second))
	}
	dur := func(v int32, def time.Duration) time.Duration {
		if v <= 0 {
			return scale(def)
		}
		return time.Duration(v) * unit
	}
	interval := dur(req.GetIntervalSeconds(), DefaultInterval)
	timeout := dur(req.GetTimeoutSeconds(), DefaultTimeout)
	start := dur(req.GetStartTimeoutSeconds(), DefaultStartTimeout)
	retry, confirm := scale(StartupRetry), scale(StartupConfirm)
	threshold := int(req.GetHealthyThreshold())
	if threshold <= 0 {
		threshold = DefaultThreshold
	}
	addr := req.GetBackendAddr()
	kind := req.GetProbe()
	if kind == ProbeContainer {
		// Docker runs the check inside the container: there is no address to dial.
		if req.GetContainerId() == "" {
			return &agentpb.HealthResult{Detail: "container health check without a container"}
		}
	} else if _, _, err := net.SplitHostPort(addr); err != nil {
		return &agentpb.HealthResult{Detail: "invalid backend address"}
	}
	path := req.GetPath()
	if path != "" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	ctx, cancel := context.WithTimeout(ctx, start)
	defer cancel()
	client := &http.Client{
		Timeout: timeout,
		// 3xx counts as healthy, so never follow a redirect to somewhere else
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     c.httpTransport(),
	}

	engine := engineProbes[req.GetProbe()]
	password := ""
	if engine != nil {
		password = c.password(ctx, req)
		*pw = password
	}
	probe := func() error {
		switch {
		case engine != nil:
			return engine(ctx, addr, timeout, password)
		case kind == ProbeGRPC:
			return probeGRPC(ctx, addr, timeout, req.GetGrpcService())
		case kind == ProbeContainer:
			return c.probeContainer(ctx, req.GetContainerId(), req.GetContainerHealthRequired())
		case path == "":
			return probeTCP(ctx, addr, timeout)
		default:
			return probeHTTP(ctx, client, "http://"+addr+path, req.GetHost(), timeout)
		}
	}

	passes := 0
	last := "no probe completed"
	var failGap time.Duration
	restarts := 0
	verifiedRunning := false
	notice, _ := ctx.Value(noticeKey{}).(func(string))

	// checkRunning inspects container state and handles optional clean-exit restarts.
	// It returns (restarted, terminalResult). If terminalResult != nil, the container exited
	// and cannot be restarted.
	checkRunning := func() (bool, *agentpb.HealthResult) {
		if c.State == nil || req.GetContainerId() == "" {
			verifiedRunning = true
			return false, nil
		}
		running, detail, err := c.State.ContainerRunning(ctx, req.GetContainerId())
		if err != nil {
			return false, nil
		}
		if running {
			verifiedRunning = true
			return false, nil
		}
		if rs, ok := c.State.(ContainerRestarter); ok && req.GetRestartExited() && restarts < MaxCleanExitRestarts {
			if again, rerr := rs.RestartCleanExit(ctx, req.GetContainerId()); rerr == nil && again {
				restarts++
				passes = 0
				verifiedRunning = false
				if notice != nil {
					notice(fmt.Sprintf("Container exited (%s); restarting it (%d of %d).", detail, restarts, MaxCleanExitRestarts))
				}
				return true, nil
			} else if rerr != nil {
				detail += fmt.Sprintf(" (restart failed: %v)", rerr)
			}
		}
		if restarts > 0 {
			detail += fmt.Sprintf(" after %d restart(s)", restarts)
		}
		return false, &agentpb.HealthResult{Detail: "container is not running: " + detail}
	}

	for attempt := 1; ; attempt++ {
		err := probe()
		if err == nil {
			passes++
			last = fmt.Sprintf("passed %d/%d", passes, threshold)
			if passes >= threshold {
				if !verifiedRunning {
					restarted, terminal := checkRunning()
					if terminal != nil {
						return terminal
					}
					if restarted {
						goto sleep
					}
				}
				return &agentpb.HealthResult{Healthy: true, Detail: fmt.Sprintf("healthy after %d probes", attempt)}
			}
		} else {
			passes = 0
			// a probe cut short by the start timeout says nothing new; keep the last real reason
			if dl, _ := ctx.Deadline(); time.Now().Before(dl) || attempt == 1 {
				last = err.Error()
			}
			// Only inspect ContainerRunning after a probe fails (skips Docker inspect on
			// healthy attempt #1 while still failing fast on crashed containers).
			if _, terminal := checkRunning(); terminal != nil {
				return terminal
			}
		}
	sleep:
		var gap time.Duration
		gap, failGap = nextGap(err == nil && passes > 0, failGap, retry, confirm, interval)
		t := time.NewTimer(gap)
		select {
		case <-ctx.Done():
			t.Stop()
			return &agentpb.HealthResult{Detail: fmt.Sprintf("not healthy within %s: %s", start, last)}
		case <-t.C:
		}
	}
}

// password reads the engine probe's password from the container's environment when the
// request names a variable. Without one the probe runs unauthenticated.
func (c *Checker) password(ctx context.Context, req *agentpb.CheckHealth) string {
	key := req.GetProbePasswordEnv()
	env, ok := c.State.(ContainerEnv)
	if key == "" || !ok || req.GetContainerId() == "" {
		return ""
	}
	v, _, err := env.ContainerEnv(ctx, req.GetContainerId(), key)
	if err != nil {
		return ""
	}
	return v
}

func probeTCP(ctx context.Context, addr string, timeout time.Duration) error {
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("tcp connect: %w", stripAddr(err))
	}
	defer conn.Close()
	// An accept is not enough behind Docker's port proxy: see whether the peer hangs up.
	_ = conn.SetReadDeadline(time.Now().Add(min(tcpCloseWait, timeout)))
	var b [1]byte
	n, err := conn.Read(b[:])
	if n > 0 || err == nil {
		return nil // the server spoke first
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return nil // still open: something is listening
	}
	return errors.New("tcp connect: connection closed by the backend (is the app listening yet?)")
}

func isHostMismatchStatus(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusMisdirectedRequest
}

// probeHTTP gets url. A non-empty host is tried first as the request's Host, for apps that refuse
// a Host other than their public name; the connection still goes to the backend address in url.
// Only when the app answers with a host-mismatch status (400/404/421) is the backend address
// tried as Host, sharing one per-probe timeout across both attempts: an app that was healthy
// without the name stays healthy when the name is one it does not serve, without masking 5xx
// readiness failures. If the fallback also fails, the first attempt's status error is returned.
func probeHTTP(ctx context.Context, client *http.Client, url, host string, timeout time.Duration) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if host != "" {
		status, err := httpStatus(ctx, client, url, host)
		if err != nil {
			return err
		}
		if status >= 200 && status < 400 {
			return nil
		}
		if !isHostMismatchStatus(status) {
			return fmt.Errorf("http status %d", status)
		}
		fbStatus, fbErr := httpStatus(ctx, client, url, "")
		if fbErr == nil && fbStatus >= 200 && fbStatus < 400 {
			return nil
		}
		return fmt.Errorf("http status %d", status)
	}
	status, err := httpStatus(ctx, client, url, "")
	if err != nil {
		return err
	}
	if status >= 200 && status < 400 {
		return nil
	}
	return fmt.Errorf("http status %d", status)
}

// httpStatus does one GET and returns the status code. An empty host leaves the URL's.
func httpStatus(ctx context.Context, client *http.Client, url, host string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", core.HealthUserAgent)
	if host != "" {
		req.Host = host
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("http get: %w", stripAddr(err))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return resp.StatusCode, nil
}

// stripAddr keeps the probe detail short and stable ("connection refused").
func stripAddr(err error) error {
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Err
	}
	return err
}
