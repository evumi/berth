package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	sandboxStartupFile = ".startup"
	// sandboxStopGrace is how long a stop waits for the startup process tree after SIGTERM, so a
	// program such as SQLite can close its files before the container goes away.
	sandboxStopGrace = 20 * time.Second

	sandboxMaxStartupArgv = 256

	procStatusBackoff = "backoff"
)

// startupTimings are the supervisor's waits; tests shorten them.
type startupTimings struct {
	backoffBase time.Duration
	backoffMax  time.Duration
	// stable is how long a run must last for the next failure to start again at backoffBase.
	stable      time.Duration
	poll        time.Duration // exec state while the output stream is attached
	adoptedPoll time.Duration // exec state of a process started by an earlier agent
	scanPoll    time.Duration // in-container scan, when the engine no longer knows the exec
}

var defaultStartupTimings = startupTimings{
	backoffBase: time.Second,
	backoffMax:  time.Minute,
	stable:      time.Minute,
	poll:        15 * time.Second,
	adoptedPoll: 2 * time.Second,
	scanPoll:    15 * time.Second,
}

// Fixed constant in-container script (no user input in its text): exit 0 when a live process
// carries _BERTH_PROC_ID=<tag>, 3 when none does.
const sandboxProcAliveScript = `
tag="$1"
[ -n "$tag" ] || exit 3
for p in /proc/[0-9]*; do
  pid="${p#/proc/}"
  [ "$pid" = "1" ] || [ "$pid" = "$$" ] && continue
  if tr '\0' '\n' < "$p/environ" 2>/dev/null | grep -Fxq "_BERTH_PROC_ID=$tag"; then
    exit 0
  fi
done
exit 3
`

// Fixed constant in-container script: SIGTERM every process carrying the tag and its descendants,
// then wait up to <seconds> for all of them to be gone. Zombies count as gone: PID 1 may reap
// them late. Processes that appear while waiting are signalled once as well.
const sandboxStopProcScript = `
tag="$1"; limit="$2"
[ -n "$tag" ] && [ -n "$limit" ] || exit 0
me="$$"
known=""
deadline=$(( $(date +%s) + limit ))
while :; do
  live=""
  for p in /proc/[0-9]*; do
    pid="${p#/proc/}"
    [ "$pid" = "1" ] || [ "$pid" = "$me" ] && continue
    { read -r stat_line < "$p/stat"; } 2>/dev/null || continue
    rest="${stat_line##*) }"
    set -- $rest
    [ "$1" = "Z" ] && continue
    case " $known " in *" $pid "*) live="$live $pid"; continue ;; esac
    if tr '\0' '\n' < "$p/environ" 2>/dev/null | grep -Fxq "_BERTH_PROC_ID=$tag"; then
      live="$live $pid"
    fi
  done
  changed=1
  while [ "$changed" = "1" ]; do
    changed=0
    for p in /proc/[0-9]*; do
      pid="${p#/proc/}"
      [ "$pid" = "1" ] || [ "$pid" = "$me" ] && continue
      case " $live " in *" $pid "*) continue ;; esac
      { read -r stat_line < "$p/stat"; } 2>/dev/null || continue
      rest="${stat_line##*) }"
      set -- $rest
      [ "$1" = "Z" ] && continue
      case " $live " in
        *" $2 "*|*" $3 "*) live="$live $pid"; changed=1 ;;
      esac
    done
  done
  [ -n "$live" ] || exit 0
  for pid in $live; do
    case " $known " in *" $pid "*) continue ;; esac
    known="$known $pid"
    kill -TERM "$pid" 2>/dev/null || true
  done
  [ "$(date +%s)" -lt "$deadline" ] || exit 3
  sleep 0.2 2>/dev/null || sleep 1
done
`

// startupState is what survives an agent restart. It lives in a root-only 0600 file next to the
// sandbox's other state because relaunching needs the env values.
type startupState struct {
	OrgID       string            `json:"org_id"`
	ContainerID string            `json:"container_id"`
	Argv        []string          `json:"argv"`
	Cwd         string            `json:"cwd"`
	Env         map[string]string `json:"env,omitempty"`
	Restart     string            `json:"restart"`

	ExecID    string    `json:"exec_id,omitempty"`
	Attached  bool      `json:"attached,omitempty"` // the exec was started, not only created
	Killed    bool      `json:"killed,omitempty"`   // stopped through the process API: stay down
	Finished  bool      `json:"finished,omitempty"` // exited and the policy does not restart it
	Restarts  int32     `json:"restarts,omitempty"`
	StartedAt time.Time `json:"started_at,omitzero"`
	ExitedAt  time.Time `json:"exited_at,omitzero"`
	ExitCode  int32     `json:"exit_code,omitempty"`
}

