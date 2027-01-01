package docker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
)

const (
	sandboxMaxProcessesPerBox = 16
	sandboxProcLogRingBytes   = 1 << 20 // 1 MiB redacted ring buffer per managed process
	sandboxProcTagEnv         = "_BERTH_PROC_ID"
)

// Fixed constant in-container POSIX script to signal every process carrying _BERTH_PROC_ID=<tag>
// AND its descendants (by ppid/pgrp traversal) inside the container PID namespace so children
// that cleared their environ are still reliably signalled under gVisor runsc too (B14).
const sandboxSignalProcScript = `
sig="$1"; tag="$2"
[ -n "$sig" ] && [ -n "$tag" ] || exit 0
me="$$"
seeds=""
for p in /proc/[0-9]*; do
  pid="${p#/proc/}"
  [ "$pid" = "1" ] || [ "$pid" = "$me" ] && continue
  if tr '\0' '\n' < "$p/environ" 2>/dev/null | grep -Fxq "_BERTH_PROC_ID=$tag"; then
    seeds="$seeds $pid"
  fi
done
[ -n "$seeds" ] || exit 0
targets="$seeds"
changed=1
while [ "$changed" = "1" ]; do
  changed=0
  for p in /proc/[0-9]*; do
    pid="${p#/proc/}"
    [ "$pid" = "1" ] || [ "$pid" = "$me" ] && continue
    case " $targets " in *" $pid "*) continue ;; esac
    stat_line="$(cat "$p/stat" 2>/dev/null || true)"
    [ -n "$stat_line" ] || continue
    rest="${stat_line##*) }"
    set -- $rest
    ppid="$2"
    pgrp="$3"
    case " $targets " in
      *" $ppid "*|*" $pgrp "*)
        targets="$targets $pid"
        changed=1
        ;;
    esac
  done
done
for pid in $targets; do
  kill "-$sig" "$pid" 2>/dev/null || true
done
`

// ErrSandboxProcessNotFound indicates a managed background process ID was not found.
var ErrSandboxProcessNotFound = errors.New("sandbox background process not found")

type procRingBuffer struct {
	mu   sync.Mutex
	max  int
	buf  []byte
	head int // index of oldest valid byte
	size int // count of valid bytes in buf (<= len(buf) <= max)
}

func newProcRingBuffer(maxBytes int) *procRingBuffer {
	if maxBytes <= 0 {
		maxBytes = sandboxProcLogRingBytes
	}
	return &procRingBuffer{max: maxBytes}
}

func (b *procRingBuffer) Append(p []byte) {
	if len(p) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= b.max {
		if len(b.buf) != b.max {
			b.buf = make([]byte, b.max)
		}
		copy(b.buf, p[len(p)-b.max:])
		b.head = 0
		b.size = b.max
		return
	}
	need := b.size + len(p)
	if len(b.buf) < b.max {
		if need <= len(b.buf) && b.head == 0 {
			copy(b.buf[b.size:], p)
			b.size = need
			return
		}
		if need <= b.max && b.head == 0 {
			// Grow lazily up to b.max so quiet processes do not allocate 1 MiB.
			newCap := len(b.buf) * 2
			if newCap < 4096 {
				newCap = 4096
			}
			if newCap < need {
				newCap = need
			}
			if newCap > b.max {
				newCap = b.max
			}
			nb := make([]byte, newCap)
			copy(nb, b.buf[:b.size])
			copy(nb[b.size:], p)
			b.buf = nb
			b.size = need
			return
		}
		// Transition to full fixed-size circular buffer.
		nb := make([]byte, b.max)
		if b.size > 0 {
			first := min(b.size, len(b.buf)-b.head)
			copy(nb, b.buf[b.head:b.head+first])
			if first < b.size {
				copy(nb[first:], b.buf[:b.size-first])
			}
		}
		b.buf = nb
		b.head = 0
	}
	writePos := b.head + b.size
	if writePos >= b.max {
		writePos -= b.max
	}
	first := min(len(p), b.max-writePos)
	copy(b.buf[writePos:], p[:first])
	if first < len(p) {
		copy(b.buf, p[first:])
	}
	if need > b.max {
		overflow := need - b.max
		b.head += overflow
		if b.head >= b.max {
			b.head -= b.max
		}
		b.size = b.max
	} else {
		b.size = need
	}
}

