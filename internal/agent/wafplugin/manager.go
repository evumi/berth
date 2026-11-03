// Package wafplugin supervises the optional, signed WAF executable. No engine code is linked here.
package wafplugin

import (
	"bytes"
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
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/selfupdate"
	"github.com/evumi/berth/internal/wafwire"
	"google.golang.org/protobuf/encoding/protojson"
)

const maxBinary = 64 << 20

type Config struct {
	DataDir, Version string
	HTTP             *http.Client
}
type Manager struct {
	cfg                                                       Config
	ctx                                                       context.Context
	cancel                                                    context.CancelFunc
	mu                                                        sync.Mutex
	configureMu                                               sync.Mutex
	desired                                                   *agentpb.SetWAFPlugin
	profiles                                                  []core.WAFProfile
	cmd                                                       *exec.Cmd
	wait                                                      chan error
	listener                                                  net.Listener
	client                                                    *wafwire.Client
	status                                                    core.WAFPluginStatus
	events                                                    []core.WAFEvent
	wake                                                      chan struct{}
	done                                                      chan struct{}
	inspections, timeouts, failures, dropped, blocked, logged atomic.Uint64
	blocks                                                    blockWindow           // blocks per hour for Status.Blocked24h
	runningCPU                                                atomic.Int32          // CPU limit of the currently running process, 0 when not running
	active                                                    *agentpb.SetWAFPlugin // command the currently running process was started with, nil when not running
	forceRestart                                              bool                  // set by a caller (e.g. a rejected /configure) that wants a restart regardless of whether desired changed
}

// wafPluginMaterialEqual reports whether two commands would start the identical plugin process:
// same enablement, binary version/checksum and resource limits. Incidental fields (currently
// just the download URL) are not material: a URL-only change does not need a running, healthy
// plugin restarted.
func wafPluginMaterialEqual(a, b *agentpb.SetWAFPlugin) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.GetEnabled() == b.GetEnabled() && a.GetVersion() == b.GetVersion() &&
		a.GetSha256() == b.GetSha256() && a.GetCpuLimit() == b.GetCpuLimit() &&
		a.GetMemoryLimitMb() == b.GetMemoryLimitMb()
}

// restartNeeded reports whether run() should stop the current process (if any) and let it be
// re-evaluated, clearing any pending force flag. It is deliberately conservative: a kick (Set
// re-sending an identical command after e.g. an agent reconnect, or Configure asking for a
// restart) must not tear down a healthy plugin that already matches what is desired.
func (m *Manager) restartNeeded() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	force := m.forceRestart
	m.forceRestart = false
	return force || !wafPluginMaterialEqual(m.desired, m.active)
}

// restartNow forces run() to stop and restart the plugin on its next wake, even if the desired
// command has not materially changed. Used when the process is reachable but misbehaving in a
// way a restart might fix (e.g. the plugin itself is unreachable over the local protocol) —
// never for a /configure rejection, which means the process is fine and the data was bad.
func (m *Manager) restartNow() {
	m.mu.Lock()
	m.forceRestart = true
	m.mu.Unlock()
	m.kick()
}

func New(ctx context.Context, c Config) *Manager {
	if c.HTTP == nil {
		c.HTTP = &http.Client{Timeout: 10 * time.Minute}
	}
	ctx, cancel := context.WithCancel(ctx)
	m := &Manager{cfg: c, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{}), status: core.WAFPluginStatus{State: "disabled"}}
	if b, err := os.ReadFile(filepath.Join(c.DataDir, "waf-plugin.json")); err == nil {
		var d agentpb.SetWAFPlugin
		if protojson.Unmarshal(b, &d) == nil && d.Enabled && d.Version == c.Version {
			m.desired = &d
		}
	}
	go m.run()
	m.kick()
	return m
}
func (m *Manager) Close() { m.cancel(); <-m.done }
func (m *Manager) kick() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}
func (m *Manager) Set(ctx context.Context, d *agentpb.SetWAFPlugin) error {
	if d == nil {
		return errors.New("missing WAF plugin command")
	}
	if d.Enabled {
		if runtime.GOOS != "linux" || os.Geteuid() != 0 {
			return errors.New("WAF isolation requires a Linux root agent")
		}
		if !selfupdate.IsRelease(d.Version) || d.Version != m.cfg.Version {
			return errors.New("WAF plugin version must match agent")
		}
		if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(d.Sha256) || d.CpuLimit < 1 || d.CpuLimit > 64 || d.MemoryLimitMb < 64 || d.MemoryLimitMb > 4096 {
			return errors.New("invalid WAF plugin limits or checksum")
		}
		u, err := url.Parse(d.Url)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && u.Scheme != "http" {
			return errors.New("invalid WAF plugin URL")
		}
	}
	b, err := protojson.Marshal(d)
	if err != nil {
		return err
	}
	path := filepath.Join(m.cfg.DataDir, "waf-plugin.json")
	tmp, err := selfupdate.WriteFileSync(m.cfg.DataDir, ".waf-state-*", bytes.NewReader(b), 0600, 1<<20, "")
	if err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	var copy agentpb.SetWAFPlugin
	_ = protojson.Unmarshal(b, &copy)
	m.mu.Lock()
	m.desired = &copy
	m.mu.Unlock()
	m.kick()
	return nil
}