// sandboxStartup supervises the startup process of one running sandbox container. It is listed
// as the managed process core.SandboxStartupProcessID.
type sandboxStartup struct {
	r         *Runtime
	sandboxID string
	proc      *sandboxManagedProc
	timings   startupTimings

	cancel context.CancelFunc
	done   chan struct{}
	killed chan struct{} // closed by kill

	mu       sync.Mutex
	st       startupState
	detached bool // the supervisor no longer owns the state file
}

func startupProcTag(sandboxID string) string { return "sbxstartup_" + sandboxID }

func validateStartup(s *agentpb.SandboxStartup) error {
	if s == nil {
		return nil
	}
	if len(s.GetArgv()) == 0 || len(s.GetArgv()) > sandboxMaxStartupArgv || s.GetArgv()[0] == "" {
		return invalid("startup argv is invalid")
	}
	for _, a := range s.GetArgv() {
		if len(a) > sandboxMaxArgLen || strings.ContainsRune(a, 0) {
			return invalid("startup argv element is not allowed")
		}
	}
	if c := s.GetCwd(); c != "" && (!path.IsAbs(c) || path.Clean(c) != c || strings.ContainsRune(c, 0)) {
		return invalid("startup cwd must be a clean absolute path")
	}
	for k := range s.GetEnv() {
		if !envKeyRE.MatchString(k) {
			return invalid("startup env key %q", k)
		}
	}
	switch core.SandboxRestartPolicy(s.GetRestart()) {
	case core.SandboxRestartNever, core.SandboxRestartOnFailure, core.SandboxRestartAlways:
		return nil
	}
	return invalid("startup restart policy %q", s.GetRestart())
}

// ensureSandboxStartup makes sure the startup process of a freshly created or already running
// container is supervised exactly once. The caller holds the sandbox lock.
func (r *Runtime) ensureSandboxStartup(sandboxID, orgID, containerID string, spec *agentpb.SandboxStartup) error {
	if spec == nil {
		return nil
	}
	if r.superviseSaved(sandboxID, orgID, containerID) {
		return nil
	}
	if err := r.rememberSandboxSecrets(sandboxID, sandboxSecretsFromEnvMap(spec.GetEnv())); err != nil {
		return err
	}
	cwd := spec.GetCwd()
	if cwd == "" {
		cwd = SandboxHomeDir
	}
	s := r.newSandboxStartup(sandboxID, startupState{
		OrgID: orgID, ContainerID: containerID, Argv: slices.Clone(spec.GetArgv()), Cwd: cwd,
		Env: maps.Clone(spec.GetEnv()), Restart: spec.GetRestart(),
	})
	if err := os.MkdirAll(filepath.Join(r.checkpointBaseDir(), sandboxID), 0o700); err != nil {
		return fmt.Errorf("prepare sandbox state dir: %w", err)
	}
	if err := s.save(); err != nil {
		return fmt.Errorf("save sandbox startup state: %w", err)
	}
	r.superviseStartup(s)
	return nil
}

// superviseSaved resumes supervision from the state file when it belongs to containerID, and
// reports whether the container's startup process is supervised.
func (r *Runtime) superviseSaved(sandboxID, orgID, containerID string) bool {
	r.sbxProcsMu.Lock()
	cur := r.sbxStartups[sandboxID]
	r.sbxProcsMu.Unlock()
	if cur != nil && cur.containerID() == containerID {
		return true
	}
	st, ok := r.loadStartupState(sandboxID)
	if !ok || st.OrgID != orgID || st.ContainerID != containerID {
		return false
	}
	r.superviseStartup(r.newSandboxStartup(sandboxID, st))
	return true
}