func (b *procRingBuffer) Tail(n int) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.size == 0 {
		return nil
	}
	if n <= 0 || n > b.size {
		n = b.size
	}
	start := b.head + (b.size - n)
	if start >= len(b.buf) {
		start -= len(b.buf)
	}
	out := make([]byte, n)
	first := min(n, len(b.buf)-start)
	copy(out, b.buf[start:start+first])
	if first < n {
		copy(out[first:], b.buf[:n-first])
	}
	return out
}

type procRedactedWriter struct {
	rs   *redact.Stream
	ring *procRingBuffer
}

func (w *procRedactedWriter) Write(p []byte) (int, error) {
	if out := w.rs.Write(p); len(out) > 0 {
		w.ring.Append(out)
	}
	return len(p), nil
}

func (w *procRedactedWriter) Flush() {
	if out := w.rs.Flush(); len(out) > 0 {
		w.ring.Append(out)
	}
}

type sandboxManagedProc struct {
	id          string
	orgID       string
	sandboxID   string
	containerID string
	execID      string
	procTag     string
	tag         string
	cmdSummary  string
	startedAt   time.Time

	cli  ExecClient
	hj   client.HijackedResponse
	ring *procRingBuffer

	mu       sync.Mutex
	status   string // "running" | "exited" | "killed"
	exitCode int32
	exitedAt time.Time
	killed   bool
	closed   bool

	// Set only for the startup process, whose run is replaced on every restart.
	sup         *sandboxStartup
	restarts    int32
	nextRestart time.Time
}

func (p *sandboxManagedProc) setSummary(red *redact.Redactor, argv []string) {
	summary := red.String(strings.Join(argv, " "))
	if len(summary) > 160 {
		summary = summary[:157] + "..."
	}
	p.mu.Lock()
	p.cmdSummary = summary
	p.mu.Unlock()
}

func (p *sandboxManagedProc) started() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.startedAt
}

func (p *sandboxManagedProc) info() *agentpb.SandboxProcessInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	var exited, next int64
	if !p.exitedAt.IsZero() {
		exited = p.exitedAt.Unix()
	}
	if !p.nextRestart.IsZero() {
		next = p.nextRestart.Unix()
	}
	return &agentpb.SandboxProcessInfo{
		Id:          p.id,
		Tag:         p.tag,
		CmdSummary:  p.cmdSummary,
		Status:      p.status,
		ExitCode:    p.exitCode,
		StartedUnix: p.startedAt.Unix(),
		ExitedUnix:  exited,

		RestartCount:    p.restarts,
		NextRestartUnix: next,
	}
}

func (p *sandboxManagedProc) writeStdin(data []byte) error {
	if p.sup != nil {
		return invalid("the startup process has no stdin")
	}
	p.mu.Lock()
	if p.closed || p.status != "running" {
		p.mu.Unlock()
		return invalid("process is no longer running")
	}
	conn := p.hj.Conn
	p.mu.Unlock()
	if conn == nil {
		return invalid("process stdin is unavailable")
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := conn.Write(data)
	_ = conn.SetWriteDeadline(time.Time{})
	return err
}

func (p *sandboxManagedProc) signal(ctx context.Context, sig string) error {
	sig = strings.ToUpper(strings.TrimPrefix(strings.TrimSpace(sig), "SIG"))
	switch sig {
	case "INT", "TERM", "KILL", "HUP":
	default:
		return invalid("signal must be one of INT, TERM, KILL, HUP")
	}
	p.mu.Lock()
	if sig == "KILL" {
		p.killed = true
	}
	running := p.status == "running"
	execID := p.execID
	p.mu.Unlock()
	if !running {
		return nil
	}
	sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _, _ = execIO(sctx, p.cli, p.containerID, SandboxUser,
		[]string{"/bin/sh", "-c", sandboxSignalProcScript, "--", sig, p.procTag}, nil, 4<<10)
	if sig == "KILL" {
		if execID != "" {
			_, _ = KillExecTree(sctx, p.cli, execID, p.containerID)
		}
		p.closeConn()
	}
	return nil
}

func (p *sandboxManagedProc) closeConn() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()
	p.hj.Close()
}

