package docker

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

// Exec errors the agent maps to ExecOutput.error_code.
var (
	ErrExecNotFound         = errors.New("container not found or not running")
	ErrNoShell              = errors.New("no shell found in the container")
	ErrExecNotVisibleOnHost = errors.New("exec process is not visible from the host")
)

// Terminal size bounds; larger values are clamped.
const (
	MaxExecCols = 500
	MaxExecRows = 200
	maxArgv     = 16
	maxArgLen   = 4096
)

// LabelSystem marks agent system containers (env proxies); they never carry berth.instance, and
// Exec refuses them even if they did.
const LabelSystem = "berth.system"

// shellCandidates is tried in order when ExecStart has no argv.
var shellCandidates = [][]string{{"/bin/sh"}, {"/bin/bash"}, {"/bin/ash"}, {"/bin/busybox", "sh"}}

// ExecProcess is an interactive TTY exec process in a managed container.
type ExecProcess struct {
	cli         *client.Client
	execID      string
	containerID string
	execTag     string // non-empty for sandbox TTY sessions; used for gVisor in-container SIGKILL fallback
	hj          client.HijackedResponse
	// Argv is what was started.
	Argv []string
	// Redact are the values the container's logs are redacted with (same sources as Logs).
	Redact []string
}

// Exec starts argv (or the first shell that exists) with a TTY in a managed container (either a
// service instance identified by instance_id, or an isolated sandbox identified by sandbox_id +
// org_id). System containers (env proxies, buildkitd, Traefik, the registry) and foreign
// containers are refused.
func (r *Runtime) Exec(ctx context.Context, req *agentpb.ExecStart) (*ExecProcess, error) {
	isSandbox := req.GetSandboxId() != ""
	if isSandbox && req.GetInstanceId() != "" {
		return nil, invalid("instance_id and sandbox_id are mutually exclusive")
	}
	if !isSandbox && req.GetInstanceId() == "" {
		return nil, invalid("instance_id is required")
	}
	argv := req.GetArgv()
	if len(argv) > maxArgv {
		return nil, invalid("argv has too many elements")
	}
	for _, a := range argv {
		if len(a) > maxArgLen || strings.ContainsRune(a, 0) {
			return nil, invalid("argv element is not allowed")
		}
	}
	if len(argv) > 0 && argv[0] == "" {
		return nil, invalid("argv[0] is empty")
	}

	var ins container.InspectResponse
	if isSandbox {
		var err error
		ins, err = r.runningSandboxContainer(ctx, req.GetSandboxId(), req.GetOrgId())
		if errors.Is(err, ErrSandboxNotFound) {
			return nil, ErrExecNotFound
		}
		if err != nil {
			return nil, err
		}
		if req.GetContainerId() != "" && ins.ID != req.GetContainerId() {
			return nil, ErrExecNotFound
		}
	} else {
		if req.GetContainerId() == "" {
			return nil, invalid("container_id is required")
		}
		res, err := r.cli.ContainerInspect(ctx, req.GetContainerId(), client.ContainerInspectOptions{})
		if cerrdefs.IsNotFound(err) {
			return nil, ErrExecNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("inspect container: %w", err)
		}
		ins = res.Container
		// Unmanaged, system and no-exec containers look like missing ones: the panel never learns
		// what else runs on the node, and managed proxy containers never open interactive shells.
		if ins.Config == nil || ins.Config.Labels[LabelInstance] == "" || ins.Config.Labels[LabelInstance] != req.GetInstanceId() ||
			ins.Config.Labels[LabelSystem] != "" || ins.Config.Labels[LabelNoExec] != "" {
			return nil, ErrExecNotFound
		}
		if ins.State == nil || !ins.State.Running || ins.State.Paused || ins.State.Restarting {
			return nil, ErrExecNotFound
		}
	}

	probeUser := ""
	if isSandbox {
		probeUser = SandboxUser
	}
	if len(argv) == 0 {
		for _, c := range shellCandidates {
			if r.pathExistsAs(ctx, ins.ID, probeUser, c[0]) {
				argv = c
				break
			}
		}
		if len(argv) == 0 {
			return nil, ErrNoShell
		}
	} else if strings.HasPrefix(argv[0], "/") && !r.pathExistsAs(ctx, ins.ID, probeUser, argv[0]) {
		return nil, ErrNoShell
	}

	size := client.ConsoleSize{Width: clampSize(req.GetCols(), 80, MaxExecCols), Height: clampSize(req.GetRows(), 24, MaxExecRows)}
	createOpts := client.ExecCreateOptions{
		TTY: true, AttachStdin: true, AttachStdout: true, AttachStderr: true,
		ConsoleSize: size,
		Env:         []string{"TERM=xterm-256color"},
		Cmd:         argv,
	}
	var execTag string
	if isSandbox {
		var tagBytes [8]byte
		_, _ = rand.Read(tagBytes[:])
		execTag = "sbxtty_" + hex.EncodeToString(tagBytes[:])
		createOpts.User = SandboxUser
		createOpts.WorkingDir = SandboxHomeDir
		createOpts.Env = append(createOpts.Env, "_BERTH_EXEC_ID="+execTag)
	}
	ex, err := r.cli.ExecCreate(ctx, ins.ID, createOpts)
	if err != nil {
		return nil, fmt.Errorf("exec create: %w", err)
	}
	hj, err := r.cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{TTY: true, ConsoleSize: size})
	if err != nil {
		return nil, fmt.Errorf("exec attach: %w", err)
	}

	var values []string
	if isSandbox {
		values = append(values, r.ensureSandboxRedact(req.GetSandboxId(), ins, nil, nil)...)
	} else {
		instance := ins.Config.Labels[LabelInstance]
		r.redactMu.Lock()
		values = append(values, r.redact[instance]...)
		r.redactMu.Unlock()
		values = append(values, envSecrets(ins.Config.Env, ins.Config.Labels[LabelRedactEnv])...)
		fv, err := r.fileSecrets(ctx, ins.ID, ins.Config.Labels[LabelFiles])
		if err != nil {
			hj.Close() // the shell is already running: hang up, or it stays in the container
			return nil, err
		}
		values = append(values, fv...)
	}
	return &ExecProcess{cli: r.cli, execID: ex.ID, containerID: ins.ID, execTag: execTag, hj: hj.HijackedResponse, Argv: argv, Redact: values}, nil
}

