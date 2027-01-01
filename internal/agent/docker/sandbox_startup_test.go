package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// startupEngine is a Docker API with one sandbox container whose execs are simulated: programs
// run until the test or one of the agent's fixed scripts ends them.
type startupEngine struct {
	mu         sync.Mutex
	gone       bool
	removeFail bool
	ignoreTerm bool
	missKills  int // signals that find no process, as right after a launch
	execs      map[string]*startupProc
	order      []string
	events     []string // "term", "kill", "remove"
}

type startupProc struct {
	cfg     container.ExecCreateRequest
	conn    net.Conn
	running bool
	orphan  bool // alive although its exec ended, as after a memory resume
	code    int
}

const (
	stContainer = "ctr_1"
	stSandbox   = "sbx_1"
	stOrg       = "org_a"
)

func (e *startupEngine) programs() []*startupProc {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []*startupProc
	for _, id := range e.order {
		if p := e.execs[id]; p.cfg.Cmd[0] != "/bin/sh" {
			out = append(out, p)
		}
	}
	return out
}

func (e *startupEngine) endLocked(p *startupProc, code int) {
	p.orphan = false
	if p.running {
		p.running, p.code = false, code
		if p.conn != nil {
			_ = p.conn.Close()
		}
	}
}

func (e *startupEngine) exit(p *startupProc, code int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.endLocked(p, code)
}

func (e *startupEngine) print(p *startupProc, s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	frame(p.conn, 1, []byte(s))
}

// script answers the agent's fixed scripts and returns their exit code.
func (e *startupEngine) script(cmd []string) int {
	alive := func(tag string) []*startupProc {
		var out []*startupProc
		for _, p := range e.execs {
			if (p.running || p.orphan) && slices.Contains(p.cfg.Env, sandboxProcTagEnv+"="+tag) {
				out = append(out, p)
			}
		}
		return out
	}
	switch cmd[2] {
	case sandboxProcAliveScript:
		if len(alive(cmd[4])) == 0 {
			return 3
		}
	case sandboxStopProcScript:
		e.events = append(e.events, "term")
		if e.ignoreTerm {
			return 3
		}
		for _, p := range alive(cmd[4]) {
			e.endLocked(p, 0)
		}
	case sandboxSignalProcScript:
		if cmd[4] == "KILL" {
			e.events = append(e.events, "kill")
			if e.missKills > 0 {
				e.missKills--
				return 0
			}
			for _, p := range alive(cmd[5]) {
				e.endLocked(p, 137)
			}
		}
	}
	return 0
}

func (e *startupEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	labels := map[string]string{LabelSandbox: stSandbox, LabelOrg: stOrg, LabelManaged: "1", LabelSandboxVolume: "berth-sbx-1"}
	_, p, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	p = "/" + p
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case p == "/containers/json":
		if e.gone {
			reply([]container.Summary{})
			return
		}
		reply([]container.Summary{{ID: stContainer, State: container.StateRunning, Labels: labels}})
	case p == "/containers/"+stContainer+"/json" && !e.gone:
		reply(container.InspectResponse{ID: stContainer, State: &container.State{Running: true}, Config: &container.Config{Labels: labels}})
	case p == "/containers/"+stContainer && r.Method == http.MethodDelete:
		if e.removeFail {
			http.Error(w, `{"message":"busy"}`, http.StatusInternalServerError)
			return
		}
		e.events = append(e.events, "remove")
		e.gone = true
		for _, x := range e.execs {
			e.endLocked(x, 137)
		}
		w.WriteHeader(http.StatusNoContent)
	case p == "/containers/"+stContainer+"/exec" && !e.gone:
		x := &startupProc{}
		_ = json.NewDecoder(r.Body).Decode(&x.cfg)
		id := fmt.Sprintf("ex%d", len(e.order)+1)
		e.execs[id] = x
		e.order = append(e.order, id)
		w.WriteHeader(http.StatusCreated)
		reply(map[string]string{"Id": id})
	case strings.HasPrefix(p, "/exec/") && strings.HasSuffix(p, "/start"):
		x := e.execs[strings.Split(p, "/")[2]]
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n"))
		x.conn, x.running = conn, true
		if x.cfg.Cmd[0] == "/bin/sh" {
			e.endLocked(x, e.script(x.cfg.Cmd))
		}
	case strings.HasPrefix(p, "/exec/") && strings.HasSuffix(p, "/json"):
		x := e.execs[strings.Split(p, "/")[2]]
		if x == nil {
			http.Error(w, `{"message":"no such exec"}`, http.StatusNotFound)
			return
		}
		reply(map[string]any{"ID": "x", "Running": x.running, "ExitCode": x.code, "ContainerID": stContainer})
	default:
		http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
	}
}