// CleanupSandboxProcesses forcefully terminates and removes all managed background processes for sandboxID.
func (r *Runtime) CleanupSandboxProcesses(ctx context.Context, sandboxID string) {
	if r == nil || sandboxID == "" {
		return
	}
	r.detachSandboxStartup(sandboxID)
	r.sbxProcsMu.Lock()
	procs := r.sbxProcs[sandboxID]
	delete(r.sbxProcs, sandboxID)
	r.sbxProcsMu.Unlock()
	for _, p := range procs {
		_ = p.signal(ctx, "KILL")
		p.closeConn()
	}
}

// SandboxProcessOp manages long-lived background processes inside a running sandbox (P2e).
func (r *Runtime) SandboxProcessOp(ctx context.Context, req *agentpb.SandboxProcessOp) (*agentpb.SandboxProcessResult, error) {
	if !sandboxIDRE.MatchString(req.GetSandboxId()) || !sandboxIDRE.MatchString(req.GetOrgId()) {
		return nil, invalid("sandbox_id and org_id must match [a-z0-9_]{1,64}")
	}
	sbxID := req.GetSandboxId()
	orgID := req.GetOrgId()

	switch req.GetOp() {
	case "start":
		return r.startSandboxProcess(ctx, req)
	case "list":
		if _, err := r.runningSandboxContainer(ctx, sbxID, orgID); err != nil {
			return nil, err
		}
		r.sbxProcsMu.Lock()
		procs := make([]*sandboxManagedProc, 0, len(r.sbxProcs[sbxID]))
		for _, p := range r.sbxProcs[sbxID] {
			if p.orgID == orgID {
				procs = append(procs, p)
			}
		}
		r.sbxProcsMu.Unlock()
		sort.Slice(procs, func(i, j int) bool { return procs[i].started().Before(procs[j].started()) })
		out := make([]*agentpb.SandboxProcessInfo, 0, len(procs))
		for _, p := range procs {
			out = append(out, p.info())
		}
		return &agentpb.SandboxProcessResult{Processes: out}, nil
	case "get":
		p, err := r.lookupSandboxProcess(ctx, sbxID, orgID, req.GetProcessId())
		if err != nil {
			return nil, err
		}
		return &agentpb.SandboxProcessResult{Process: p.info()}, nil
	case "logs":
		p, err := r.lookupSandboxProcess(ctx, sbxID, orgID, req.GetProcessId())
		if err != nil {
			return nil, err
		}
		tail := int(req.GetTailBytes())
		if tail <= 0 || tail > sandboxProcLogRingBytes {
			tail = 256 << 10
		}
		return &agentpb.SandboxProcessResult{Process: p.info(), Logs: p.ring.Tail(tail)}, nil
	case "input":
		p, err := r.lookupSandboxProcess(ctx, sbxID, orgID, req.GetProcessId())
		if err != nil {
			return nil, err
		}
		if len(req.GetStdinData()) > 64<<10 {
			return nil, invalid("stdin_data exceeds 64 KiB")
		}
		if err := p.writeStdin(req.GetStdinData()); err != nil {
			return nil, err
		}
		return &agentpb.SandboxProcessResult{Process: p.info()}, nil
	case "signal":
		p, err := r.lookupSandboxProcess(ctx, sbxID, orgID, req.GetProcessId())
		if err != nil {
			return nil, err
		}
		if err := p.signal(ctx, req.GetSignal()); err != nil {
			return nil, err
		}
		return &agentpb.SandboxProcessResult{Process: p.info()}, nil
	case "kill":
		p, err := r.lookupSandboxProcess(ctx, sbxID, orgID, req.GetProcessId())
		if err != nil {
			return nil, err
		}
		if p.sup != nil {
			err = p.sup.kill(ctx)
		} else {
			err = p.signal(ctx, "KILL")
		}
		if err != nil {
			return nil, err
		}
		return &agentpb.SandboxProcessResult{Process: p.info()}, nil
	default:
		return nil, invalid("unsupported sandbox process op %q", req.GetOp())
	}
}

