// Package moeplugin supervises the optional, signed Moe executable. No engine code is linked here.
package moeplugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"github.com/evumi/berth/internal/moewire"
	"github.com/evumi/berth/internal/selfupdate"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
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
	desired                                                   *agentpb.SetMoePlugin
	cmd                                                       *exec.Cmd
	wait                                                      chan error
	listener                                                  net.Listener
	client                                                    *moewire.Client
	status                                                    core.WAFPluginStatus
	wake                                                      chan struct{}
	done                                                      chan struct{}
	inspections, timeouts, failures, dropped, blocked, logged atomic.Uint64
}

func New(ctx context.Context, c Config) *Manager {
	if c.HTTP == nil {
		c.HTTP = &http.Client{Timeout: 10 * time.Minute}
	}
	ctx, cancel := context.WithCancel(ctx)
	m := &Manager{cfg: c, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{}), status: core.WAFPluginStatus{State: "disabled"}}
	if b, err := os.ReadFile(filepath.Join(c.DataDir, "moe-plugin.json")); err == nil {
		var d agentpb.SetMoePlugin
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
func (m *Manager) Set(ctx context.Context, d *agentpb.SetMoePlugin) error {
	if d == nil {
		return errors.New("missing Moe plugin command")
	}
	if d.Enabled {
		if runtime.GOOS != "linux" || os.Geteuid() != 0 {
			return errors.New("Moe isolation requires a Linux root agent")
		}
		if !selfupdate.IsRelease(d.Version) || d.Version != m.cfg.Version {
			return errors.New("Moe plugin version must match agent")
		}
		if !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(d.Sha256) || d.CpuLimit < 1 || d.CpuLimit > 64 || d.MemoryLimitMb < 64 || d.MemoryLimitMb > 4096 {
			return errors.New("invalid Moe plugin limits or checksum")
		}
		u, err := url.Parse(d.Url)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && u.Scheme != "http" {
			return errors.New("invalid Moe plugin URL")
		}
	}
	// The panel sends the command again at every agent Hello, so at every panel restart or
	// upgrade. The same command must not restart the executor: while it restarts, fail-closed
	// script hostnames answer 503 and fail-open ones run without their rules, on every ingress
	// node at once. A crashed executor is restarted by the loop, not by this.
	m.mu.Lock()
	same := m.desired != nil && proto.Equal(m.desired, d)
	m.mu.Unlock()
	if same {
		return nil
	}
	b, err := protojson.Marshal(d)
	if err != nil {
		return err
	}
	path := filepath.Join(m.cfg.DataDir, "moe-plugin.json")
	tmp, err := selfupdate.WriteFileSync(m.cfg.DataDir, ".moe-state-*", bytes.NewReader(b), 0600, 1<<20, "")
	if err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	var copy agentpb.SetMoePlugin
	_ = protojson.Unmarshal(b, &copy)
	m.mu.Lock()
	m.desired = &copy
	m.mu.Unlock()
	m.kick()
	return nil
}

func (m *Manager) Execute(ctx context.Context, r moewire.Request) (json.RawMessage, error) {
	m.inspections.Add(1)
	m.mu.Lock()
	c := m.client
	m.mu.Unlock()
	if c == nil {
		m.failures.Add(1)
		return nil, &moewire.Error{Code: "unavailable"}
	}
	out, err := c.Execute(ctx, r)
	if err != nil {
		m.failures.Add(1)
		if ctx.Err() != nil {
			m.timeouts.Add(1)
		}
	}
	return out, err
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
	return s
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
	// While the plugin is disabled the loop sleeps until Set kicks it (nil channel): there is
	// no process to watch, and the runtime directory is removed once, not every second.
	var ticks <-chan time.Time
	cleaned := false
	crashes := 0
	retry := time.Time{}
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-m.wake:
			crashes = 0
			retry = time.Time{}
			m.stop()
		case <-ticks:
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
			if !cleaned {
				_ = os.RemoveAll(filepath.Join(m.cfg.DataDir, "moe-runtime"))
				cleaned = true
			}
			ticks = nil
			continue
		}
		ticks, cleaned = tick.C, false
		if cmd != nil {
			select {
			case <-m.wait:
				m.stop()
				crashes++
				retry = time.Now().Add(time.Second * time.Duration(1<<min(crashes, 6)))
				m.statusError("Moe process exited")
			default:
				rss := processRSS(cmd.Process.Pid)
				m.mu.Lock()
				m.status.RSSBytes = rss
				m.mu.Unlock()
				if rss > uint64(d.MemoryLimitMb)<<20 {
					m.stop()
					crashes++
					retry = time.Now().Add(time.Minute)
					m.statusError("Moe exceeded resident-memory budget")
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
func (m *Manager) start(d *agentpb.SetMoePlugin) error {
	if d.Version != m.cfg.Version {
		return errors.New("Moe version mismatch")
	}
	root := filepath.Join(m.cfg.DataDir, "moe-runtime")
	if err := os.MkdirAll(root, 0700); err != nil {
		return errors.New("create Moe runtime directory")
	}
	binary := filepath.Join(root, "berth-moe")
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
			return errors.New("invalid Moe download")
		}
		c := *m.cfg.HTTP
		c.Jar = nil
		c.CheckRedirect = func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := c.Do(r)
		if err != nil {
			return errors.New("Moe download failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return errors.New("Moe download unavailable")
		}
		tmp, err := selfupdate.WriteFileSync(root, ".moe-*", resp.Body, 0555, maxBinary, d.Sha256)
		if err != nil {
			return errors.New("Moe download checksum or size failed")
		}
		if err = os.Rename(tmp, binary); err != nil {
			_ = os.Remove(tmp)
			return errors.New("install Moe executable")
		}
	}
	socket := filepath.Join(m.cfg.DataDir, "moe.sock")
	_ = os.Remove(socket)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return errors.New("create Moe listener")
	}
	_ = os.Chmod(socket, 0600)
	f, err := ln.(*net.UnixListener).File()
	if err != nil {
		ln.Close()
		return err
	}
	cmd, cgroupCleanup, err := isolatedCommand(root, f, d)
	if err != nil {
		cgroupCleanup()
		f.Close()
		ln.Close()
		return err
	}
	err = cmd.Start()
	cgroupCleanup()
	f.Close()
	if err != nil {
		ln.Close()
		return errors.New("Moe isolation unavailable on this node")
	}
	wait := make(chan error, 1)
	go func() { wait <- cmd.Wait(); close(wait) }()
	c := moewire.NewClient(socket)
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
	var hello moewire.Hello
	for {
		if hello, err = c.Hello(ctx); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			m.stop()
			return errors.New("Moe handshake timed out")
		case <-time.After(50 * time.Millisecond):
		}
	}
	if hello.Protocol != moewire.Protocol || hello.Version != d.Version {
		m.stop()
		return errors.New("Moe version or protocol mismatch")
	}
	m.mu.Lock()
	m.client = c
	m.status = core.WAFPluginStatus{State: "running", Version: d.Version, Isolated: true}
	m.mu.Unlock()
	return nil
}
func (m *Manager) stop() {
	m.mu.Lock()
	cmd, c, ln, wait := m.cmd, m.client, m.listener, m.wait
	m.cmd = nil
	m.client = nil
	m.listener = nil
	m.wait = nil
	m.mu.Unlock()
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