// RestoreSandboxStartup resumes supervision of a sandbox that is already running: after an agent
// restart, a failed pause or stop, or a memory resume. It starts nothing that still runs.
func (r *Runtime) RestoreSandboxStartup(ctx context.Context, sandboxID, orgID string) {
	if !sandboxIDRE.MatchString(sandboxID) {
		return
	}
	r.sbxProcsMu.Lock()
	supervised := r.sbxStartups[sandboxID] != nil
	r.sbxProcsMu.Unlock()
	if supervised {
		return
	}
	unlock := r.locks.lock("sbx:" + sandboxID)
	defer unlock()
	r.restoreSandboxStartupLocked(ctx, sandboxID, orgID)
}

// relaunchSandboxStartupLocked starts the process again after a stop that ended it but could not
// remove the container. A process that had already finished stays down.
func (r *Runtime) relaunchSandboxStartupLocked(sandboxID, orgID string) {
	st, ok := r.loadStartupState(sandboxID)
	if !ok || st.OrgID != orgID {
		return
	}
	st.Attached = false
	r.superviseStartup(r.newSandboxStartup(sandboxID, st))
}

func (r *Runtime) restoreSandboxStartupLocked(ctx context.Context, sandboxID, orgID string) {
	st, ok := r.loadStartupState(sandboxID)
	if !ok || st.OrgID != orgID {
		return
	}
	ins, err := r.runningSandboxContainer(ctx, sandboxID, orgID)
	if err != nil {
		return
	}
	if st.ContainerID != ins.ID {
		// Podman gives a restored container a new ID.
		st.ContainerID = ins.ID
		st.ExecID = ""
		s := r.newSandboxStartup(sandboxID, st)
		if err := s.save(); err != nil && r.log != nil {
			r.log.Warn("save sandbox startup state", "sandbox", sandboxID, "err", err)
		}
		r.superviseStartup(s)
		return
	}
	r.superviseSaved(sandboxID, orgID, ins.ID)
}

func (r *Runtime) newSandboxStartup(sandboxID string, st startupState) *sandboxStartup {
	timings := r.sbxStartupTimes
	if timings == (startupTimings{}) {
		timings = defaultStartupTimings
	}
	s := &sandboxStartup{
		r: r, sandboxID: sandboxID, timings: timings, st: st,
		done: make(chan struct{}), killed: make(chan struct{}),
	}
	s.proc = &sandboxManagedProc{
		id: core.SandboxStartupProcessID, orgID: st.OrgID, sandboxID: sandboxID, containerID: st.ContainerID,
		procTag: startupProcTag(sandboxID), cli: r.cli, ring: newProcRingBuffer(sandboxProcLogRingBytes),
		status: "running", startedAt: st.StartedAt, exitedAt: st.ExitedAt, exitCode: st.ExitCode,
		restarts: st.Restarts, sup: s, closed: true,
	}
	if s.proc.startedAt.IsZero() {
		s.proc.startedAt = r.nowTime()
	}
	return s
}

func (r *Runtime) superviseStartup(s *sandboxStartup) {
	r.sbxProcsMu.Lock()
	old := r.sbxStartups[s.sandboxID]
	if r.sbxStartups == nil {
		r.sbxStartups = map[string]*sandboxStartup{}
	}
	if r.sbxProcs == nil {
		r.sbxProcs = map[string]map[string]*sandboxManagedProc{}
	}
	if r.sbxProcs[s.sandboxID] == nil {
		r.sbxProcs[s.sandboxID] = map[string]*sandboxManagedProc{}
	}
	r.sbxStartups[s.sandboxID] = s
	r.sbxProcs[s.sandboxID][s.proc.id] = s.proc
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	r.sbxProcsMu.Unlock()
	if old != nil {
		old.detach()
	}
	go s.run(ctx)
}

// detachSandboxStartup ends supervision without touching the process or its state file.
func (r *Runtime) detachSandboxStartup(sandboxID string) {
	r.sbxProcsMu.Lock()
	s := r.sbxStartups[sandboxID]
	delete(r.sbxStartups, sandboxID)
	if s != nil && r.sbxProcs[sandboxID][s.proc.id] == s.proc {
		delete(r.sbxProcs[sandboxID], s.proc.id)
	}
	r.sbxProcsMu.Unlock()
	if s != nil {
		s.detach()
	}
}