func (r *Runtime) lookupSandboxProcess(ctx context.Context, sbxID, orgID, procID string) (*sandboxManagedProc, error) {
	if _, err := r.runningSandboxContainer(ctx, sbxID, orgID); err != nil {
		return nil, err
	}
	r.sbxProcsMu.Lock()
	p := r.sbxProcs[sbxID][procID]
	r.sbxProcsMu.Unlock()
	if p == nil || p.orgID != orgID {
		return nil, ErrSandboxProcessNotFound
	}
	return p, nil
}

func (r *Runtime) startSandboxProcess(ctx context.Context, req *agentpb.SandboxProcessOp) (*agentpb.SandboxProcessResult, error) {
	hasArgv := len(req.GetArgv()) > 0
	hasCmd := strings.TrimSpace(req.GetCmd()) != ""
	if hasArgv == hasCmd {
		return nil, invalid("exactly one of argv or cmd must be set")
	}
	var argv []string
	var summary string
	if hasArgv {
		if len(req.GetArgv()) > sandboxMaxArgv || req.GetArgv()[0] == "" {
			return nil, invalid("argv is invalid")
		}
		for _, a := range req.GetArgv() {
			if len(a) > sandboxMaxArgLen || strings.ContainsRune(a, 0) {
				return nil, invalid("argv element is not allowed")
			}
		}
		argv = append([]string(nil), req.GetArgv()...)
		summary = strings.Join(argv, " ")
	} else {
		cmd := req.GetCmd()
		if len(cmd) > sandboxMaxCmdLen || strings.ContainsRune(cmd, 0) {
			return nil, invalid("cmd is invalid or too large")
		}
		argv = []string{"/bin/sh", "-c", "--", cmd}
		summary = cmd
	}
	if len(summary) > 160 {
		summary = summary[:157] + "..."
	}
	cwd := req.GetCwd()
	if cwd == "" {
		cwd = SandboxHomeDir
	}
	if !path.IsAbs(cwd) || path.Clean(cwd) != cwd || strings.ContainsRune(cwd, 0) {
		return nil, invalid("cwd must be a clean absolute path")
	}
	for k := range req.GetEnv() {
		if !envKeyRE.MatchString(k) {
			return nil, invalid("env key %q", k)
		}
	}
	tag := strings.TrimSpace(req.GetTag())
	if len(tag) > 64 {
		return nil, invalid("tag exceeds 64 characters")
	}

	ins, err := r.runningSandboxContainer(ctx, req.GetSandboxId(), req.GetOrgId())
	if err != nil {
		return nil, err
	}

	var randBytes [8]byte
	_, _ = rand.Read(randBytes[:])
	procID := "proc_" + hex.EncodeToString(randBytes[:6])
	procTag := "sbxproc_" + hex.EncodeToString(randBytes[:])

	red := r.sandboxRedactor(req.GetSandboxId(), ins, req.GetEnv())
	summary = red.String(summary)

	// Atomically reserve a process slot under sbxProcsMu before launching exec (B14).
	placeholder := &sandboxManagedProc{
		id:          procID,
		orgID:       req.GetOrgId(),
		sandboxID:   req.GetSandboxId(),
		containerID: ins.ID,
		procTag:     procTag,
		tag:         tag,
		cmdSummary:  summary,
		startedAt:   r.nowTime(),
		cli:         r.cli,
		ring:        newProcRingBuffer(sandboxProcLogRingBytes),
		status:      "running",
	}
	if r.wasRemoved("sbx:" + req.GetSandboxId()) {
		return nil, ErrSandboxNotFound
	}
	r.sbxProcsMu.Lock()
	if r.sbxProcs == nil {
		r.sbxProcs = map[string]map[string]*sandboxManagedProc{}
	}
	boxMap := r.sbxProcs[req.GetSandboxId()]
	if boxMap == nil {
		boxMap = map[string]*sandboxManagedProc{}
		r.sbxProcs[req.GetSandboxId()] = boxMap
	}
	if len(boxMap) >= sandboxMaxProcessesPerBox {
		var oldestExited *sandboxManagedProc
		for _, existing := range boxMap {
			if existing.sup != nil {
				continue
			}
			existing.mu.Lock()
			st := existing.status
			existing.mu.Unlock()
			if st != "running" && (oldestExited == nil || existing.startedAt.Before(oldestExited.startedAt)) {
				oldestExited = existing
			}
		}
		if oldestExited != nil {
			delete(boxMap, oldestExited.id)
		} else {
			r.sbxProcsMu.Unlock()
			return nil, invalid("sandbox process limit reached (%d running)", sandboxMaxProcessesPerBox)
		}
	}
	boxMap[procID] = placeholder
	r.sbxProcsMu.Unlock()

	releaseSlot := func() {
		r.sbxProcsMu.Lock()
		if m := r.sbxProcs[req.GetSandboxId()]; m != nil {
			delete(m, procID)
		}
		r.sbxProcsMu.Unlock()
	}

	// Never let user-supplied env overwrite our internal process tracking tag (B14).
	execEnv := make([]string, 0, len(req.GetEnv())+1)
	for k, v := range req.GetEnv() {
		if k == sandboxProcTagEnv || k == sandboxExecIDEnv {
			continue
		}
		execEnv = append(execEnv, k+"="+v)
	}
	sort.Strings(execEnv)
	execEnv = append(execEnv, sandboxProcTagEnv+"="+procTag)

	ex, err := r.cli.ExecCreate(ctx, ins.ID, client.ExecCreateOptions{
		User:         SandboxUser,
		WorkingDir:   cwd,
		Env:          execEnv,
		Cmd:          argv,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		releaseSlot()
		return nil, fmt.Errorf("create sandbox process: %w", err)
	}
	hj, err := r.cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		releaseSlot()
		return nil, fmt.Errorf("attach sandbox process: %w", err)
	}

	placeholder.mu.Lock()
	placeholder.execID = ex.ID
	placeholder.hj = hj.HijackedResponse
	placeholder.mu.Unlock()

	// If the sandbox was cleaned up concurrently while starting, abort immediately.
	r.sbxProcsMu.Lock()
	stillTracked := r.sbxProcs[req.GetSandboxId()][procID] == placeholder
	r.sbxProcsMu.Unlock()
	if !stillTracked {
		_ = placeholder.signal(context.WithoutCancel(ctx), "KILL")
		placeholder.closeConn()
		return nil, ErrSandboxNotFound
	}

	go placeholder.pump(red)
	return &agentpb.SandboxProcessResult{Process: placeholder.info()}, nil
}

func (p *sandboxManagedProc) pump(red *redact.Redactor) {
	defer p.closeConn()
	outW := &procRedactedWriter{rs: redact.NewStream(red), ring: p.ring}
	errW := &procRedactedWriter{rs: redact.NewStream(red), ring: p.ring}
	_, _ = stdcopy.StdCopy(outW, errW, p.hj.Reader)
	outW.Flush()
	errW.Flush()

	code := -1
	ictx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	for range 20 {
		in, err := p.cli.ExecInspect(ictx, p.execID, client.ExecInspectOptions{})
		if err != nil {
			break
		}
		if !in.Running {
			code = in.ExitCode
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()

	p.mu.Lock()
	p.exitCode = int32(code)
	p.exitedAt = time.Now().UTC()
	if p.killed {
		p.status = "killed"
	} else {
		p.status = "exited"
	}
	p.mu.Unlock()
}