func newStartupRuntime(t *testing.T, e *startupEngine, dir string) *Runtime {
	t.Helper()
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runtime{
		cli: cli, engine: engine.Config{Kind: engine.Docker}, log: slog.New(slog.DiscardHandler),
		sbxCheckpointDir: dir, sbxVolumeDir: t.TempDir(),
		sbxStartupTimes: startupTimings{
			backoffBase: 20 * time.Millisecond, backoffMax: 80 * time.Millisecond, stable: time.Hour,
			poll: 20 * time.Millisecond, adoptedPoll: 10 * time.Millisecond, scanPoll: 10 * time.Millisecond,
		},
	}
	t.Cleanup(func() { r.detachSandboxStartup(stSandbox) })
	return r
}

func startupSpec(restart core.SandboxRestartPolicy) *agentpb.SandboxStartup {
	return &agentpb.SandboxStartup{
		Argv: []string{"/bin/app", "--token=app-secret-value"}, Env: map[string]string{"APP_TOKEN": "app-secret-value"}, Restart: string(restart),
	}
}

func beginStartup(t *testing.T, r *Runtime, spec *agentpb.SandboxStartup) {
	t.Helper()
	if err := r.ensureSandboxStartup(stSandbox, stOrg, stContainer, spec); err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func startupInfo(t *testing.T, r *Runtime, op string) *agentpb.SandboxProcessResult {
	t.Helper()
	res, err := r.SandboxProcessOp(context.Background(), &agentpb.SandboxProcessOp{
		SandboxId: stSandbox, OrgId: stOrg, Op: op, ProcessId: core.SandboxStartupProcessID,
	})
	if err != nil {
		t.Fatalf("%s startup: %v", op, err)
	}
	return res
}

// running waits until n programs were started and the last one runs, and returns it.
func (e *startupEngine) running(t *testing.T, n int) *startupProc {
	t.Helper()
	eventually(t, fmt.Sprintf("program %d", n), func() bool {
		ps := e.programs()
		if len(ps) < n {
			return false
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		return ps[n-1].running
	})
	return e.programs()[n-1]
}

func TestStartupRestartsAfterCrashWithBackoff(t *testing.T) {
	e := &startupEngine{execs: map[string]*startupProc{}}
	r := newStartupRuntime(t, e, t.TempDir())
	beginStartup(t, r, startupSpec(core.SandboxRestartAlways))
	p := e.running(t, 1)
	if p.cfg.User != SandboxUser || p.cfg.WorkingDir != SandboxHomeDir || p.cfg.AttachStdin {
		t.Fatalf("exec = %+v", p.cfg)
	}
	e.print(p, "token app-secret-value here\n")
	for i := 1; i <= 3; i++ {
		e.exit(p, 9)
		p = e.running(t, i+1)
	}
	eventually(t, "three restarts", func() bool {
		in := startupInfo(t, r, "get").GetProcess()
		return in.GetStatus() == "running" && in.GetRestartCount() == 3 && in.GetExitCode() == 9
	})
	res := startupInfo(t, r, "logs")
	logs := string(res.GetLogs())
	if strings.Contains(logs, "app-secret-value") || strings.Contains(res.GetProcess().GetCmdSummary(), "app-secret-value") || !strings.Contains(logs, "token *** here") {
		t.Fatalf("logs not redacted: %q %q", logs, res.GetProcess().GetCmdSummary())
	}
	for _, d := range []string{"20ms", "40ms", "80ms"} {
		if !strings.Contains(logs, "restarting in "+d) {
			t.Fatalf("no %s backoff in %q", d, logs)
		}
	}
	// Asking again for the same container starts nothing.
	beginStartup(t, r, startupSpec(core.SandboxRestartAlways))
	time.Sleep(50 * time.Millisecond)
	if n := len(e.programs()); n != 4 {
		t.Fatalf("programs started = %d, want 4", n)
	}
	if fi, err := os.Stat(r.startupStatePath(stSandbox)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file: %v %v", fi, err)
	}
}

func TestStartupRestartPolicies(t *testing.T) {
	for _, tc := range []struct {
		policy  core.SandboxRestartPolicy
		code    int
		restart bool
	}{
		{core.SandboxRestartNever, 1, false},
		{core.SandboxRestartOnFailure, 0, false},
		{core.SandboxRestartOnFailure, 1, true},
		{core.SandboxRestartAlways, 0, true},
	} {
		t.Run(fmt.Sprintf("%s exit %d", tc.policy, tc.code), func(t *testing.T) {
			e := &startupEngine{execs: map[string]*startupProc{}}
			r := newStartupRuntime(t, e, t.TempDir())
			beginStartup(t, r, startupSpec(tc.policy))
			e.exit(e.running(t, 1), tc.code)
			if tc.restart {
				e.running(t, 2)
				return
			}
			eventually(t, "exited", func() bool { return startupInfo(t, r, "get").GetProcess().GetStatus() == "exited" })
			if in := startupInfo(t, r, "get").GetProcess(); in.GetExitCode() != int32(tc.code) || len(e.programs()) != 1 {
				t.Fatalf("info = %v, programs = %d", in, len(e.programs()))
			}
		})
	}
}

// A new agent adopts what the old one started, whether the engine still knows the exec, or the
// process only shows up in the container.
func TestStartupSurvivesAgentRestartWithoutDuplicate(t *testing.T) {
	for _, mode := range []string{"exec known", "exec unknown", "memory resume"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			e := &startupEngine{execs: map[string]*startupProc{}}
			old := newStartupRuntime(t, e, dir)
			beginStartup(t, old, startupSpec(core.SandboxRestartAlways))
			p := e.running(t, 1)
			eventually(t, "saved exec", func() bool { st, _ := old.loadStartupState(stSandbox); return st.Attached })
			old.detachSandboxStartup(stSandbox) // stands in for the agent's death
			e.mu.Lock()
			switch mode {
			case "exec unknown":
				e.execs["orphan"] = p
				p.orphan = true
				delete(e.execs, e.order[0])
				e.order[0] = "orphan"
			case "memory resume":
				p.running, p.orphan = false, true
			}
			e.mu.Unlock()

			r := newStartupRuntime(t, e, dir)
			r.RestoreSandboxStartup(context.Background(), stSandbox, stOrg)
			r.RestoreSandboxStartup(context.Background(), stSandbox, stOrg)
			time.Sleep(60 * time.Millisecond)
			if n := len(e.programs()); n != 1 {
				t.Fatalf("programs after agent restart = %d, want 1", n)
			}
			if in := startupInfo(t, r, "get").GetProcess(); in.GetStatus() != "running" {
				t.Fatalf("adopted process = %v", in)
			}
			if got := r.ensureSandboxRedact(stSandbox, container.InspectResponse{}, nil, nil); !slices.Contains(got, "app-secret-value") {
				t.Fatal("startup env is not redacted after an agent restart")
			}
			e.mu.Lock()
			p.orphan, p.running = false, false
			e.mu.Unlock()
			e.running(t, 2)
		})
	}
}