// stopSandboxStartup asks the startup process tree to exit and waits for it, so the container can
// be removed without losing writes. A tree that outlives the grace period is removed with it.
func (r *Runtime) stopSandboxStartup(ctx context.Context, sandboxID, containerID string) {
	if _, ok := r.loadStartupState(sandboxID); !ok {
		return
	}
	r.detachSandboxStartup(sandboxID)
	sctx, cancel := context.WithTimeout(ctx, sandboxStopGrace+5*time.Second)
	defer cancel()
	_, code, err := execIO(sctx, r.cli, containerID, SandboxUser, []string{
		"/bin/sh", "-c", sandboxStopProcScript, "--", startupProcTag(sandboxID), strconv.Itoa(int(sandboxStopGrace / time.Second)),
	}, nil, 4<<10)
	if (err != nil || code != 0) && r.log != nil {
		r.log.Warn("sandbox startup process did not exit before the stop", "sandbox", sandboxID, "exit_code", code, "err", err)
	}
}

func (r *Runtime) startupStatePath(sandboxID string) string {
	return filepath.Join(r.checkpointBaseDir(), sandboxID, sandboxStartupFile)
}

func (r *Runtime) loadStartupState(sandboxID string) (startupState, bool) {
	var st startupState
	if !sandboxIDRE.MatchString(sandboxID) {
		return st, false
	}
	b, err := os.ReadFile(r.startupStatePath(sandboxID))
	if err != nil {
		return st, false
	}
	if err := json.Unmarshal(b, &st); err != nil || len(st.Argv) == 0 {
		return startupState{}, false
	}
	return st, true
}

func (r *Runtime) clearStartupState(sandboxID string) {
	if sandboxIDRE.MatchString(sandboxID) {
		_ = os.Remove(r.startupStatePath(sandboxID))
	}
}

func (s *sandboxStartup) containerID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.ContainerID
}

func (s *sandboxStartup) detach() {
	s.mu.Lock()
	s.detached = true
	s.mu.Unlock()
	s.cancel()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
	}
}

// update changes the saved state and mirrors it to the process entry. A detached supervisor
// changes nothing: its state file may already belong to the next container.
func (s *sandboxStartup) update(status string, nextRestart time.Time, change func(*startupState)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.detached {
		return
	}
	change(&s.st)
	if err := s.saveLocked(); err != nil && s.r.log != nil {
		s.r.log.Warn("save sandbox startup state", "sandbox", s.sandboxID, "err", err)
	}
	p := s.proc
	p.mu.Lock()
	p.status, p.nextRestart = status, nextRestart
	p.execID, p.exitCode, p.restarts = s.st.ExecID, s.st.ExitCode, s.st.Restarts
	p.exitedAt = s.st.ExitedAt
	if !s.st.StartedAt.IsZero() {
		p.startedAt = s.st.StartedAt
	}
	p.mu.Unlock()
}

func (s *sandboxStartup) save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

func (s *sandboxStartup) saveLocked() error {
	b, err := json.Marshal(s.st)
	if err != nil {
		return err
	}
	target := s.r.startupStatePath(s.sandboxID)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

func (s *sandboxStartup) state() startupState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

func (s *sandboxStartup) note(format string, args ...any) {
	s.proc.ring.Append([]byte("[berth] " + fmt.Sprintf(format, args...) + "\n"))
}

func (s *sandboxStartup) isKilled() bool {
	select {
	case <-s.killed:
		return true
	default:
		return false
	}
}

// kill stops the process for good: it stays down until the sandbox starts again.
func (s *sandboxStartup) kill(ctx context.Context) error {
	s.mu.Lock()
	if s.st.Finished {
		s.mu.Unlock()
		return nil
	}
	if s.st.Killed {
		s.mu.Unlock()
		select {
		case <-s.done:
			return nil
		default: // the first signal missed it
			return s.proc.signal(ctx, "KILL")
		}
	}
	s.st.Killed = true
	err := s.saveLocked()
	if err != nil {
		s.st.Killed = false // or a retry would report success without killing
	}
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("save sandbox startup state: %w", err)
	}
	close(s.killed)
	return s.proc.signal(ctx, "KILL")
}

