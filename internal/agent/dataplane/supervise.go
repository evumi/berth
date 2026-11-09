package dataplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// UnitName is the dataplane's systemd unit.
const UnitName = "berth-dataplane.service"

// Supervisor modes (--dataplane).
const (
	ModeAuto    = "auto"    // systemd when the agent runs under it, else spawn
	ModeSystemd = "systemd" // a unit of its own (berth-dataplane.service)
	ModeSpawn   = "spawn"   // a detached process in a session of its own (no systemd)
)

// SocketName is the control socket in the agent's data directory.
const SocketName = "dataplane.sock"

// Supervisor keeps the dataplane process running for the agent (ARCHITECTURE §11 "Dataplane
// process"). Under systemd it is its own unit, which restarting or stopping the agent's unit
// does not touch (no PartOf/BindsTo); the agent writes the unit when the installer did not (an
// agent that self-updated from a version without it). Without systemd it is a detached child in
// a session of its own, which outlives the agent; a later agent finds it on the socket.
type Supervisor struct {
	Mode    string
	Exe     string // the berth-agent binary
	DataDir string
	Socket  string
	Log     *slog.Logger
	// UnitDir is where the unit file goes (default /etc/systemd/system).
	UnitDir string
	// Args are extra arguments of the spawned dataplane (tests: --dns-port).
	Args []string
	// Run runs systemctl (tests); nil: exec with an argv slice.
	Run func(ctx context.Context, argv ...string) ([]byte, error)

	mu      sync.Mutex
	child   *os.Process
	adopted map[int]bool // pids Adopt waits for
}

var safePath = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)

// UnitFile is the dataplane's systemd unit for exe and dataDir (the installer writes the same).
// Restart=always with a short delay: a crashed dataplane drops the connections it carried, so it
// comes back as fast as possible; the agent pushes the configuration again once it answers.
// No PartOf or BindsTo on berth-agent.service: restarting or stopping the agent leaves it alone.
func UnitFile(exe, dataDir string) string {
	return fmt.Sprintf(`# Written by the Berth agent or installer (the installer rewrites this file).
[Unit]
Description=Berth node dataplane (agent forwarder)
Documentation=https://github.com/evumi/berth
After=network-online.target docker.service
Wants=network-online.target
# Independent of berth-agent.service on purpose: an agent restart must not drop forwarded
# connections. The agent finds it on its control socket.
StartLimitIntervalSec=0

[Service]
Type=simple
ExecStart=%s dataplane --data-dir %s
# An upgrade re-executes the binary in place (same PID); a crash restarts it at once.
Restart=always
RestartSec=1
TimeoutStopSec=15
LimitNOFILE=1048576
NoNewPrivileges=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
`, exe, dataDir)
}

func (s *Supervisor) mode() string {
	switch s.Mode {
	case ModeSystemd, ModeSpawn:
		return s.Mode
	}
	if os.Getenv("INVOCATION_ID") != "" {
		if fi, err := os.Stat("/run/systemd/system"); err == nil && fi.IsDir() {
			if _, err := exec.LookPath("systemctl"); err == nil {
				return ModeSystemd
			}
		}
	}
	return ModeSpawn
}

func (s *Supervisor) log() *slog.Logger {
	if s.Log == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return s.Log
}