func TestStartupKilledThroughAPIStaysDown(t *testing.T) {
	dir := t.TempDir()
	e := &startupEngine{execs: map[string]*startupProc{}}
	r := newStartupRuntime(t, e, dir)
	beginStartup(t, r, startupSpec(core.SandboxRestartAlways))
	e.running(t, 1)
	startupInfo(t, r, "kill")
	eventually(t, "killed", func() bool { return startupInfo(t, r, "get").GetProcess().GetStatus() == "killed" })
	next := newStartupRuntime(t, e, dir)
	next.RestoreSandboxStartup(context.Background(), stSandbox, stOrg)
	// The agent first looks whether the process is really gone.
	eventually(t, "killed after agent restart", func() bool { return startupInfo(t, next, "get").GetProcess().GetStatus() == "killed" })
	time.Sleep(60 * time.Millisecond)
	if n := len(e.programs()); n != 1 {
		t.Fatalf("killed process was started again (%d)", n)
	}
}

func TestStartupKillIsRepeatedUntilTheProcessIsGone(t *testing.T) {
	e := &startupEngine{execs: map[string]*startupProc{}, missKills: 3}
	r := newStartupRuntime(t, e, t.TempDir())
	beginStartup(t, r, startupSpec(core.SandboxRestartAlways))
	p := e.running(t, 1)
	startupInfo(t, r, "kill")
	eventually(t, "killed", func() bool { return startupInfo(t, r, "get").GetProcess().GetStatus() == "killed" })
	e.mu.Lock()
	defer e.mu.Unlock()
	if p.running {
		t.Fatal("reported as killed while it still runs")
	}
}