// enforceKill repeats the signal until the process is gone: the first one can fail, or arrive
// before a process that was just launched is visible.
func (s *sandboxStartup) enforceKill(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-s.done:
		return
	case <-s.killed:
	}
	tick := time.NewTicker(s.timings.adoptedPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-tick.C:
			s.signalTree(ctx, "KILL")
		}
	}
}

func (s *sandboxStartup) run(ctx context.Context) {
	defer close(s.done)
	st := s.state()
	go s.enforceKill(ctx)
	if st.Killed {
		for ctx.Err() == nil && s.alive(ctx) {
			s.signalTree(ctx, "KILL")
			s.sleep(ctx, s.timings.adoptedPoll)
		}
		s.update("killed", time.Time{}, func(*startupState) {})
		return
	}
	if st.Finished {
		s.update("exited", time.Time{}, func(*startupState) {})
		return
	}
	failures := 0
	for first := true; ; first = false {
		code, launched := 0, true
		if first && st.Attached {
			code = s.adopt(ctx)
		} else {
			if !first || st.ExecID != "" {
				// What the last run left behind would hold its ports and locks.
				s.signalTree(ctx, "KILL")
			}
			code, launched = s.launch(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		now := s.r.nowTime()
		if s.isKilled() {
			s.update("killed", time.Time{}, func(st *startupState) { st.ExitCode, st.ExitedAt = int32(code), now })
			return
		}
		restart := false
		switch core.SandboxRestartPolicy(s.state().Restart) {
		case core.SandboxRestartAlways:
			restart = true
		case core.SandboxRestartOnFailure:
			restart = code != 0
		}
		// The engine failed before the process existed, so the policy has not been served yet.
		restart = restart || !launched
		if !restart {
			s.note("startup process exited with code %d", code)
			s.update("exited", time.Time{}, func(st *startupState) {
				st.ExitCode, st.ExitedAt, st.Finished = int32(code), now, true
			})
			return
		}
		if !s.containerRunning(ctx) {
			s.update("exited", time.Time{}, func(st *startupState) { st.ExitCode, st.ExitedAt = int32(code), now })
			return
		}
		if started := s.state().StartedAt; !started.IsZero() && now.Sub(started) >= s.timings.stable {
			failures = 0
		}
		delay := s.timings.backoffMax
		if failures < 16 {
			delay = min(s.timings.backoffBase<<failures, s.timings.backoffMax)
		}
		failures++
		s.note("startup process exited with code %d, restarting in %s", code, delay)
		s.update(procStatusBackoff, now.Add(delay), func(st *startupState) {
			st.ExitCode, st.ExitedAt, st.Attached = int32(code), now, false
		})
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.killed:
			timer.Stop()
			s.update("killed", time.Time{}, func(*startupState) {})
			return
		case <-timer.C:
		}
		s.mu.Lock()
		s.st.Restarts++
		s.mu.Unlock()
	}
}

// launch starts the process, copies its output until it exits and returns its exit code; -1 when
// it could not be started or its code is unknown. launched is false when no process was created.
func (s *sandboxStartup) launch(ctx context.Context) (code int, launched bool) {
	st := s.state()
	s.update("running", time.Time{}, func(st *startupState) {
		st.ExecID, st.Attached, st.StartedAt = "", false, s.r.nowTime()
	})
	ins, err := s.r.runningSandboxContainer(ctx, s.sandboxID, st.OrgID)
	if err != nil {
		return -1, false
	}
	red := s.r.sandboxRedactor(s.sandboxID, ins, st.Env)
	s.proc.setSummary(red, st.Argv)

	env := make([]string, 0, len(st.Env)+1)
	for k, v := range st.Env {
		if k != sandboxProcTagEnv && k != sandboxExecIDEnv {
			env = append(env, k+"="+v)
		}
	}
	slices.Sort(env)
	env = append(env, sandboxProcTagEnv+"="+s.proc.procTag)
	ex, err := s.proc.cli.ExecCreate(ctx, st.ContainerID, client.ExecCreateOptions{
		User: SandboxUser, WorkingDir: st.Cwd, Env: env, Cmd: st.Argv, AttachStdout: true, AttachStderr: true,
	})
	if err != nil {
		s.note("could not start the startup process: %s", red.String(err.Error()))
		return -1, false
	}
	// The exec ID is saved before the process exists, and Attached after: an agent that dies in
	// between finds the process through its tag instead of starting a second one.
	s.update("running", time.Time{}, func(st *startupState) { st.ExecID = ex.ID })
	hj, err := s.proc.cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		s.note("could not start the startup process: %s", red.String(err.Error()))
		return -1, true
	}
	s.update("running", time.Time{}, func(st *startupState) { st.Attached = true })
	if s.isKilled() {
		s.signalTree(ctx, "KILL")
	}

	copied := make(chan struct{})
	go func() {
		defer close(copied)
		outW := &procRedactedWriter{rs: redact.NewStream(red), ring: s.proc.ring}
		errW := &procRedactedWriter{rs: redact.NewStream(red), ring: s.proc.ring}
		_, _ = stdcopy.StdCopy(outW, errW, hj.Reader)
		outW.Flush()
		errW.Flush()
	}()
	defer func() {
		hj.Close()
		<-copied
	}()

	// The stream can outlive the process when a child keeps its output open, and can end before
	// it when the engine restarts, so the exec state decides.
	tick := time.NewTicker(s.timings.poll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return -1, true
		case <-copied:
			return s.waitExec(ctx, ex.ID), true
		case <-tick.C:
			in, err := s.proc.cli.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
			if err == nil && !in.Running {
				return in.ExitCode, true
			}
		}
	}
}