func (s *Supervisor) systemctl(ctx context.Context, argv ...string) error {
	run := s.Run
	if run == nil {
		run = func(ctx context.Context, argv ...string) ([]byte, error) {
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			return exec.CommandContext(ctx, "systemctl", argv...).CombinedOutput()
		}
	}
	out, err := run(ctx, argv...)
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(argv, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Ensure starts the dataplane if it is not running.
func (s *Supervisor) Ensure(ctx context.Context) error {
	if s.mode() == ModeSystemd {
		return s.ensureUnit(ctx)
	}
	return s.spawn()
}

func (s *Supervisor) unitPath() string {
	dir := s.UnitDir
	if dir == "" {
		dir = "/etc/systemd/system"
	}
	return filepath.Join(dir, UnitName)
}

func (s *Supervisor) ensureUnit(ctx context.Context) error {
	p := s.unitPath()
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		if !safePath.MatchString(s.Exe) || !safePath.MatchString(s.DataDir) {
			return fmt.Errorf("cannot write %s for %q and %q (unusual characters in the path)", UnitName, s.Exe, s.DataDir)
		}
		tmp := p + ".tmp"
		if err := os.WriteFile(tmp, []byte(UnitFile(s.Exe, s.DataDir)), 0o644); err != nil {
			return err
		}
		if err := os.Rename(tmp, p); err != nil {
			return err
		}
		s.log().Info("dataplane: wrote its systemd unit", "unit", p)
		if err := s.systemctl(ctx, "daemon-reload"); err != nil {
			return err
		}
	}
	return s.systemctl(ctx, "enable", "--now", UnitName)
}

// spawn starts a detached dataplane unless the one this agent started still runs.
func (s *Supervisor) spawn() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.child != nil && s.child.Signal(syscall.Signal(0)) == nil {
		return nil
	}
	logPath := filepath.Join(s.DataDir, "dataplane.log")
	if fi, err := os.Stat(logPath); err == nil && fi.Size() > 16<<20 {
		_ = os.Rename(logPath, logPath+".1")
	}
	// A file, not the agent's stderr: the dataplane outlives the agent, and writing to a pipe
	// whose reader is gone would end it.
	lf, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	args := append([]string{"dataplane", "--data-dir", s.DataDir, "--socket", s.Socket}, s.Args...)
	cmd := exec.Command(s.Exe, args...)
	cmd.Stdout, cmd.Stderr = lf, lf
	cmd.Env = dataplaneEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	s.child = cmd.Process
	go func() { _ = cmd.Wait() }() // reaps it if it ends while this agent runs
	s.log().Info("dataplane: started", "pid", cmd.Process.Pid, "log", logPath)
	return nil
}

// dataplaneEnv is the agent's environment without what is meant for the agent itself.
func dataplaneEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "BERTH_LISTEN_FDS=") || strings.HasPrefix(kv, "BERTH_HANDOVER_STATE=") || strings.HasPrefix(kv, "NOTIFY_SOCKET=") ||
			strings.HasPrefix(kv, "INVOCATION_ID=") || strings.HasPrefix(kv, "BERTH_JOIN_TOKEN=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// Stop stops the dataplane for good (a rollback to an agent without it): under systemd the
// unit is disabled, stopped and its file removed (the agent unit's Wants= would otherwise start
// it again at boot, with a binary that has no dataplane); otherwise pid is sent SIGTERM.
func (s *Supervisor) Stop(ctx context.Context, pid int) error {
	if s.mode() == ModeSystemd {
		if err := s.systemctl(ctx, "disable", "--now", UnitName); err != nil {
			return err
		}
		if err := os.Remove(s.unitPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return s.systemctl(ctx, "daemon-reload")
	}
	if pid <= 1 {
		return errors.New("dataplane: no process to stop")
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Signal(syscall.SIGTERM)
}

// StopInstalled is Stop for a dataplane the agent may never have started (its forwarder is
// off): under systemd only when the unit file exists, otherwise only with a pid. It reports
// whether there was anything to stop.
func (s *Supervisor) StopInstalled(ctx context.Context, pid int) (bool, error) {
	if s.mode() == ModeSystemd {
		if _, err := os.Stat(s.unitPath()); errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return true, s.Stop(ctx, pid)
	}
	if pid <= 1 {
		return false, nil
	}
	return true, s.Stop(ctx, pid)
}

// Adopt reaps pid when it is a child of this process that this process image did not start:
// a dataplane spawned before the agent's self-update, which replaced the image in place and
// so lost the Wait that reaped it (it would stay a zombie after it ended, and Ensure would
// start another). A pid that is not a child (systemd's unit, a dataplane found running) makes
// Wait return at once. Only that pid is waited for, never any child, so os/exec keeps every
// other exit status.
func (s *Supervisor) Adopt(pid int) {
	if pid <= 1 || pid == os.Getpid() {
		return
	}
	s.mu.Lock()
	if s.child != nil && s.child.Pid == pid {
		s.mu.Unlock()
		return
	}
	if s.adopted == nil {
		s.adopted = map[int]bool{}
	}
	if s.adopted[pid] {
		s.mu.Unlock()
		return
	}
	s.adopted[pid] = true
	s.mu.Unlock()
	p, err := os.FindProcess(pid)
	if err != nil {
		return
	}
	go func() {
		_, _ = p.Wait()
		s.mu.Lock()
		delete(s.adopted, pid)
		s.mu.Unlock()
	}()
}