func clampSize(v int32, def, max uint) uint {
	switch {
	case v <= 0:
		return def
	case uint(v) > max:
		return max
	}
	return uint(v)
}

func (r *Runtime) pathExists(ctx context.Context, containerID, p string) bool {
	return r.pathExistsAs(ctx, containerID, "", p)
}

func (r *Runtime) pathExistsAs(ctx context.Context, containerID, user, p string) bool {
	if _, err := r.cli.ContainerStatPath(ctx, containerID, client.ContainerStatPathOptions{Path: p}); err == nil {
		return true
	}
	// Podman cannot stat into a gVisor container (execio.go): ask the container. Every path
	// checked here is a shell or a command the operator named, so running it with "-c :" is
	// harmless; only "not found" (126/127) counts as missing.
	if r.libpod == nil {
		return false
	}
	if user != "" {
		_, code, err := execIO(ctx, r.cli, containerID, user, []string{p, "-c", ":"}, nil, 0)
		return err == nil && code != 126 && code != 127
	}
	return ExecRuns(ctx, r.cli, containerID, []string{p, "-c", ":"})
}

// Read reads terminal output (raw: a TTY exec has one stream).
func (p *ExecProcess) Read(b []byte) (int, error) { return p.hj.Reader.Read(b) }

// Write writes terminal input.
func (p *ExecProcess) Write(b []byte) (int, error) { return p.hj.Conn.Write(b) }

// Resize changes the TTY size.
func (p *ExecProcess) Resize(ctx context.Context, cols, rows int32) error {
	_, err := p.cli.ExecResize(ctx, p.execID, client.ExecResizeOptions{
		Width: clampSize(cols, 80, MaxExecCols), Height: clampSize(rows, 24, MaxExecRows),
	})
	return err
}

// ExitCode reports the process's exit code once it has ended (running=true while it runs).
func (p *ExecProcess) ExitCode(ctx context.Context) (code int, running bool, err error) {
	in, err := p.cli.ExecInspect(ctx, p.execID, client.ExecInspectOptions{})
	if err != nil {
		return -1, false, err
	}
	return in.ExitCode, in.Running, nil
}

// Close drops the attach connection. Docker keeps an exec process running when its client goes
// away (the shim holds the PTY), so callers hang it up with Signal first.
func (p *ExecProcess) Close() error {
	p.hj.Close()
	return nil
}