// adopt waits for a process that an earlier agent, or the container before a memory resume,
// started.
func (s *sandboxStartup) adopt(ctx context.Context) int {
	st := s.state()
	if ins, err := s.r.runningSandboxContainer(ctx, s.sandboxID, st.OrgID); err == nil {
		s.proc.setSummary(s.r.sandboxRedactor(s.sandboxID, ins, st.Env), st.Argv)
	}
	s.note("supervision resumed; output of the running process is not captured until it restarts")
	s.update("running", time.Time{}, func(*startupState) {})
	code := -1
	if st.ExecID != "" {
		code = s.waitExec(ctx, st.ExecID)
	}
	// A process restored from a memory checkpoint runs although its exec ended.
	for ctx.Err() == nil && s.alive(ctx) {
		code = -1
		s.sleep(ctx, s.timings.scanPoll)
	}
	return code
}

// waitExec waits until the engine reports the exec as ended; -1 when it does not know it.
func (s *sandboxStartup) waitExec(ctx context.Context, execID string) int {
	wait := 50 * time.Millisecond
	for ctx.Err() == nil {
		in, err := s.proc.cli.ExecInspect(ctx, execID, client.ExecInspectOptions{})
		switch {
		case err == nil && !in.Running:
			return in.ExitCode
		case cerrdefs.IsNotFound(err):
			for ctx.Err() == nil && s.alive(ctx) {
				s.sleep(ctx, s.timings.scanPoll)
			}
			return -1
		case err != nil && !s.containerRunning(ctx):
			return -1
		}
		s.sleep(ctx, wait)
		wait = min(wait*2, s.timings.adoptedPoll)
	}
	return -1
}

func (s *sandboxStartup) sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (s *sandboxStartup) alive(ctx context.Context) bool {
	for range 3 {
		if !s.containerRunning(ctx) {
			return false
		}
		sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, code, err := execIO(sctx, s.proc.cli, s.containerID(), SandboxUser,
			[]string{"/bin/sh", "-c", sandboxProcAliveScript, "--", s.proc.procTag}, nil, 4<<10)
		cancel()
		if err == nil {
			return code == 0
		}
		s.sleep(ctx, s.timings.backoffBase)
	}
	return false
}

func (s *sandboxStartup) signalTree(ctx context.Context, sig string) {
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, _, _ = execIO(sctx, s.proc.cli, s.containerID(), SandboxUser,
		[]string{"/bin/sh", "-c", sandboxSignalProcScript, "--", sig, s.proc.procTag}, nil, 4<<10)
}

// containerRunning reports false only when the engine says so; an engine that does not answer
// is retried by the caller.
func (s *sandboxStartup) containerRunning(ctx context.Context) bool {
	st := s.state()
	ins, err := s.r.runningSandboxContainer(ctx, s.sandboxID, st.OrgID)
	if err != nil {
		return !errors.Is(err, ErrSandboxNotFound)
	}
	return ins.ID == st.ContainerID
}