// Profiles are bounded and replaced atomically before the corresponding edge table is published.
func (m *Manager) Configure(ctx context.Context, ps []core.WAFProfile) error {
	m.configureMu.Lock()
	defer m.configureMu.Unlock()
	if len(ps) > wafwire.MaxProfiles {
		return errors.New("too many WAF profiles")
	}
	for _, p := range ps {
		if err := p.Validate(); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.profiles = append([]core.WAFProfile(nil), ps...)
	c := m.client
	m.mu.Unlock()
	if c == nil {
		return nil
	} // The edge must keep fail-closed profiles even when no engine is running.
	var result wafwire.ConfigureResult
	err := c.Call(ctx, "/configure", wafwire.Configure{Profiles: ps}, &result)
	if err != nil {
		var se *wafwire.StatusError
		if !errors.As(err, &se) {
			// The plugin did not answer at all: it may be dead or stuck, worth a restart
			// attempt. A StatusError means it answered and rejected the request — the process
			// is fine, the data was bad, and restarting would not fix that (see run()'s wake
			// handling): never kick for that case.
			m.restartNow()
		}
		m.mu.Lock()
		m.status.RejectedProfiles = nil
		m.mu.Unlock()
		return err
	}
	m.mu.Lock()
	m.status.RejectedProfiles = result.Failed
	m.mu.Unlock()
	if len(result.Failed) > 0 {
		return fmt.Errorf("%d of %d WAF profiles rejected", len(result.Failed), len(ps))
	}
	return nil
}
func (m *Manager) Inspect(ctx context.Context, r wafwire.Request) (wafwire.Verdict, error) {
	m.inspections.Add(1)
	m.mu.Lock()
	c := m.client
	m.mu.Unlock()
	var v wafwire.Verdict
	if c == nil {
		m.failures.Add(1)
		return v, errors.New("WAF plugin unavailable")
	}
	err := c.Call(ctx, "/inspect", r, &v)
	if err != nil {
		if ctx.Err() != nil {
			m.timeouts.Add(1)
		} else {
			m.failures.Add(1)
		}
		return v, err
	}
	if v.Action != "allow" && v.Action != "log" && v.Action != "block" || len(v.Matches) > 32 {
		m.failures.Add(1)
		return wafwire.Verdict{}, errors.New("invalid WAF verdict")
	}
	if v.Action == "block" {
		m.blocked.Add(1)
		m.blocks.add(time.Now())
	}
	if v.Action == "log" {
		m.logged.Add(1)
	}
	return v, nil
}
func (m *Manager) Event(e core.WAFEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.events) >= 1000 {
		m.dropped.Add(1)
		return
	}
	m.events = append(m.events, e)
}

// eventDrainBatch bounds how many events Events drains per call (heartbeat). 700 keeps a
// worst-case marshaled batch (every bounded field at its maximum) under the panel's 1 MiB
// Receive cap with margin, while draining most of the 1000-event queue cap in one heartbeat
// instead of a tenth of it: under sustained attack, draining only 100 per heartbeat left most
// block events counted as Dropped even though they fit comfortably in the queue.
const eventDrainBatch = 700

func (m *Manager) Events() []core.WAFEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := min(len(m.events), eventDrainBatch)
	out := append([]core.WAFEvent(nil), m.events[:n]...)
	m.events = m.events[n:]
	return out
}
func (m *Manager) Status() core.WAFPluginStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.status
	s.Inspections = m.inspections.Load()
	s.Timeouts = m.timeouts.Load()
	s.Failures = m.failures.Load()
	s.Dropped = m.dropped.Load()
	s.Blocked = m.blocked.Load()
	s.Logged = m.logged.Load()
	last := m.blocks.last24h(time.Now())
	profiles := len(m.profiles)
	s.Blocked24h, s.Profiles = &last, &profiles
	return s
}

// blockWindow counts blocks per clock hour in a ring of 25 buckets, so last24h covers the
// 24 whole hours before the current one plus the current one. It is its own lock: blocks are
// counted on the request path, Status under the manager lock.
type blockWindow struct {
	mu     sync.Mutex
	hours  [25]int64 // unix hour the bucket holds, 0 = empty
	counts [25]uint64
}