// The image is found again only through the engine's volume, so that must outlive it.
func TestVolumeIsKeptUntilItsImageIsRemoved(t *testing.T) {
	var removed int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/volumes/berth-sbx-1") {
			removed++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
	}))
	defer srv.Close()
	cli, err := client.New(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runtime{cli: cli, engine: engine.Config{Kind: engine.Docker}, log: slog.New(slog.DiscardHandler), sbxVolumeDir: t.TempDir()}
	img := r.volumeBaseDir() + "/berth-sbx-1.img"
	if err := os.MkdirAll(img+"/busy", 0o700); err != nil { // a directory with content cannot be removed
		t.Fatal(err)
	}
	if err := r.removeSandboxVolume(context.Background(), "berth-sbx-1"); err == nil || removed != 0 {
		t.Fatalf("err = %v, engine volume removals = %d; want an error and 0", err, removed)
	}
	if err := os.Remove(img + "/busy"); err != nil {
		t.Fatal(err)
	}
	if err := r.removeSandboxVolume(context.Background(), "berth-sbx-1"); err != nil || removed != 1 {
		t.Fatalf("retry: err = %v, removals = %d", err, removed)
	}
}

func TestStopSandboxTerminatesStartupBeforeRemoval(t *testing.T) {
	stop := func(r *Runtime) error {
		return r.StopSandbox(context.Background(), &agentpb.StopSandbox{SandboxId: stSandbox, OrgId: stOrg, KeepVolume: true})
	}
	for _, ignore := range []bool{false, true} {
		e := &startupEngine{execs: map[string]*startupProc{}, ignoreTerm: ignore}
		r := newStartupRuntime(t, e, t.TempDir())
		beginStartup(t, r, startupSpec(core.SandboxRestartAlways))
		e.running(t, 1)
		if err := stop(r); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		if !slices.Equal(e.events, []string{"term", "remove"}) || len(e.programs()) != 1 {
			t.Fatalf("ignoreTerm=%v: events = %v, programs = %d", ignore, e.events, len(e.programs()))
		}
		if _, ok := r.loadStartupState(stSandbox); ok {
			t.Fatal("state file survives the stop")
		}
	}

	// The container could not be removed: the sandbox still runs, and so must its process.
	e := &startupEngine{execs: map[string]*startupProc{}, removeFail: true}
	r := newStartupRuntime(t, e, t.TempDir())
	beginStartup(t, r, startupSpec(core.SandboxRestartAlways))
	e.running(t, 1)
	if err := stop(r); err == nil {
		t.Fatal("stop must report the failed removal")
	}
	e.running(t, 2)
}

func TestValidateStartup(t *testing.T) {
	ok := startupSpec(core.SandboxRestartNever)
	if err := validateStartup(ok); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]*agentpb.SandboxStartup{
		"no argv": {Restart: "never"},
		"nul":     {Argv: []string{"a\x00"}, Restart: "never"},
		"cwd":     {Argv: []string{"a"}, Cwd: "x/..", Restart: "never"},
		"env":     {Argv: []string{"a"}, Env: map[string]string{"A=B": "c"}, Restart: "never"},
		"policy":  {Argv: []string{"a"}},
	} {
		if validateStartup(s) == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