// Signal sends sig to every process of the exec's session (the shell and the jobs it started)
// that is still inside the container's cgroup. Docker has no API to signal an exec process.
// It needs the host PID namespace and root; without them (or when the runtime reports a PID
// the host cannot see, e.g. gVisor) it sends nothing and returns an error.
func (p *ExecProcess) Signal(ctx context.Context, sig syscall.Signal) (int, error) {
	in, err := p.cli.ExecInspect(ctx, p.execID, client.ExecInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !in.Running {
		return 0, nil
	}
	if in.PID <= 1 {
		if p.execTag != "" && sig == syscall.SIGKILL {
			killSandboxExecInContainer(ctx, p.cli, p.containerID, p.execTag)
			return 1, nil
		}
		return 0, nil
	}
	if p.execTag != "" && sig == syscall.SIGKILL {
		killSandboxExecInContainer(ctx, p.cli, p.containerID, p.execTag)
	}
	n, err := signalSession("/proc", in.PID, p.containerID, sig, syscall.Kill)
	if errors.Is(err, ErrExecNotVisibleOnHost) && p.execTag != "" && sig == syscall.SIGKILL {
		return 1, nil
	}
	return n, err
}

// signalSession signals the processes whose session id is leader and whose cgroup names the
// container. The cgroup check keeps a recycled PID, or a PID from another namespace, from
// hitting anything outside the container.
func signalSession(procRoot string, leader int, containerID string, sig syscall.Signal, kill func(int, syscall.Signal) error) (int, error) {
	if containerID == "" || !inContainer(procRoot, leader, containerID) {
		return 0, ErrExecNotVisibleOnHost
	}
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return 0, err
	}
	n := 0
	var firstErr error
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 {
			continue
		}
		if sid, ok := sessionID(procRoot, pid); !ok || sid != leader {
			continue
		}
		if !inContainer(procRoot, pid, containerID) {
			continue
		}
		if err := kill(pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		n++
	}
	return n, firstErr
}

// sessionID reads field 6 of /proc/<pid>/stat (after the parenthesised command name, which may
// itself contain spaces and parentheses).
func sessionID(procRoot string, pid int) (int, bool) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(s[i+1:])
	// state ppid pgrp session ...
	if len(f) < 4 {
		return 0, false
	}
	sid, err := strconv.Atoi(f[3])
	return sid, err == nil
}

func inContainer(procRoot string, pid int, containerID string) bool {
	f, err := os.Open(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(io.LimitReader(f, 64<<10))
	for sc.Scan() {
		if strings.Contains(sc.Text(), containerID) {
			return true
		}
	}
	return false
}

// ExecInspector is the part of the moby client KillExecTree needs.
type ExecInspector interface {
	ExecInspect(ctx context.Context, id string, opts client.ExecInspectOptions) (client.ExecInspectResult, error)
}

// KillExecTree sends SIGKILL to a (non-TTY) exec process and its descendants that are still in
// the container's cgroup. A non-TTY exec is not a session leader, so the tree is followed by
// parent PID instead of the session. Same limits as Signal: it needs the host PID namespace
// and fails when the runtime hides the PID (gVisor). 0, nil: the exec already ended.
func KillExecTree(ctx context.Context, cli ExecInspector, execID, containerID string) (int, error) {
	in, err := cli.ExecInspect(ctx, execID, client.ExecInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !in.Running {
		return 0, nil
	}
	if in.PID <= 1 {
		return 0, ErrExecNotVisibleOnHost
	}
	return signalTree("/proc", in.PID, containerID, syscall.SIGKILL, syscall.Kill)
}

// signalTree signals root and every descendant whose cgroup names the container. The tree is
// collected before the first signal, so a child reparented by its parent's death is still hit.
func signalTree(procRoot string, root int, containerID string, sig syscall.Signal, kill func(int, syscall.Signal) error) (int, error) {
	if containerID == "" || !inContainer(procRoot, root, containerID) {
		return 0, ErrExecNotVisibleOnHost
	}
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return 0, err
	}
	children := map[int][]int{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || pid == root {
			continue
		}
		if ppid, ok := parentID(procRoot, pid); ok {
			children[ppid] = append(children[ppid], pid)
		}
	}
	tree := []int{root}
	for i := 0; i < len(tree) && len(tree) < 4096; i++ {
		tree = append(tree, children[tree[i]]...)
	}
	n := 0
	var firstErr error
	for _, pid := range tree {
		if !inContainer(procRoot, pid, containerID) {
			continue
		}
		if err := kill(pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		n++
	}
	return n, firstErr
}

// parentID reads field 4 (ppid) of /proc/<pid>/stat.
func parentID(procRoot string, pid int) (int, bool) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 2 {
		return 0, false
	}
	ppid, err := strconv.Atoi(f[1])
	return ppid, err == nil
}