func (w *blockWindow) add(now time.Time) {
	h := now.Unix() / 3600
	w.mu.Lock()
	defer w.mu.Unlock()
	i := int(h % int64(len(w.hours)))
	if w.hours[i] != h {
		w.hours[i], w.counts[i] = h, 0
	}
	w.counts[i]++
}

func (w *blockWindow) last24h(now time.Time) uint64 {
	h := now.Unix() / 3600
	w.mu.Lock()
	defer w.mu.Unlock()
	var n uint64
	for i := range w.hours {
		if w.hours[i] != 0 && w.hours[i] > h-25 && w.hours[i] <= h {
			n += w.counts[i]
		}
	}
	return n
}
func (m *Manager) statusError(s string) {
	m.mu.Lock()
	m.status.State = "failed"
	m.status.Error = s
	m.mu.Unlock()
}
func (m *Manager) run() {
	defer close(m.done)
	defer m.stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	crashes := 0
	retry := time.Time{}
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-m.wake:
			// A kick does not by itself mean the running plugin (if any) needs to go: Set
			// re-sends the persisted command on every agent Hello, and a rejected /configure
			// call used to force a restart even though the process was perfectly healthy. Only
			// tear it down when what's desired actually differs from what's running, or a
			// caller explicitly asked for a restart regardless.
			if m.restartNeeded() {
				crashes = 0
				retry = time.Time{}
				m.stop()
			}
		case <-tick.C:
		}
		m.mu.Lock()
		d := m.desired
		cmd := m.cmd
		m.mu.Unlock()
		if d == nil || !d.Enabled {
			if cmd != nil {
				m.stop()
			}
			m.mu.Lock()
			m.status = core.WAFPluginStatus{State: "disabled"}
			m.mu.Unlock()
			_ = os.RemoveAll(filepath.Join(m.cfg.DataDir, "waf-runtime"))
			continue
		}
		if cmd != nil {
			select {
			case <-m.wait:
				m.stop()
				crashes++
				retry = time.Now().Add(time.Second * time.Duration(1<<min(crashes, 6)))
				m.statusError("WAF process exited")
			default:
				rss := processRSS(cmd.Process.Pid)
				m.mu.Lock()
				m.status.RSSBytes = rss
				m.mu.Unlock()
				if rss > uint64(d.MemoryLimitMb)<<20 {
					m.stop()
					crashes++
					retry = time.Now().Add(time.Minute)
					m.statusError("WAF exceeded resident-memory budget")
				}
			}
			continue
		}
		if crashes >= 5 || time.Now().Before(retry) {
			continue
		}
		if err := m.start(d); err != nil {
			crashes++
			retry = time.Now().Add(time.Second * time.Duration(1<<min(crashes, 6)))
			m.statusError(err.Error())
		}
	}
}
func (m *Manager) start(d *agentpb.SetWAFPlugin) error {
	if d.Version != m.cfg.Version {
		return errors.New("WAF version mismatch")
	}
	root := filepath.Join(m.cfg.DataDir, "waf-runtime")
	if err := os.MkdirAll(root, 0700); err != nil {
		return errors.New("create WAF runtime directory")
	}
	binary := filepath.Join(root, "berth-waf")
	ok := false
	if f, err := os.Open(binary); err == nil {
		h := sha256.New()
		_, err = io.Copy(h, io.LimitReader(f, maxBinary+1))
		f.Close()
		ok = err == nil && hex.EncodeToString(h.Sum(nil)) == d.Sha256
	}
	if !ok {
		m.mu.Lock()
		m.status = core.WAFPluginStatus{State: "installing", Version: d.Version}
		m.mu.Unlock()
		ctx, cancel := context.WithTimeout(m.ctx, 10*time.Minute)
		defer cancel()
		r, err := http.NewRequestWithContext(ctx, "GET", d.Url, nil)
		if err != nil {
			return errors.New("invalid WAF download")
		}
		c := *m.cfg.HTTP
		c.Jar = nil
		c.CheckRedirect = func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := c.Do(r)
		if err != nil {
			return errors.New("WAF download failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return errors.New("WAF download unavailable")
		}
		tmp, err := selfupdate.WriteFileSync(root, ".waf-*", resp.Body, 0555, maxBinary, d.Sha256)
		if err != nil {
			return errors.New("WAF download checksum or size failed")
		}
		if err = os.Rename(tmp, binary); err != nil {
			_ = os.Remove(tmp)
			return errors.New("install WAF executable")
		}
	}
	socket := filepath.Join(m.cfg.DataDir, "waf.sock")
	_ = os.Remove(socket)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return errors.New("create WAF listener")
	}
	_ = os.Chmod(socket, 0600)
	f, err := ln.(*net.UnixListener).File()
	if err != nil {
		ln.Close()
		return err
	}
	cmd, cgroupCleanup, err := isolatedCommand(root, f, d)
	if err != nil {
		f.Close()
		ln.Close()
		return err
	}
	err = cmd.Start()
	f.Close()
	cgroupCleanup()
	if err != nil {
		ln.Close()
		return errors.New("WAF isolation unavailable on this node")
	}
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait(); close(wait) }()
	c := wafwire.NewClient(socket)
	defer func() {
		m.mu.Lock()
		active := m.client == c
		m.mu.Unlock()
		if !active {
			c.Close()
		}
	}()
	m.mu.Lock()
	m.cmd = cmd
	m.wait = wait
	m.listener = ln
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(m.ctx, 20*time.Second)
	defer cancel()
	var hello wafwire.Hello
	for {
		if err = c.Call(ctx, "/hello", nil, &hello); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			m.stop()
			return errors.New("WAF handshake timed out")
		case <-time.After(50 * time.Millisecond):
		}
	}
	if hello.Protocol != wafwire.Protocol || hello.Version != d.Version {
		m.stop()
		return errors.New("WAF version or protocol mismatch")
	}
	m.configureMu.Lock()
	defer m.configureMu.Unlock()
	m.mu.Lock()
	ps := append([]core.WAFProfile(nil), m.profiles...)
	m.mu.Unlock()
	var configured wafwire.ConfigureResult
	if err = c.Call(ctx, "/configure", wafwire.Configure{Profiles: ps}, &configured); err != nil {
		m.stop()
		return errors.New("WAF configuration failed")
	}
	m.mu.Lock()
	m.client = c
	m.active = d
	m.status = core.WAFPluginStatus{State: "running", Version: d.Version, Isolated: true, RejectedProfiles: configured.Failed}
	m.mu.Unlock()
	m.runningCPU.Store(d.CpuLimit)
	return nil
}

// Capacity reports how many concurrent inspections the running plugin can accept, so the edge
// can admit no more inspections at once than the engine actually has slots for. cmd/berth-waf
// sizes the engine at GOMAXPROCS*2 and isolatedCommand sets GOMAXPROCS from CpuLimit, so this
// mirrors that without an extra round trip over the wire. Zero means no plugin is running; the
// caller should keep its own default.
func (m *Manager) Capacity() int {
	cpu := int(m.runningCPU.Load())
	if cpu <= 0 {
		return 0
	}
	return min(cpu*2, 64)
}
func (m *Manager) stop() {
	m.mu.Lock()
	cmd, c, ln, wait := m.cmd, m.client, m.listener, m.wait
	m.cmd = nil
	m.client = nil
	m.listener = nil
	m.wait = nil
	m.active = nil
	m.mu.Unlock()
	m.runningCPU.Store(0)
	if c != nil {
		c.Close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if ln != nil {
		_ = ln.Close()
	}
	if wait != nil {
		select {
		case <-wait:
		case <-time.After(5 * time.Second):
		}
	}
}
func processRSS(pid int) uint64 {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "statm"))
	if err != nil {
		return 0
	}
	var size, rss uint64
	_, _ = fmt.Sscanf(string(b), "%d %d", &size, &rss)
	return rss * uint64(os.Getpagesize())
}

func (m *Manager) InspectResponse(ctx context.Context, r wafwire.Response) (wafwire.Verdict, error) {
	m.mu.Lock()
	c := m.client
	m.mu.Unlock()
	var v wafwire.Verdict
	if c == nil {
		m.failures.Add(1)
		return v, errors.New("WAF unavailable")
	}
	if err := c.Call(ctx, "/response", r, &v); err != nil {
		if ctx.Err() != nil {
			m.timeouts.Add(1)
		} else {
			m.failures.Add(1)
		}
		return v, err
	}
	if v.Action != "allow" && v.Action != "block" && v.Action != "log" || len(v.Matches) > 32 {
		return wafwire.Verdict{}, errors.New("invalid WAF verdict")
	}
	if v.Action == "block" {
		m.blocked.Add(1)
		m.blocks.add(time.Now())
	}
	if v.Action == "log" {
		m.logged.Add(1)
	}
	return v, nil
}
func (m *Manager) Release(ctx context.Context, r wafwire.Release) {
	m.mu.Lock()
	c := m.client
	m.mu.Unlock()
	if c != nil {
		_ = c.Call(ctx, "/release", r, &struct{}{})
	}
}
