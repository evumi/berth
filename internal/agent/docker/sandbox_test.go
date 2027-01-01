package docker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestSandboxCreateOptionsHardening(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	req := &agentpb.CreateSandbox{
		SandboxId:        "sbx_abc123",
		OrgId:            "org_demo",
		Image:            "python:3.13-slim",
		CpuMilli:         1500,
		MemoryMb:         512,
		DiskMb:           256,
		PidsLimit:        128,
		NetworkMode:      "isolated",
		UseRunsc:         true,
		ReadonlyRootfs:   true,
		Env:              map[string]string{"API_KEY": "supersecret999", "NODE_ENV": "production"},
		HardDeadlineUnix: now.Add(time.Hour).Unix(),
	}
	opts, err := sandboxCreateOptionsAt(req, RuntimeGVisor, nil, now)
	if err != nil {
		t.Fatal(err)
	}

	if opts.Name != "berth-sbx-sbx_abc123" {
		t.Fatalf("name = %q", opts.Name)
	}
	cfg := opts.Config
	hc := opts.HostConfig
	if cfg.User != "1000:1000" || cfg.WorkingDir != "/home/user" {
		t.Fatalf("user=%q cwd=%q", cfg.User, cfg.WorkingDir)
	}
	if !slices.Equal(cfg.Entrypoint, SandboxKeepaliveCmd) || len(cfg.Cmd) != 0 {
		t.Fatalf("entrypoint=%v cmd=%v", cfg.Entrypoint, cfg.Cmd)
	}
	if !slices.Contains(cfg.Env, "HOME=/home/user") || !slices.Contains(cfg.Env, "TMPDIR=/tmp") {
		t.Fatalf("missing HOME/TMPDIR in env: %v", cfg.Env)
	}
	if cfg.Labels[LabelManaged] != "1" || cfg.Labels[LabelSandbox] != "sbx_abc123" || cfg.Labels[LabelOrg] != "org_demo" {
		t.Fatalf("labels = %v", cfg.Labels)
	}
	if cfg.Labels[LabelInstance] != "" || cfg.Labels[LabelJob] != "" || cfg.Labels[LabelSystem] != "" {
		t.Fatalf("sandbox must never carry instance/job/system labels: %v", cfg.Labels)
	}
	if cfg.Labels[LabelRedactEnv] != "API_KEY" {
		t.Fatalf("redact-env = %q, want API_KEY", cfg.Labels[LabelRedactEnv])
	}
	if cfg.Healthcheck == nil || !slices.Equal(cfg.Healthcheck.Test, []string{"NONE"}) {
		t.Fatalf("healthcheck = %+v, want Test=[NONE]", cfg.Healthcheck)
	}
	if hc.Runtime != RuntimeGVisor || hc.Privileged || !hc.ReadonlyRootfs {
		t.Fatalf("host hardening wrong: runtime=%q priv=%v ro=%v", hc.Runtime, hc.Privileged, hc.ReadonlyRootfs)
	}
	if !slices.Equal(hc.CapDrop, []string{"ALL"}) || !slices.Equal(hc.SecurityOpt, []string{"no-new-privileges:true"}) {
		t.Fatalf("caps=%v secopt=%v", hc.CapDrop, hc.SecurityOpt)
	}
	if hc.Memory != 512<<20 || hc.MemorySwap != hc.Memory {
		t.Fatalf("memory=%d swap=%d", hc.Memory, hc.MemorySwap)
	}
	if hc.NanoCPUs != 1_500_000_000 || hc.PidsLimit == nil || *hc.PidsLimit != 128 {
		t.Fatalf("cpu=%d pids=%v", hc.NanoCPUs, hc.PidsLimit)
	}
	if hc.RestartPolicy.Name != container.RestartPolicyDisabled {
		t.Fatalf("restart policy = %v", hc.RestartPolicy)
	}
	if hc.NetworkMode != container.NetworkMode("none") {
		t.Fatalf("network mode = %q", hc.NetworkMode)
	}
	if got := hc.Tmpfs["/home/user"]; got != "rw,size=256m,uid=1000,gid=1000,mode=0755,nodev,nosuid,exec" {
		t.Fatalf("/home/user tmpfs = %q", got)
	}
	if got := hc.Tmpfs["/tmp"]; got != "rw,size=128m,mode=1777,nodev,nosuid,exec" {
		t.Fatalf("/tmp tmpfs = %q", got)
	}
}

func TestSandboxCreateOptionsAllowlistAndInternet(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	base := func(mode string) *agentpb.CreateSandbox {
		return &agentpb.CreateSandbox{
			SandboxId:        "sbx_net1",
			OrgId:            "org_a",
			Image:            "alpine:3.21",
			NetworkMode:      mode,
			ReadonlyRootfs:   false,
			HardDeadlineUnix: now.Add(time.Hour).Unix(),
		}
	}

	inet, err := sandboxCreateOptionsAt(base("internet"), "", nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if inet.HostConfig.NetworkMode != container.NetworkMode(SandboxNetworkName) {
		t.Fatalf("internet mode = %q", inet.HostConfig.NetworkMode)
	}
	// H6: Even when ReadonlyRootfs=false, /home/user and /tmp MUST be mounted as bounded tmpfs
	// owned by uid=1000,gid=1000 so disk_mb is enforced and CAP_CHOWN is never needed.
	if got := inet.HostConfig.Tmpfs["/home/user"]; !strings.Contains(got, "uid=1000,gid=1000") || !strings.Contains(got, "size=256m") {
		t.Fatalf("writable rootfs /home/user tmpfs = %q", got)
	}
	// Podman's Docker-compat API rejects uid=/gid= on tmpfs; engineSandboxTmpfs rewrites to native "U".
	(&Runtime{engine: engine.Config{Kind: engine.Podman}}).engineSandboxTmpfs(inet.HostConfig, 256)
	if got := inet.HostConfig.Tmpfs["/home/user"]; got != "rw,size=256m,mode=0755,U,nodev,nosuid,exec" {
		t.Fatalf("podman /home/user tmpfs = %q", got)
	}
	(&Runtime{}).engineSandboxTmpfs(inet.HostConfig, 256)
	if got := inet.HostConfig.Tmpfs["/home/user"]; got != "rw,size=256m,uid=1000,gid=1000,mode=0755,nodev,nosuid,exec" {
		t.Fatalf("docker /home/user tmpfs = %q", got)
	}
	if got := inet.HostConfig.Tmpfs["/tmp"]; !strings.Contains(got, "mode=1777") || !strings.Contains(got, "size=128m") {
		t.Fatalf("writable rootfs /tmp tmpfs = %q", got)
	}
	if len(inet.HostConfig.DNS) != 0 {
		t.Fatalf("internet mode should not force loopback DNS: %v", inet.HostConfig.DNS)
	}

	// Allowlist without proxyOpts is refused.
	if _, err := sandboxCreateOptionsAt(base("allowlist"), "", nil, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("allowlist without proxyOpts err = %v", err)
	}

	reqAL := base("allowlist")
	reqAL.EgressAllowlist = []string{"api.github.com", "*.npmjs.org"}
	proxy := &SandboxProxyConfig{
		URL:      "http://sbx_net1:secretproxy@172.30.0.1:41234",
		Username: "sbx_net1",
		Password: "secretproxy",
	}
	al, err := sandboxCreateOptionsForAt(reqAL, RuntimeGVisor, "berth-sbx-sbx_net1", proxy, now)
	if err != nil {
		t.Fatal(err)
	}
	if al.HostConfig.NetworkMode != container.NetworkMode("berth-sbx-sbx_net1") {
		t.Fatalf("allowlist network = %q, want berth-sbx-sbx_net1", al.HostConfig.NetworkMode)
	}
	// C3: Allowlist labels persisted on container for restart fail-closed discovery.
	if al.Config.Labels[LabelSandboxNetwork] != "allowlist" {
		t.Fatalf("LabelSandboxNetwork = %q, want allowlist", al.Config.Labels[LabelSandboxNetwork])
	}
	if al.Config.Labels[LabelSandboxEgress] != "api.github.com,*.npmjs.org" {
		t.Fatalf("LabelSandboxEgress = %q", al.Config.Labels[LabelSandboxEgress])
	}
	// H1: Allowlist container DNS is pinned to 127.0.0.1 so Docker 127.0.0.11 cannot tunnel DNS.
	if !slices.Equal(al.HostConfig.DNS, []netip.Addr{netip.MustParseAddr("127.0.0.1")}) {
		t.Fatalf("allowlist DNS = %v, want [127.0.0.1]", al.HostConfig.DNS)
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if !slices.Contains(al.Config.Env, k+"="+proxy.URL) {
			t.Fatalf("missing %s in env: %v", k, al.Config.Env)
		}
		if !strings.Contains(al.Config.Labels[LabelRedactEnv], k) {
			t.Fatalf("%s missing from LabelRedactEnv %q", k, al.Config.Labels[LabelRedactEnv])
		}
	}
}

func TestSandboxCreateValidation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	valid := func() *agentpb.CreateSandbox {
		return &agentpb.CreateSandbox{
			SandboxId:        "sbx_1",
			OrgId:            "org_1",
			Image:            "alpine:3.21",
			NetworkMode:      "isolated",
			HardDeadlineUnix: now.Add(time.Hour).Unix(),
		}
	}
	cases := map[string]func(*agentpb.CreateSandbox){
		"bad sandbox id":    func(r *agentpb.CreateSandbox) { r.SandboxId = "sbx-bad" },
		"bad org id":        func(r *agentpb.CreateSandbox) { r.OrgId = "" },
		"raw image id":      func(r *agentpb.CreateSandbox) { r.Image = "sha256:0123456789abcdef" },
		"cpu too low":       func(r *agentpb.CreateSandbox) { r.CpuMilli = 10 },
		"mem too high":      func(r *agentpb.CreateSandbox) { r.MemoryMb = 999999 },
		"disk too low":      func(r *agentpb.CreateSandbox) { r.DiskMb = 1 },
		"pids too high":     func(r *agentpb.CreateSandbox) { r.PidsLimit = 99999 },
		"bad network mode":  func(r *agentpb.CreateSandbox) { r.NetworkMode = "host" },
		"bad env key":       func(r *agentpb.CreateSandbox) { r.Env = map[string]string{"A=B": "1"} },
		"missing deadline":  func(r *agentpb.CreateSandbox) { r.HardDeadlineUnix = 0 },
		"past deadline":     func(r *agentpb.CreateSandbox) { r.HardDeadlineUnix = now.Add(-time.Second).Unix() },
		"over 24h deadline": func(r *agentpb.CreateSandbox) { r.HardDeadlineUnix = now.Add(26 * time.Hour).Unix() },
	}
	for name, mod := range cases {
		t.Run(name, func(t *testing.T) {
			r := valid()
			mod(r)
			if _, err := sandboxCreateOptionsAt(r, "", nil, now); !errors.Is(err, ErrInvalid) {
				t.Fatalf("%s: err = %v, want ErrInvalid", name, err)
			}
		})
	}
}

func TestValidateSandboxExec(t *testing.T) {
	argv, cwd, dur, maxOut, err := validateSandboxExec(&agentpb.SandboxExecStart{
		SandboxId: "sbx_1", OrgId: "org_1", Cmd: "echo hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(argv, []string{"/bin/sh", "-c", "--", "echo hi"}) || cwd != "/home/user" ||
		dur != 60*time.Second || maxOut != core.MaxSandboxSyncOutputBytes {
		t.Fatalf("got argv=%v cwd=%q dur=%v maxOut=%d", argv, cwd, dur, maxOut)
	}
	for name, req := range map[string]*agentpb.SandboxExecStart{
		"neither argv nor cmd": {SandboxId: "sbx_1", OrgId: "org_1"},
		"both argv and cmd":    {SandboxId: "sbx_1", OrgId: "org_1", Argv: []string{"ls"}, Cmd: "ls"},
		"relative cwd":         {SandboxId: "sbx_1", OrgId: "org_1", Argv: []string{"ls"}, Cwd: "home/user"},
		"dirty cwd":            {SandboxId: "sbx_1", OrgId: "org_1", Argv: []string{"ls"}, Cwd: "/home/../etc"},
		"nul in argv":          {SandboxId: "sbx_1", OrgId: "org_1", Argv: []string{"echo", "a\x00b"}},
		"stdin too large":      {SandboxId: "sbx_1", OrgId: "org_1", Argv: []string{"cat"}, Stdin: make([]byte, core.MaxSandboxStdinBytes+1)},
		"timeout too large":    {SandboxId: "sbx_1", OrgId: "org_1", Argv: []string{"ls"}, TimeoutMs: core.MaxSandboxExecTimeoutMS + 1},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, _, _, err := validateSandboxExec(req); !errors.Is(err, ErrInvalid) {
				t.Fatalf("%s: err = %v, want ErrInvalid", name, err)
			}
		})
	}
}

// scriptedExec replays a sequence of exec responses over real unix socketpairs.
type scriptedExec struct {
	t     *testing.T
	mu    sync.Mutex
	calls []client.ExecCreateOptions
	stdin [][]byte
	steps []scriptedStep
}

type scriptedStep struct {
	stdout  []byte
	stderr  []byte
	code    int
	delay   time.Duration
	hang    bool
	running bool
	pid     int
}

func (s *scriptedExec) ExecCreate(_ context.Context, _ string, o client.ExecCreateOptions) (client.ExecCreateResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := len(s.calls)
	s.calls = append(s.calls, o)
	s.stdin = append(s.stdin, nil)
	return client.ExecCreateResult{ID: strconv.Itoa(idx)}, nil
}

func (s *scriptedExec) ExecAttach(_ context.Context, id string, _ client.ExecAttachOptions) (client.ExecAttachResult, error) {
	idx, err := strconv.Atoi(id)
	if err != nil {
		s.t.Fatal(err)
	}
	s.mu.Lock()
	var step scriptedStep
	if idx < len(s.steps) {
		step = s.steps[idx]
	}
	attachStdin := s.calls[idx].AttachStdin
	s.mu.Unlock()

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		s.t.Fatal(err)
	}
	toConn := func(fd int) net.Conn {
		f := os.NewFile(uintptr(fd), "sock")
		defer f.Close()
		c, err := net.FileConn(f)
		if err != nil {
			panic(err)
		}
		return c
	}
	mine, theirs := toConn(fds[0]), toConn(fds[1])
	go func() {
		defer theirs.Close()
		if attachStdin {
			b, _ := io.ReadAll(theirs)
			s.mu.Lock()
			s.stdin[idx] = b
			s.mu.Unlock()
		}
		if step.delay > 0 {
			time.Sleep(step.delay)
		}
		frame(theirs, 1, step.stdout)
		frame(theirs, 2, step.stderr)
		if step.hang {
			buf := make([]byte, 16)
			_, _ = theirs.Read(buf) // blocks until client closes socket on timeout/cancel
		}
	}()
	var res client.ExecAttachResult
	res.Conn, res.Reader = mine, bufio.NewReader(mine)
	return res, nil
}

func (s *scriptedExec) ExecInspect(_ context.Context, id string, _ client.ExecInspectOptions) (client.ExecInspectResult, error) {
	idx, err := strconv.Atoi(id)
	if err != nil {
		s.t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var r client.ExecInspectResult
	if idx < len(s.steps) {
		r.ExitCode = s.steps[idx].code
		r.Running = s.steps[idx].running
		r.PID = s.steps[idx].pid
	}
	return r, nil
}

func TestRunSandboxExecStreamingRedactionTruncationAndTimeout(t *testing.T) {
	secret := "sk_live_verysecretvalue_12345"
	se := &scriptedExec{
		t: t,
		steps: []scriptedStep{{
			stdout: []byte("out: " + secret + "\n"),
			stderr: []byte("err: " + secret + "\n"),
			code:   7,
		}},
	}
	var outBuf, errBuf bytes.Buffer
	var end *agentpb.SandboxExecOutput
	err := runSandboxExec(context.Background(), se, "c1", []string{"/bin/sh", "-c", "--", "demo"}, "/home/user", nil, []byte("in-data"),
		5*time.Second, 1024, redact.New([]string{secret}), func(o *agentpb.SandboxExecOutput) bool {
			if o.GetStream() == "stdout" {
				outBuf.Write(o.GetData())
			} else if o.GetStream() == "stderr" {
				errBuf.Write(o.GetData())
			}
			if o.GetEof() {
				end = o
			}
			return true
		})
	if err != nil {
		t.Fatal(err)
	}
	if se.calls[0].User != SandboxUser || se.calls[0].TTY || !se.calls[0].AttachStdin {
		t.Fatalf("exec opts = %+v", se.calls[0])
	}
	if string(se.stdin[0]) != "in-data" {
		t.Fatalf("stdin = %q", se.stdin[0])
	}
	if strings.Contains(outBuf.String(), secret) || strings.Contains(errBuf.String(), secret) {
		t.Fatalf("secret leaked: out=%q err=%q", outBuf.String(), errBuf.String())
	}
	if outBuf.String() != "out: ***\n" || errBuf.String() != "err: ***\n" {
		t.Fatalf("got out=%q err=%q", outBuf.String(), errBuf.String())
	}
	if end == nil || !end.GetEof() || end.GetExitCode() != 7 || end.GetTimedOut() || end.GetTruncated() {
		t.Fatalf("end = %+v", end)
	}

	// Output truncation.
	seTrunc := &scriptedExec{t: t, steps: []scriptedStep{{stdout: bytes.Repeat([]byte("A"), 200), code: 0}}}
	var truncOut bytes.Buffer
	var truncEnd *agentpb.SandboxExecOutput
	if err := runSandboxExec(context.Background(), seTrunc, "c1", []string{"yes"}, "/home/user", nil, nil,
		5*time.Second, 64, redact.New(nil), func(o *agentpb.SandboxExecOutput) bool {
			truncOut.Write(o.GetData())
			if o.GetEof() {
				truncEnd = o
			}
			return true
		}); err != nil {
		t.Fatal(err)
	}
	if truncOut.Len() != 64 || truncEnd == nil || !truncEnd.GetTruncated() || truncEnd.GetExitCode() != 0 {
		t.Fatalf("trunc len=%d end=%+v", truncOut.Len(), truncEnd)
	}

	// Timeout returns timed_out=true, exit_code=124.
	seHang := &scriptedExec{t: t, steps: []scriptedStep{{hang: true}}}
	var toEnd *agentpb.SandboxExecOutput
	if err := runSandboxExec(context.Background(), seHang, "c1", []string{"sleep", "60"}, "/home/user", nil, nil,
		80*time.Millisecond, 1024, redact.New(nil), func(o *agentpb.SandboxExecOutput) bool {
			if o.GetEof() {
				toEnd = o
			}
			return true
		}); err != nil {
		t.Fatal(err)
	}
	if toEnd == nil || !toEnd.GetTimedOut() || toEnd.GetExitCode() != 124 {
		t.Fatalf("timeout end = %+v", toEnd)
	}
}

func TestValidateSandboxFilePath(t *testing.T) {
	okCases := []struct{ op, p, want string }{
		{"read", "/home/user/app.py", "/home/user/app.py"},
		{"read", "/tmp/work.txt", "/tmp/work.txt"},
		{"write", "/home/user/dir/a.txt", "/home/user/dir/a.txt"},
		{"write", "/tmp/work.txt", "/tmp/work.txt"},
		{"delete", "/home/user/old", "/home/user/old"},
		{"delete", "/tmp/scratch", "/tmp/scratch"},
		{"list", "", "/home/user"},
		{"list", "/home/user", "/home/user"},
		{"list", "/tmp", "/tmp"},
	}
	for _, tc := range okCases {
		got, err := validateSandboxFilePath(tc.op, tc.p)
		if err != nil || got != tc.want {
			t.Fatalf("(%s,%q) = %q, %v; want %q", tc.op, tc.p, got, err, tc.want)
		}
	}
	badCases := []struct{ op, p string }{
		{"read", "relative.txt"},
		{"read", "/home/user/../etc/passwd"},
		{"read", "/home/user/a\x00b"},
		// C5: read and list confined strictly to /home/user and /tmp.
		{"read", "/etc/os-release"},
		{"read", "/proc/1/environ"},
		{"read", "/sys/kernel/notes"},
		{"read", "/home/user2/secret"},
		{"list", "/etc"},
		{"list", "/proc"},
		{"list", "/"},
		{"write", "/etc/passwd"},
		{"write", "/home/user"},
		{"write", "/tmp"},
		{"write", "/home/other/a"},
		{"delete", "/"},
		{"delete", "/home"},
		{"delete", "/home/user"},
		{"delete", "/tmp"},
		{"delete", "/etc/hosts"},
		{"chmod", "/home/user/a"},
	}
	for _, tc := range badCases {
		if _, err := validateSandboxFilePath(tc.op, tc.p); !errors.Is(err, ErrInvalid) {
			t.Fatalf("(%s,%q) accepted: %v", tc.op, tc.p, err)
		}
	}
}

func TestExecSandboxFileOps(t *testing.T) {
	ctx := context.Background()

	// Read via realpath -> stat -> dd iflag=nofollow,nonblock.
	se := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: []byte("/home/user/a.txt\n"), code: 0},
		{stdout: []byte("regular file\n"), code: 0},
		{stdout: []byte("hello world"), code: 0},
	}}
	res, err := execSandboxFileOp(ctx, se, "c1", "read", "/home/user/a.txt", nil, 0, 0)
	if err != nil || string(res.GetData()) != "hello world" || res.GetSize() != 11 {
		t.Fatalf("read = %+v, %v", res, err)
	}
	if se.calls[2].User != SandboxUser || !slices.Equal(se.calls[2].Cmd, []string{"dd", "if=/home/user/a.txt", "iflag=nofollow,nonblock", "status=none"}) {
		t.Fatalf("read cmd = %+v", se.calls[2])
	}
	for i, c := range se.calls {
		if !slices.Contains(c.Env, systemExecPath) {
			t.Fatalf("file op call %d missing fixed system PATH env: %v", i, c.Env)
		}
	}

	// Read falls back to cat (after re-verifying regular file) when BusyBox dd rejects iflag=.
	seCat := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: []byte("/home/user/b.txt\n"), code: 0},
		{stdout: []byte("regular file\n"), code: 0},
		{code: 1}, // BusyBox dd rejects iflag=
		{stdout: []byte("regular file\n"), code: 0},
		{stdout: []byte("busybox data"), code: 0},
	}}
	res, err = execSandboxFileOp(ctx, seCat, "c1", "read", "/home/user/b.txt", nil, 0, 0)
	if err != nil || string(res.GetData()) != "busybox data" {
		t.Fatalf("busybox read = %+v, %v", res, err)
	}
	if !slices.Equal(seCat.calls[4].Cmd, []string{"cat", "--", "/home/user/b.txt"}) {
		t.Fatalf("busybox cat cmd = %+v", seCat.calls[4])
	}

	// Write via nearest ancestor realpath -> mkdir -> realpath -> stat(dir) -> stat(leaf) -> tar(tmp) -> mv -f -T.
	seW := &scriptedExec{t: t, steps: []scriptedStep{
		{code: 1}, // realpath /home/user/sub (does not exist yet)
		{stdout: []byte("/home/user\n"), code: 0},     // realpath /home/user
		{stdout: []byte("directory\n"), code: 0},      // stat /home/user
		{code: 0},                                     // mkdir -p -- /home/user/sub
		{stdout: []byte("/home/user/sub\n"), code: 0}, // realpath /home/user/sub
		{stdout: []byte("directory\n"), code: 0},      // stat /home/user/sub
		{code: 1},                                     // stat target (doesn't exist yet)
		{code: 0},                                     // tar -x -f - -C /home/user/sub
		{code: 0},                                     // mv -f -T -- tmp target
	}}
	res, err = execSandboxFileOp(ctx, seW, "c1", "write", "/home/user/sub/main.py", []byte("print(1)\n"), 0o4755, 0)
	if err != nil || res.GetSize() != 9 {
		t.Fatalf("write = %+v, %v", res, err)
	}
	if !slices.Equal(seW.calls[3].Cmd, []string{"mkdir", "-p", "--", "/home/user/sub"}) ||
		!slices.Equal(seW.calls[7].Cmd, []string{"tar", "-x", "-f", "-", "-C", "/home/user/sub"}) ||
		seW.calls[7].User != SandboxUser {
		t.Fatalf("write calls = %+v", seW.calls)
	}
	tr := tar.NewReader(bytes.NewReader(seW.stdin[7]))
	hdr, err := tr.Next()
	if err != nil || !strings.HasPrefix(hdr.Name, ".berth-tmp-") || hdr.Mode != 0o755 || hdr.Uid != 1000 {
		t.Fatalf("tar header = %+v, %v (setuid must be stripped, temp file used)", hdr, err)
	}
	body, _ := io.ReadAll(tr)
	if string(body) != "print(1)\n" {
		t.Fatalf("tar body = %q", body)
	}
	mvCmd := seW.calls[8].Cmd
	if len(mvCmd) != 6 || mvCmd[0] != "mv" || mvCmd[1] != "-f" || mvCmd[2] != "-T" || mvCmd[3] != "--" ||
		mvCmd[4] != "/home/user/sub/"+hdr.Name || mvCmd[5] != "/home/user/sub/main.py" {
		t.Fatalf("atomic mv cmd = %v", mvCmd)
	}

	// Write falls back to dd + chmod + mv -f -T when tar exits 127.
	seDD := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: []byte("/home/user\n"), code: 0}, // realpath /home/user
		{stdout: []byte("directory\n"), code: 0},  // stat /home/user
		{code: 1},                                 // stat target
		{code: 127},                               // tar missing
		{code: 0},                                 // dd of=/home/user/.berth-tmp-...
		{code: 0},                                 // chmod 0600 -- tmp
		{code: 0},                                 // mv -f -T -- tmp /home/user/f.bin
	}}
	if _, err := execSandboxFileOp(ctx, seDD, "c1", "write", "/home/user/f.bin", []byte("raw"), 0o600, 0); err != nil {
		t.Fatal(err)
	}
	if len(seDD.calls[4].Cmd) != 3 || seDD.calls[4].Cmd[0] != "dd" || !strings.HasPrefix(seDD.calls[4].Cmd[1], "of=/home/user/.berth-tmp-") || string(seDD.stdin[4]) != "raw" {
		t.Fatalf("dd fallback = %+v stdin=%q", seDD.calls[4], seDD.stdin[4])
	}

	// List: Tier 1 GNU find -printf.
	findOut := "d\t4096\t755\t1700000000.5\t/home/user/src\x00f\t12\t644\t1700000001.0\t/home/user/a.txt\x00"
	seList := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: []byte("/home/user\n"), code: 0},
		{stdout: []byte("directory\n"), code: 0},
		{stdout: []byte(findOut), code: 0},
	}}
	res, err = execSandboxFileOp(ctx, seList, "c1", "list", "/home/user", nil, 0, 2)
	if err != nil || len(res.GetEntries()) != 2 {
		t.Fatalf("list = %+v, %v", res, err)
	}
	if res.GetEntries()[0].GetPath() != "/home/user/a.txt" || res.GetEntries()[0].GetIsDir() || res.GetEntries()[0].GetSize() != 12 {
		t.Fatalf("entry 0 = %+v", res.GetEntries()[0])
	}
	if res.GetEntries()[1].GetPath() != "/home/user/src" || !res.GetEntries()[1].GetIsDir() {
		t.Fatalf("entry 1 = %+v", res.GetEntries()[1])
	}

	// List: Tier 2 BusyBox find + stat fallback.
	seBB := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: []byte("/home/user\n"), code: 0},
		{stdout: []byte("directory\n"), code: 0},
		{code: 1}, // GNU find -printf rejected by BusyBox
		{stdout: []byte("/home/user/b.txt\n/home/user/dir\n"), code: 0},
		{stdout: []byte("regular file\t42\t644\t1700000010\t/home/user/b.txt\ndirectory\t40\t755\t1700000020\t/home/user/dir\n"), code: 0},
	}}
	res, err = execSandboxFileOp(ctx, seBB, "c1", "list", "/home/user", nil, 0, 2)
	if err != nil || len(res.GetEntries()) != 2 || !res.GetEntries()[1].GetIsDir() || res.GetEntries()[0].GetSize() != 42 {
		t.Fatalf("busybox list = %+v, %v", res, err)
	}

	// Delete: readlink+stat parent -> readlink+stat target -> rm -rf.
	seDel := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: []byte("/home/user\n"), code: 0},
		{stdout: []byte("directory\n"), code: 0},
		{stdout: []byte("/home/user/old\n"), code: 0},
		{stdout: []byte("regular file\n"), code: 0},
		{code: 0},
	}}
	if _, err := execSandboxFileOp(ctx, seDel, "c1", "delete", "/home/user/old", nil, 0, 0); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(seDel.calls[4].Cmd, []string{"rm", "-rf", "--", "/home/user/old"}) || seDel.calls[4].User != SandboxUser {
		t.Fatalf("delete cmd = %+v", seDel.calls[4])
	}
}

func TestExecSandboxFileOpsSecurityHardening(t *testing.T) {
	ctx := context.Background()

	// C5: Read symlink pointing outside /home/user or /tmp is rejected BEFORE opening.
	seSymRead := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: []byte("/proc/1/environ\n"), code: 0},
	}}
	if _, err := execSandboxFileOp(ctx, seSymRead, "c1", "read", "/home/user/link", nil, 0, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("symlink read escape err = %v, want ErrInvalid", err)
	}
	if len(seSymRead.calls) != 1 {
		t.Fatalf("expected only realpath call before rejection, got %d calls", len(seSymRead.calls))
	}

	// C5/H5: Read rejects FIFOs, sockets, char/block devices, and directories.
	for _, ftype := range []string{"fifo", "socket", "character special file", "block special file", "directory", "symbolic link"} {
		seNonReg := &scriptedExec{t: t, steps: []scriptedStep{
			{stdout: []byte("/home/user/special\n"), code: 0},
			{stdout: []byte(ftype + "\n"), code: 0},
		}}
		if _, err := execSandboxFileOp(ctx, seNonReg, "c1", "read", "/home/user/special", nil, 0, 0); !errors.Is(err, ErrInvalid) {
			t.Fatalf("read %s err = %v, want ErrInvalid", ftype, err)
		}
		if len(seNonReg.calls) != 2 {
			t.Fatalf("read %s should stop after stat, got %d calls", ftype, len(seNonReg.calls))
		}
	}

	// C5: Write rejects parent directory symlink escaping to /etc.
	seSymDirWrite := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: []byte("/etc\n"), code: 0},
	}}
	if _, err := execSandboxFileOp(ctx, seSymDirWrite, "c1", "write", "/home/user/esc/pwn", []byte("x"), 0o644, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("write parent symlink escape err = %v, want ErrInvalid", err)
	}
	if len(seSymDirWrite.calls) != 1 {
		t.Fatalf("expected rejection on realpath, got %d calls", len(seSymDirWrite.calls))
	}

	// C5/H5: Write rejects existing leaf symlink, FIFO, socket, or device target.
	for _, ftype := range []string{"symbolic link", "fifo", "socket", "character special file", "block special file", "directory"} {
		seLeaf := &scriptedExec{t: t, steps: []scriptedStep{
			{stdout: []byte("/home/user\n"), code: 0},
			{stdout: []byte("directory\n"), code: 0},
			{stdout: []byte(ftype + "\n"), code: 0},
		}}
		if _, err := execSandboxFileOp(ctx, seLeaf, "c1", "write", "/home/user/target", []byte("x"), 0o644, 0); !errors.Is(err, ErrInvalid) {
			t.Fatalf("write onto %s err = %v, want ErrInvalid", ftype, err)
		}
		if len(seLeaf.calls) != 3 {
			t.Fatalf("write onto %s should stop after leaf stat, got %d calls", ftype, len(seLeaf.calls))
		}
	}

	// C5: List rejects symlink pointing outside /home/user or /tmp.
	seSymList := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: []byte("/etc\n"), code: 0},
	}}
	if _, err := execSandboxFileOp(ctx, seSymList, "c1", "list", "/home/user/etc_link", nil, 0, 1); !errors.Is(err, ErrInvalid) {
		t.Fatalf("list symlink escape err = %v, want ErrInvalid", err)
	}

	// C5: Delete rejects symlink target resolving outside /home/user or /tmp, AND rejects parent symlink escaping.
	seSymDel := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: []byte("/home/user\n"), code: 0},
		{stdout: []byte("directory\n"), code: 0},
		{stdout: []byte("/etc/passwd\n"), code: 0},
	}}
	if _, err := execSandboxFileOp(ctx, seSymDel, "c1", "delete", "/home/user/link", nil, 0, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("delete symlink escape err = %v, want ErrInvalid", err)
	}
	if len(seSymDel.calls) != 3 {
		t.Fatalf("delete symlink escape must not run rm, got %d calls", len(seSymDel.calls))
	}

	// Regression: GNU coreutils and BusyBox readlink -f exit 0 for a missing leaf under an existing
	// parent. resolveSandboxCanonicalPath must confirm existence via stat so nested writes walk up
	// to the existing ancestor and mkdir -p creates the directory cleanly.
	seNested := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: []byte("/home/user/newdir\n"), code: 0}, // readlink -f -- /home/user/newdir (GNU/BusyBox exits 0!)
		{code: 1}, // stat -c %F -- /home/user/newdir (does not exist)
		{stdout: []byte("/home/user\n"), code: 0},        // readlink -f -- /home/user
		{stdout: []byte("directory\n"), code: 0},         // stat -c %F -- /home/user
		{code: 0},                                        // mkdir -p -- /home/user/newdir
		{stdout: []byte("/home/user/newdir\n"), code: 0}, // readlink -f -- /home/user/newdir
		{stdout: []byte("directory\n"), code: 0},         // stat -c %F -- /home/user/newdir
		{code: 1},                                        // stat leaf target
		{code: 0},                                        // tar extract
		{code: 0},                                        // mv -f -T
	}}
	if _, err := execSandboxFileOp(ctx, seNested, "c1", "write", "/home/user/newdir/app.py", []byte("ok\n"), 0o644, 0); err != nil {
		t.Fatalf("nested write under GNU/BusyBox readlink -f err = %v", err)
	}
	if !slices.Equal(seNested.calls[0].Cmd, []string{"readlink", "-f", "--", "/home/user/newdir"}) {
		t.Fatalf("expected readlink -f -- first, got %v", seNested.calls[0].Cmd)
	}
	if !slices.Equal(seNested.calls[4].Cmd, []string{"mkdir", "-p", "--", "/home/user/newdir"}) {
		t.Fatalf("expected mkdir -p -- /home/user/newdir, got %v", seNested.calls[4].Cmd)
	}

	// Regression: when readlink is absent (exit 127), fallback invokes realpath WITHOUT "--"
	// (BusyBox realpath rejects "--") and still rejects symlink escapes to non-existent targets.
	seRealpathFallback := &scriptedExec{t: t, steps: []scriptedStep{
		{code: 127}, // readlink missing
		{stdout: []byte("/etc/missing\n"), code: 0}, // realpath /home/user/esc -> outside sandbox
	}}
	if _, err := execSandboxFileOp(ctx, seRealpathFallback, "c1", "read", "/home/user/esc", nil, 0, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("realpath fallback escape err = %v, want ErrInvalid", err)
	}
	if !slices.Equal(seRealpathFallback.calls[1].Cmd, []string{"realpath", "/home/user/esc"}) {
		t.Fatalf("realpath fallback cmd = %v, want [realpath /home/user/esc]", seRealpathFallback.calls[1].Cmd)
	}

	// M3: Read redacts secrets (raw, base64, URL-encoded) via Redactor before returning bytes.
	secret := "sbx_super_secret_token_xyz"
	b64 := base64.StdEncoding.EncodeToString([]byte(secret))
	seRed := &scriptedExec{t: t, steps: []scriptedStep{
		{stdout: []byte("/home/user/out.log\n"), code: 0},
		{stdout: []byte("regular file\n"), code: 0},
		{stdout: []byte("raw=" + secret + " b64=" + b64 + "\n"), code: 0},
	}}
	res, err := execSandboxFileOpWithRedactor(ctx, seRed, "c1", "read", "/home/user/out.log", nil, 0, 0, redact.New([]string{secret}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(res.GetData()), secret) || strings.Contains(string(res.GetData()), b64) {
		t.Fatalf("secret leaked in file read: %q", string(res.GetData()))
	}
	if string(res.GetData()) != "raw=*** b64=***\n" {
		t.Fatalf("redacted read = %q, want raw=*** b64=***\\n", string(res.GetData()))
	}
}

func TestExecSandboxListTruncation(t *testing.T) {
	ctx := context.Background()

	// L1 Tier 1: >2 MiB output from GNU find -printf returns parsed complete entries + Truncated: true.
	var bigGNU bytes.Buffer
	rec := "f\t12\t644\t1700000001.0\t/home/user/" + strings.Repeat("a", 200) + "\x00"
	for int64(bigGNU.Len()) <= sandboxMaxListBytes+1024 {
		bigGNU.WriteString(rec)
	}
	seGNU := &scriptedExec{t: t, steps: []scriptedStep{{stdout: bigGNU.Bytes(), code: 0}}}
	res, err := execSandboxListFiles(ctx, seGNU, "c1", "/home/user", 2)
	if err != nil {
		t.Fatalf("GNU list over 2MiB err = %v", err)
	}
	if !res.GetTruncated() || len(res.GetEntries()) == 0 {
		t.Fatalf("GNU list expected Truncated=true and >0 entries, got truncated=%v entries=%d", res.GetTruncated(), len(res.GetEntries()))
	}

	// L1 Tier 2: >2 MiB output from BusyBox find returns parsed complete lines + Truncated: true.
	var bigBB bytes.Buffer
	line := "/home/user/" + strings.Repeat("b", 200) + "\n"
	for int64(bigBB.Len()) <= sandboxMaxListBytes+1024 {
		bigBB.WriteString(line)
	}
	var statOut bytes.Buffer
	for i := 0; i < 200; i++ {
		statOut.WriteString("regular file\t10\t644\t1700000000\t/home/user/b\n")
	}
	steps := []scriptedStep{
		{code: 1},                        // GNU find -printf fails on BusyBox
		{stdout: bigBB.Bytes(), code: 0}, // BusyBox find exceeds 2 MiB
	}
	for i := 0; i < 6; i++ {
		steps = append(steps, scriptedStep{stdout: statOut.Bytes(), code: 0})
	}
	seBB := &scriptedExec{t: t, steps: steps}
	resBB, err := execSandboxListFiles(ctx, seBB, "c1", "/home/user", 2)
	if err != nil {
		t.Fatalf("BusyBox list over 2MiB err = %v", err)
	}
	if !resBB.GetTruncated() || len(resBB.GetEntries()) == 0 {
		t.Fatalf("BusyBox list expected Truncated=true and >0 entries, got truncated=%v entries=%d", resBB.GetTruncated(), len(resBB.GetEntries()))
	}
}

func TestRunSandboxExecInContainerKillOnGVisorTimeout(t *testing.T) {
	// H8: Under gVisor/Podman ExecInspect returns Running=true, PID=0. KillExecTree returns
	// ErrExecNotVisibleOnHost, and runSandboxExec falls back to in-container tagged kill with
	// _BERTH_EXEC_ID passed strictly as positional $1 after "--".
	se := &scriptedExec{
		t: t,
		steps: []scriptedStep{
			{hang: true, running: true, pid: 0}, // timed-out user exec (gVisor hides PID)
			{code: 0},                           // in-container kill script exec
		},
	}
	var toEnd *agentpb.SandboxExecOutput
	err := runSandboxExec(context.Background(), se, "c1", []string{"sleep", "60"}, "/home/user", nil, nil,
		60*time.Millisecond, 1024, redact.New(nil), func(o *agentpb.SandboxExecOutput) bool {
			if o.GetEof() {
				toEnd = o
			}
			return true
		})
	if err != nil {
		t.Fatal(err)
	}
	if toEnd == nil || !toEnd.GetTimedOut() || toEnd.GetExitCode() != 124 {
		t.Fatalf("timeout end = %+v", toEnd)
	}
	se.mu.Lock()
	defer se.mu.Unlock()
	if len(se.calls) != 2 {
		t.Fatalf("expected 2 exec calls (user exec + in-container kill), got %d: %+v", len(se.calls), se.calls)
	}
	var tag string
	for _, e := range se.calls[0].Env {
		if v, ok := strings.CutPrefix(e, "_BERTH_EXEC_ID="); ok {
			tag = v
		}
	}
	if len(tag) != 32 {
		t.Fatalf("expected 32-hex _BERTH_EXEC_ID env in user exec, got %q (env=%v)", tag, se.calls[0].Env)
	}
	killCmd := se.calls[1].Cmd
	if len(killCmd) != 5 || killCmd[0] != "/bin/sh" || killCmd[1] != "-c" || killCmd[2] != sandboxKillTaggedScript || killCmd[3] != "--" || killCmd[4] != tag {
		t.Fatalf("in-container kill cmd = %v, want fixed script with positional tag %q", killCmd, tag)
	}
}

func TestSandboxProxySecretsAndLazyHydration(t *testing.T) {
	// M1: proxy secrets include URL, password, user:pass, and base64(user:pass).
	proxy := &SandboxProxyConfig{
		URL:      "http://sbx_1:proxypass123@172.30.0.1:41234",
		Username: "sbx_1",
		Password: "proxypass123",
	}
	got := sandboxProxySecrets(proxy)
	wantBasic := base64.StdEncoding.EncodeToString([]byte("sbx_1:proxypass123"))
	for _, want := range []string{proxy.URL, "proxypass123", "sbx_1:proxypass123", wantBasic} {
		if !slices.Contains(got, want) {
			t.Fatalf("sandboxProxySecrets missing %q: %v", want, got)
		}
	}

	// M1: lazy hydration from ContainerInspect after agent restart (r.redact empty).
	// Image-baked Dockerfile ENV vars (PYTHON_VERSION, NODE_VERSION, GOLANG_VERSION, GOPATH,
	// RUST_VERSION) are NOT in LabelRedactEnv and must not be over-redacted.
	r := &Runtime{redact: map[string][]string{}}
	ins := container.InspectResponse{
		Config: &container.Config{
			Labels: map[string]string{LabelRedactEnv: "API_KEY,HTTP_PROXY"},
			Env: []string{
				"API_KEY=super_secret_api_key",
				"HTTP_PROXY=http://sbx_1:proxypass123@172.30.0.1:41234",
				"NODE_ENV=production",
				"PORT=3000",
				"PYTHON_VERSION=3.13.3",
				"NODE_VERSION=22.14.0",
				"GOLANG_VERSION=1.25.1",
				"GOPATH=/go",
				"RUST_VERSION=1.86.0",
			},
		},
	}
	red := r.sandboxRedactor("sbx_1", ins, map[string]string{"EXEC_SECRET": "per_exec_tok_99"})
	masked := red.String("k=super_secret_api_key auth=" + wantBasic + " pair=sbx_1:proxypass123 ex=per_exec_tok_99 env=production port=3000 py=3.13.3 node=22.14.0 go=1.25.1 path=/go rust=1.86.0")
	if strings.Contains(masked, "super_secret_api_key") || strings.Contains(masked, wantBasic) || strings.Contains(masked, "proxypass123") || strings.Contains(masked, "per_exec_tok_99") {
		t.Fatalf("lazy hydrated redactor leaked secret: %q", masked)
	}
	for _, keep := range []string{"env=production", "port=3000", "py=3.13.3", "node=22.14.0", "go=1.25.1", "path=/go", "rust=1.86.0"} {
		if !strings.Contains(masked, keep) {
			t.Fatalf("lazy hydrated redactor over-redacted %q: %q", keep, masked)
		}
	}

	// Empty LabelRedactEnv (no user env vars) must not redact image-baked ENV vars either.
	rNoUserEnv := &Runtime{redact: map[string][]string{}}
	insNoUserEnv := container.InspectResponse{
		Config: &container.Config{
			Labels: map[string]string{},
			Env: []string{
				"PYTHON_VERSION=3.13.3",
				"GOLANG_VERSION=1.25.1",
				"GOPATH=/go",
				"RUST_VERSION=1.86.0",
			},
		},
	}
	redNoUserEnv := rNoUserEnv.sandboxRedactor("sbx_2", insNoUserEnv, nil)
	sample := "python 3.13.3 go1.25.1 /go rustc 1.86.0"
	if got := redNoUserEnv.String(sample); got != sample {
		t.Fatalf("no-user-env sandbox over-redacted image env: got %q, want %q", got, sample)
	}
}

func TestClaimedWarmNameRoundTripAndSnapshotKeyValidation(t *testing.T) {
	name := claimedWarmName("org_abc", "sbx_xyz123", 1700009999)
	org, sbx, dl, ok := parseClaimedWarmName("/" + name)
	if !ok || org != "org_abc" || sbx != "sbx_xyz123" || dl != 1700009999 {
		t.Fatalf("parseClaimedWarmName(%q) = %q %q %d %v", name, org, sbx, dl, ok)
	}
	if _, _, _, ok := parseClaimedWarmName("/berth-sbx-warm-12345678"); ok {
		t.Fatal("unclaimed warm name parsed as claimed")
	}
	if err := validateSnapshotKey("org_1/sandboxes/snap_1.tar.gz.enc"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "/leading", "a/../b", "a//b", "a b"} {
		if err := validateSnapshotKey(bad); err == nil {
			t.Fatalf("accepted bad snapshot key %q", bad)
		}
	}
}

type handlerRoundTripper struct{ h http.Handler }

func (rt handlerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.h.ServeHTTP(rec, r)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

func newUnixDockerServer(t *testing.T, handler http.Handler) *client.Client {
	t.Helper()
	cli, err := client.New(
		client.WithHost("http://docker.test"),
		client.WithHTTPClient(&http.Client{Transport: handlerRoundTripper{h: handler}}),
		client.WithAPIVersion("1.51"),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	return cli
}

func TestCreateSandboxRefusesMissingRunsc(t *testing.T) {
	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			_, _ = w.Write([]byte("[]"))
			return
		}
		http.NotFound(w, r)
	}))
	r := &Runtime{
		cli:    cli,
		engine: engine.Config{Kind: engine.Docker},
		log:    slog.New(slog.DiscardHandler),
		pulls:  NewPullLedger("", slog.New(slog.DiscardHandler)),
		redact: map[string][]string{},
	}
	r.runscAt = time.Now()
	r.runscHave = false

	_, err := r.CreateSandbox(context.Background(), &agentpb.CreateSandbox{
		SandboxId:        "sbx_norunsc",
		OrgId:            "org_a",
		Image:            "alpine:3.21",
		NetworkMode:      "isolated",
		UseRunsc:         true,
		HardDeadlineUnix: time.Now().Add(time.Hour).Unix(),
	}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "runsc") {
		t.Fatalf("expected runsc refusal without silent fallback, got err=%v", err)
	}
}

func TestPodmanPerSandboxNetworkLifecycle(t *testing.T) {
	// C2: On Podman, each sandbox gets a dedicated per-sandbox bridge (berth-sbx-<id>,
	// interface bsx-<8hex> <= 15 chars) with isolate=true and EnableIPv6=false.
	var mu sync.Mutex
	type netCreateReq struct {
		Name       string
		Options    map[string]string
		EnableIPv6 *bool
		Labels     map[string]string
	}
	created := map[string]netCreateReq{}
	removed := []string{}
	failCreate := false

	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/networks/"):
			name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			if _, ok := created[name]; !ok {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "not found"})
				return
			}
			_ = json.NewEncoder(w).Encode(network.Inspect{
				Network: network.Network{
					ID:     "net_" + name,
					Name:   name,
					Driver: "bridge",
					IPAM:   network.IPAM{Config: []network.IPAMConfig{{Gateway: netip.MustParseAddr("10.89.1.1")}}},
				},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/networks/create"):
			if failCreate {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "netavark failed"})
				return
			}
			var body netCreateReq
			_ = json.NewDecoder(r.Body).Decode(&body)
			created[body.Name] = body
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "net_" + body.Name})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/networks"):
			var list []network.Summary
			for name := range created {
				list = append(list, network.Summary{
					Network: network.Network{
						ID:     "net_" + name,
						Name:   name,
						Labels: created[name].Labels,
					},
				})
			}
			// Include shared network too — must never be reaped as orphan.
			list = append(list, network.Summary{Network: network.Network{ID: "net_shared", Name: SandboxNetworkName}})
			_ = json.NewEncoder(w).Encode(list)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/networks/"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			removed = append(removed, id)
			for k := range created {
				if k == id || "net_"+k == id {
					delete(created, k)
				}
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			// Only sbx_active has a live container; sbx_orphan has none.
			_ = json.NewEncoder(w).Encode([]container.Summary{{
				ID:     "ctr_active",
				Labels: map[string]string{LabelSandbox: "sbx_active"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))

	r := &Runtime{
		cli:    cli,
		engine: engine.Config{Kind: engine.Podman},
		log:    slog.New(slog.DiscardHandler),
	}

	netName, bridgeName, gw, err := r.EnsureSandboxNetworkFor(context.Background(), "sbx_active")
	if err != nil {
		t.Fatal(err)
	}
	if netName != "berth-sbx-sbx_active" {
		t.Fatalf("network name = %q, want berth-sbx-sbx_active", netName)
	}
	if !strings.HasPrefix(bridgeName, "bsx-") || len(bridgeName) > 15 {
		t.Fatalf("podman bridge name = %q (must match bsx-+ and <=15 chars)", bridgeName)
	}
	if gw != netip.MustParseAddr("10.89.1.1") {
		t.Fatalf("gateway = %v", gw)
	}
	mu.Lock()
	req1 := created["berth-sbx-sbx_active"]
	mu.Unlock()
	if req1.Options["isolate"] != "true" || req1.Options["com.docker.network.bridge.name"] != bridgeName {
		t.Fatalf("podman network options = %v", req1.Options)
	}
	if req1.EnableIPv6 == nil || *req1.EnableIPv6 {
		t.Fatalf("EnableIPv6 must be explicitly false, got %v", req1.EnableIPv6)
	}

	// Create a second per-sandbox network that has no container (orphan), then reap orphans.
	if _, _, _, err := r.EnsureSandboxNetworkFor(context.Background(), "sbx_orphan"); err != nil {
		t.Fatal(err)
	}
	if reaped := r.ReapOrphanSandboxNetworks(context.Background()); reaped != 1 {
		t.Fatalf("ReapOrphanSandboxNetworks = %d, want 1", reaped)
	}
	mu.Lock()
	_, activeStillExists := created["berth-sbx-sbx_active"]
	_, orphanStillExists := created["berth-sbx-sbx_orphan"]
	mu.Unlock()
	if !activeStillExists || orphanStillExists {
		t.Fatalf("after reap: active=%v orphan=%v (removed=%v)", activeStillExists, orphanStillExists, removed)
	}

	// Fail-closed: network creation error propagates and never falls back to shared bridge.
	mu.Lock()
	failCreate = true
	mu.Unlock()
	if _, _, _, err := r.EnsureSandboxNetworkFor(context.Background(), "sbx_fail"); err == nil {
		t.Fatal("expected EnsureSandboxNetworkFor to fail closed on NetworkCreate error")
	}

	// On Docker, EnsureSandboxNetworkFor uses shared berth-sandbox (bsx-egress) with enable_icc=false.
	mu.Lock()
	failCreate = false
	mu.Unlock()
	rDocker := &Runtime{
		cli:    cli,
		engine: engine.Config{Kind: engine.Docker},
		log:    slog.New(slog.DiscardHandler),
	}
	netD, brD, _, err := rDocker.EnsureSandboxNetworkFor(context.Background(), "sbx_docker1")
	if err != nil {
		t.Fatal(err)
	}
	if netD != SandboxNetworkName || brD != SandboxBridgeName {
		t.Fatalf("docker sandbox net = %q bridge = %q", netD, brD)
	}
	mu.Lock()
	reqD := created[SandboxNetworkName]
	mu.Unlock()
	if reqD.Options["com.docker.network.bridge.enable_icc"] != "false" || reqD.EnableIPv6 == nil || *reqD.EnableIPv6 {
		t.Fatalf("docker sandbox net opts=%v ipv6=%v", reqD.Options, reqD.EnableIPv6)
	}
}

func TestDestroySandboxOrgScoping(t *testing.T) {
	// H4: DestroySandbox checks berth.org FIRST and returns ErrSandboxNotFound without
	// removing containers or networks when orgID does not match.
	var mu sync.Mutex
	var removedContainers, removedNetworks []string
	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes"):
			_, _ = w.Write([]byte(`{"Volumes":[]}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]container.Summary{{
				ID: "ctr_owned",
				Labels: map[string]string{
					LabelManaged: "1",
					LabelSandbox: "sbx_1",
					LabelOrg:     "org_owner",
				},
			}})
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/"):
			removedContainers = append(removedContainers, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/networks/"):
			removedNetworks = append(removedNetworks, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	r := &Runtime{
		cli:    cli,
		engine: engine.Config{Kind: engine.Podman},
		log:    slog.New(slog.DiscardHandler),
		redact: map[string][]string{"sbx:sbx_1": {"secret"}},
	}

	if err := r.DestroySandbox(context.Background(), "sbx_1", "org_attacker"); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("wrong-org DestroySandbox err = %v, want ErrSandboxNotFound", err)
	}
	mu.Lock()
	if len(removedContainers) != 0 || len(removedNetworks) != 0 {
		t.Fatalf("wrong-org destroy touched engine: containers=%v networks=%v", removedContainers, removedNetworks)
	}
	mu.Unlock()

	// Matching org succeeds and removes container + per-sandbox network.
	if err := r.DestroySandbox(context.Background(), "sbx_1", "org_owner"); err != nil {
		t.Fatalf("owner DestroySandbox err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(removedContainers) != 1 || len(removedNetworks) != 1 {
		t.Fatalf("expected 1 container + 1 podman network removed, got containers=%v networks=%v", removedContainers, removedNetworks)
	}
}

func TestListAllowlistSandboxesIPv4AndIPv6(t *testing.T) {
	// C3 & H2: ListAllowlistSandboxes discovers surviving allowlist containers and collects
	// BOTH IPv4 and IPv6 addresses, bridge names, and egress allowlist domains.
	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			_ = json.NewEncoder(w).Encode([]container.Summary{
				{
					ID:    "ctr_al",
					State: container.StateRunning,
					Labels: map[string]string{
						LabelManaged:        "1",
						LabelSandbox:        "sbx_al1",
						LabelOrg:            "org_a",
						LabelSandboxNetwork: "allowlist",
						LabelSandboxEgress:  "api.github.com,*.npmjs.org",
					},
					NetworkSettings: &container.NetworkSettingsSummary{
						Networks: map[string]*network.EndpointSettings{
							"berth-sbx-sbx_al1": {
								NetworkID:         "net_al1",
								IPAddress:         netip.MustParseAddr("10.89.2.5"),
								GlobalIPv6Address: netip.MustParseAddr("fd00:1234::5"),
							},
						},
					},
				},
				{
					ID:    "ctr_inet",
					State: container.StateRunning,
					Labels: map[string]string{
						LabelManaged:        "1",
						LabelSandbox:        "sbx_inet1",
						LabelOrg:            "org_a",
						LabelSandboxNetwork: "internet",
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))

	got, err := ListAllowlistSandboxes(context.Background(), cli, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].SandboxID != "sbx_al1" {
		t.Fatalf("ListAllowlistSandboxes = %+v", got)
	}
	if got[0].Bridge != SandboxPerBridgeName("berth-sbx-sbx_al1") {
		t.Fatalf("bridge = %q, want %q", got[0].Bridge, SandboxPerBridgeName("berth-sbx-sbx_al1"))
	}
	if !slices.Contains(got[0].IPs, netip.MustParseAddr("10.89.2.5")) || !slices.Contains(got[0].IPs, netip.MustParseAddr("fd00:1234::5")) {
		t.Fatalf("expected both IPv4 and IPv6 addresses, got %v", got[0].IPs)
	}
	if !slices.Equal(got[0].Domains, []string{"api.github.com", "*.npmjs.org"}) {
		t.Fatalf("domains = %v", got[0].Domains)
	}
}

func TestSyncSandboxPoolRuntimeLabelAndEviction(t *testing.T) {
	// L2: Warm pool containers are labeled with berth.sandbox.runtime=runsc|standard,
	// and SyncSandboxPool evicts warm containers whose runtime does not match desired.
	var mu sync.Mutex
	removed := []string{}
	createdLabels := []map[string]string{}
	var createdHealthcheck *container.HealthConfig

	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]container.Summary{
				{
					ID:    "warm_old_std",
					Names: []string{"/berth-sbx-warm-11111111"},
					State: container.StateRunning,
					Labels: map[string]string{
						LabelManaged:        "1",
						LabelSandboxWarm:    "1",
						LabelImageRef:       "alpine:3.21",
						LabelSandboxRuntime: sandboxRuntimeLabel(""),
					},
				},
			})
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/"):
			removed = append(removed, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:img"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
			var body struct {
				Labels      map[string]string       `json:"Labels"`
				Healthcheck *container.HealthConfig `json:"Healthcheck"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			createdLabels = append(createdLabels, body.Labels)
			createdHealthcheck = body.Healthcheck
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "warm_new_runsc"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			var lbls map[string]string
			if len(createdLabels) > 0 {
				lbls = createdLabels[len(createdLabels)-1]
			}
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:         "warm_new_runsc",
				Config:     &container.Config{Labels: lbls},
				HostConfig: &container.HostConfig{Runtime: RuntimeGVisor},
			})
		default:
			http.NotFound(w, r)
		}
	}))

	pulls := NewPullLedger("", slog.New(slog.DiscardHandler))
	pulls.record("sha256:img", principalAnyone)
	r := &Runtime{
		cli:       cli,
		engine:    engine.Config{Kind: engine.Docker},
		log:       slog.New(slog.DiscardHandler),
		pulls:     pulls,
		runscAt:   time.Now(),
		runscHave: true,
	}
	if err := r.SyncSandboxPool(context.Background(), &agentpb.SandboxPoolSync{
		WarmPool: map[string]int32{"alpine:3.21": 1},
		UseRunsc: true,
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(removed, "warm_old_std") {
		t.Fatalf("expected standard warm container to be evicted when UseRunsc=true; removed=%v", removed)
	}
	if len(createdLabels) != 1 || createdLabels[0][LabelSandboxRuntime] != sandboxRuntimeLabel(RuntimeGVisor) {
		t.Fatalf("expected new warm container labeled %s=%s, got %v", LabelSandboxRuntime, sandboxRuntimeLabel(RuntimeGVisor), createdLabels)
	}
	if createdHealthcheck == nil || !slices.Equal(createdHealthcheck.Test, []string{"NONE"}) {
		t.Fatalf("expected warm container healthcheck disabled [NONE], got %+v", createdHealthcheck)
	}
}

func TestSandboxRejectsReservedImageLabels(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	forbiddenLabels := []map[string]string{
		{LabelInstance: "inst_forged"},
		{LabelSystem: "1"},
		{LabelSandboxWarm: "1"},
		{LabelRedactEnv: "NONE"},
		{"berth.otel.enabled": "1"},
		{"BERTH.INSTANCE": "upper"},
		{"Berth.Org": "org_a"},
		{LabelOrg: "org_other"},
	}

	for _, imgLabels := range forbiddenLabels {
		var createCalled bool
		cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
				_, _ = w.Write([]byte("[]"))
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id":     "sha256:forged",
					"Config": map[string]any{"Labels": imgLabels},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
				createCalled = true
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "ctr_bad"})
			default:
				http.NotFound(w, r)
			}
		}))
		pulls := NewPullLedger("", slog.New(slog.DiscardHandler))
		pulls.record("sha256:forged", principalAnyone)
		rt := &Runtime{
			cli:    cli,
			engine: engine.Config{Kind: engine.Docker},
			log:    slog.New(slog.DiscardHandler),
			pulls:  pulls,
			sbxNow: func() time.Time { return now },
		}
		_, err := rt.CreateSandbox(context.Background(), &agentpb.CreateSandbox{
			SandboxId:        "sbx_lbl",
			OrgId:            "org_a",
			Image:            "evil.example/custom:latest",
			NetworkMode:      "isolated",
			HardDeadlineUnix: now.Add(time.Hour).Unix(),
		}, nil, nil)
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("imgLabels=%v: err = %v, want ErrInvalid", imgLabels, err)
		}
		if createCalled {
			t.Fatalf("imgLabels=%v: ContainerCreate was called despite forbidden image label", imgLabels)
		}
	}

	// Matching berth.org (Berth-built image) and ordinary non-berth labels are allowed on fresh sandboxes.
	{
		var createdLabels map[string]string
		cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
				_, _ = w.Write([]byte("[]"))
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id": "sha256:owned",
					"Config": map[string]any{"Labels": map[string]string{
						LabelOrg:                      "org_a",
						"org.opencontainers.image.os": "linux",
					}},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
				var body struct {
					Labels map[string]string `json:"Labels"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				createdLabels = body.Labels
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "ctr_ok"})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
				w.WriteHeader(http.StatusNoContent)
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
				_ = json.NewEncoder(w).Encode(container.InspectResponse{
					ID:     "ctr_ok",
					Config: &container.Config{Labels: createdLabels},
					State:  &container.State{Running: true},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		pulls := NewPullLedger("", slog.New(slog.DiscardHandler))
		pulls.record("sha256:owned", principalAnyone)
		rt := &Runtime{
			cli:    cli,
			engine: engine.Config{Kind: engine.Docker},
			log:    slog.New(slog.DiscardHandler),
			pulls:  pulls,
			sbxNow: func() time.Time { return now },
		}
		res, err := rt.CreateSandbox(context.Background(), &agentpb.CreateSandbox{
			SandboxId:        "sbx_owned",
			OrgId:            "org_a",
			Image:            "registry.example/org_a/app:1",
			NetworkMode:      "isolated",
			HardDeadlineUnix: now.Add(time.Hour).Unix(),
		}, nil, nil)
		if err != nil || res.GetContainerId() != "ctr_ok" {
			t.Fatalf("org-owned image create = %+v, %v", res, err)
		}
	}

	// Defense-in-depth: post-create inspect detects an unexpected leaked berth.* label, removes
	// the container before starting it, and returns ErrInvalid.
	{
		var started, removed bool
		var createdLabels map[string]string
		cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
				_, _ = w.Write([]byte("[]"))
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/"):
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:clean"})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
				var body struct {
					Labels map[string]string `json:"Labels"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				createdLabels = body.Labels
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "ctr_leak"})
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
				leaked := map[string]string{}
				for k, v := range createdLabels {
					leaked[k] = v
				}
				leaked[LabelInstance] = "leaked_inst"
				_ = json.NewEncoder(w).Encode(container.InspectResponse{
					ID:     "ctr_leak",
					Config: &container.Config{Labels: leaked},
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
				started = true
				w.WriteHeader(http.StatusNoContent)
			case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/"):
				removed = true
				w.WriteHeader(http.StatusNoContent)
			default:
				http.NotFound(w, r)
			}
		}))
		pulls := NewPullLedger("", slog.New(slog.DiscardHandler))
		pulls.record("sha256:clean", principalAnyone)
		rt := &Runtime{
			cli:    cli,
			engine: engine.Config{Kind: engine.Docker},
			log:    slog.New(slog.DiscardHandler),
			pulls:  pulls,
			sbxNow: func() time.Time { return now },
		}
		_, err := rt.CreateSandbox(context.Background(), &agentpb.CreateSandbox{
			SandboxId:        "sbx_leak",
			OrgId:            "org_a",
			Image:            "alpine:3.21",
			NetworkMode:      "isolated",
			HardDeadlineUnix: now.Add(time.Hour).Unix(),
		}, nil, nil)
		if !errors.Is(err, ErrInvalid) || started || !removed {
			t.Fatalf("post-create leak: err=%v started=%v removed=%v", err, started, removed)
		}
	}

	// Warm pool containers reject ALL berth.* image labels (including berth.org).
	for _, imgLabels := range []map[string]string{
		{LabelOrg: "org_a"},
		{LabelInstance: "x"},
		{LabelSystem: "1"},
		{LabelSandboxWarm: "1"},
		{LabelRedactEnv: "NONE"},
	} {
		cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id":     "sha256:warmbad",
					"Config": map[string]any{"Labels": imgLabels},
				})
				return
			}
			http.NotFound(w, r)
		}))
		rt := &Runtime{
			cli:    cli,
			engine: engine.Config{Kind: engine.Docker},
			log:    slog.New(slog.DiscardHandler),
			pulls:  NewPullLedger("", slog.New(slog.DiscardHandler)),
		}
		if _, err := rt.createWarmContainer(context.Background(), "bad.example/warm:1", ""); !errors.Is(err, ErrInvalid) {
			t.Fatalf("warm imgLabels=%v: err = %v, want ErrInvalid", imgLabels, err)
		}
	}
}

func TestSandboxDisablesInheritedHealthcheck(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	proxy := &SandboxProxyConfig{URL: "http://sbx_1:tok@172.30.0.1:4000", Username: "sbx_1", Password: "tok"}
	for _, mode := range []string{"isolated", "internet", "allowlist"} {
		var p *SandboxProxyConfig
		if mode == "allowlist" {
			p = proxy
		}
		opts, err := sandboxCreateOptionsAt(&agentpb.CreateSandbox{
			SandboxId:        "sbx_hc",
			OrgId:            "org_a",
			Image:            "custom/image:latest",
			NetworkMode:      mode,
			HardDeadlineUnix: now.Add(time.Hour).Unix(),
		}, "", p, now)
		if err != nil {
			t.Fatalf("mode %s: %v", mode, err)
		}
		if opts.Config.Healthcheck == nil || !slices.Equal(opts.Config.Healthcheck.Test, []string{"NONE"}) {
			t.Fatalf("mode %s: Healthcheck = %+v, want [NONE]", mode, opts.Config.Healthcheck)
		}
	}
	warmOpts := sandboxWarmCreateOptions("berth-sbx-warm-1", "alpine:3.21", RuntimeGVisor, false, nil)
	if warmOpts.Config.Healthcheck == nil || !slices.Equal(warmOpts.Config.Healthcheck.Test, []string{"NONE"}) {
		t.Fatalf("warm Healthcheck = %+v, want [NONE]", warmOpts.Config.Healthcheck)
	}
}

func TestSandboxRedactionExclusionsHardRule5(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	// 1. User-supplied secrets under PORT (non-numeric), PREVIEW_URL, PR_NUMBER, BERTH, and
	// (in isolated/internet modes) NO_PROXY/no_proxy MUST be included in LabelRedactEnv, while
	// numeric PORT=8080, NODE_ENV=production, and agent-overwritten HOME/TMPDIR are excluded.
	isoReq := &agentpb.CreateSandbox{
		SandboxId:        "sbx_red1",
		OrgId:            "org_a",
		Image:            "python:3.13-slim",
		NetworkMode:      "isolated",
		HardDeadlineUnix: now.Add(time.Hour).Unix(),
		Env: map[string]string{
			"PORT":        "sk_live_secret_port_999",
			"APP_PORT":    "8080",
			"NODE_ENV":    "production",
			"PREVIEW_URL": "https://user:previewpass@example.com",
			"PR_NUMBER":   "ghp_secret_pr_token",
			"BERTH":       "berth_secret_val",
			"NO_PROXY":    "noproxy_secret_val",
			"no_proxy":    "noproxy_lower_secret",
			"HOME":        "ignored_overwritten_home",
			"TMPDIR":      "ignored_overwritten_tmp",
		},
	}
	isoOpts, err := sandboxCreateOptionsAt(isoReq, "", nil, now)
	if err != nil {
		t.Fatal(err)
	}
	isoKeys := strings.Split(isoOpts.Config.Labels[LabelRedactEnv], ",")
	for _, want := range []string{"BERTH", "NO_PROXY", "PORT", "PREVIEW_URL", "PR_NUMBER", "no_proxy"} {
		if !slices.Contains(isoKeys, want) {
			t.Fatalf("isolated LabelRedactEnv missing %q: %v", want, isoKeys)
		}
	}
	for _, skip := range []string{"APP_PORT", "NODE_ENV", "HOME", "TMPDIR"} {
		if slices.Contains(isoKeys, skip) {
			t.Fatalf("isolated LabelRedactEnv unexpectedly included %q: %v", skip, isoKeys)
		}
	}

	// In allowlist mode, NO_PROXY and no_proxy ARE overwritten by agent to localhost,127.0.0.1,::1,
	// so they are excluded from LabelRedactEnv (preventing false redaction of "localhost"), while
	// PORT=sk_live_... and PREVIEW_URL/PR_NUMBER/BERTH remain in LabelRedactEnv.
	alReq := &agentpb.CreateSandbox{
		SandboxId:        "sbx_red2",
		OrgId:            "org_a",
		Image:            "python:3.13-slim",
		NetworkMode:      "allowlist",
		EgressAllowlist:  []string{"pypi.org"},
		HardDeadlineUnix: now.Add(time.Hour).Unix(),
		Env: map[string]string{
			"PORT":     "8080",
			"NO_PROXY": "user_val",
			"no_proxy": "user_val_lower",
			"BERTH":    "berth_secret_val",
		},
	}
	alProxy := &SandboxProxyConfig{URL: "http://sbx_red2:ptok@172.30.0.1:41234", Username: "sbx_red2", Password: "ptok"}
	alOpts, err := sandboxCreateOptionsAt(alReq, "", alProxy, now)
	if err != nil {
		t.Fatal(err)
	}
	alKeys := strings.Split(alOpts.Config.Labels[LabelRedactEnv], ",")
	if slices.Contains(alKeys, "PORT") || slices.Contains(alKeys, "NO_PROXY") || slices.Contains(alKeys, "no_proxy") {
		t.Fatalf("allowlist LabelRedactEnv unexpectedly included public/overwritten key: %v", alKeys)
	}
	if !slices.Contains(alKeys, "BERTH") {
		t.Fatalf("allowlist LabelRedactEnv missing BERTH: %v", alKeys)
	}

	// 2. Post-restart hydration via sandboxRedactor redacts all LabelRedactEnv secrets while still
	// keeping OCI Dockerfile ENV vars (not in LabelRedactEnv) unredacted.
	r := &Runtime{redact: map[string][]string{}}
	ins := container.InspectResponse{
		Config: &container.Config{
			Labels: isoOpts.Config.Labels,
			Env: append(append([]string(nil), isoOpts.Config.Env...),
				"PYTHON_VERSION=3.13.3",
				"GOPATH=/go",
			),
		},
	}
	execProxyPass := "exec_proxy_secret_77"
	execProxyBasic := base64.StdEncoding.EncodeToString([]byte("puser:" + execProxyPass))
	extraEnv := map[string]string{
		"PORT":           "sk_live_exec_port_secret",
		"APP_PORT":       "9090",
		"PREVIEW_URL":    "https://u:exec_prev@host",
		"PR_NUMBER":      "ghp_exec_pr",
		"BERTH":          "exec_berth_secret",
		"HOME":           "exec_home_secret",
		"TMPDIR":         "exec_tmp_secret",
		"NO_PROXY":       "exec_noproxy_secret",
		"no_proxy":       "exec_noproxy_lower",
		"HTTP_PROXY":     "http://puser:" + execProxyPass + "@proxy.example:8080",
		"_BERTH_EXEC_ID": "internal_exec_tag_keep",
	}
	red := r.sandboxRedactor("sbx_red1", ins, extraEnv)
	sample := strings.Join([]string{
		"cport=sk_live_secret_port_999",
		"cprev=https://user:previewpass@example.com",
		"cpr=ghp_secret_pr_token",
		"cberth=berth_secret_val",
		"cnoproxy=noproxy_secret_val",
		"eport=sk_live_exec_port_secret",
		"eprev=https://u:exec_prev@host",
		"epr=ghp_exec_pr",
		"eberth=exec_berth_secret",
		"ehome=exec_home_secret",
		"etmp=exec_tmp_secret",
		"enp=exec_noproxy_secret",
		"enpl=exec_noproxy_lower",
		"eproxy_pass=" + execProxyPass,
		"eproxy_pair=puser:" + execProxyPass,
		"eproxy_b64=" + execProxyBasic,
		"keep_port=8080",
		"keep_exec_port=9090",
		"keep_py=3.13.3",
		"keep_go=/go",
		"keep_tag=internal_exec_tag_keep",
	}, " ")
	masked := red.String(sample)
	for _, secret := range []string{
		"sk_live_secret_port_999", "previewpass", "ghp_secret_pr_token", "berth_secret_val", "noproxy_secret_val",
		"sk_live_exec_port_secret", "exec_prev", "ghp_exec_pr", "exec_berth_secret",
		"exec_home_secret", "exec_tmp_secret", "exec_noproxy_secret", "exec_noproxy_lower",
		execProxyPass, execProxyBasic,
	} {
		if strings.Contains(masked, secret) {
			t.Fatalf("secret %q leaked in %q", secret, masked)
		}
	}
	for _, keep := range []string{"keep_port=8080", "keep_exec_port=9090", "keep_py=3.13.3", "keep_go=/go", "keep_tag=internal_exec_tag_keep"} {
		if !strings.Contains(masked, keep) {
			t.Fatalf("public/image value %q over-redacted in %q", keep, masked)
		}
	}
}

func TestSyncSandboxPoolDoesNotBlockSandboxOpsDuringPullOrCreate(t *testing.T) {
	pullEntered := make(chan struct{})
	releasePull := make(chan struct{})
	createEntered := make(chan struct{})
	releaseCreate := make(chan struct{})

	var mu sync.Mutex
	var createdLabels map[string]string
	pulled := false

	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes"):
			_, _ = w.Write([]byte(`{"Volumes":[]}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/"):
			mu.Lock()
			isPulled := pulled
			mu.Unlock()
			if !isPulled {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "not found"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:warmimg"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create"):
			close(pullEntered)
			<-releasePull
			mu.Lock()
			pulled = true
			mu.Unlock()
			_, _ = w.Write([]byte(`{"status":"Pull complete"}` + "\n"))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
			var body struct {
				Labels map[string]string `json:"Labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			createdLabels = body.Labels
			mu.Unlock()
			close(createEntered)
			<-releaseCreate
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "warm_ctr_1"})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			mu.Lock()
			lbls := createdLabels
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:     "warm_ctr_1",
				Config: &container.Config{Labels: lbls},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))

	rt := &Runtime{
		cli:        cli,
		engine:     engine.Config{Kind: engine.Docker},
		log:        slog.New(slog.DiscardHandler),
		pulls:      NewPullLedger("", slog.New(slog.DiscardHandler)),
		warmClaims: map[string]warmClaim{},
	}

	syncDone := make(chan error, 1)
	go func() {
		syncDone <- rt.SyncSandboxPool(context.Background(), &agentpb.SandboxPoolSync{
			WarmPool: map[string]int32{"alpine:3.21": 1},
		})
	}()

	// Wait until SyncSandboxPool is blocked inside network image pull.
	<-pullEntered
	opDone := make(chan error, 1)
	go func() {
		opDone <- rt.DestroySandbox(context.Background(), "sbx_other", "org_a")
	}()
	select {
	case err := <-opDone:
		if err != nil {
			t.Fatalf("DestroySandbox during image pull err = %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		close(releasePull)
		close(releaseCreate)
		t.Fatal("DestroySandbox blocked while SyncSandboxPool was pulling image")
	}
	close(releasePull)

	// Wait until SyncSandboxPool is blocked inside createWarmContainer.
	<-createEntered
	findDone := make(chan error, 1)
	go func() {
		_, _, err := rt.findSandboxContainer(context.Background(), "sbx_other2", "org_a")
		findDone <- err
	}()
	select {
	case err := <-findDone:
		if err != nil {
			t.Fatalf("findSandboxContainer during createWarmContainer err = %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		close(releaseCreate)
		t.Fatal("findSandboxContainer blocked while SyncSandboxPool was creating warm container")
	}
	close(releaseCreate)

	if err := <-syncDone; err != nil {
		t.Fatalf("SyncSandboxPool err = %v", err)
	}
}

func TestCreateSandboxBeforeSnapshotHookAndRollbackOrder(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var mu sync.Mutex
	var events []string
	var createdLabels map[string]string

	cli := newUnixDockerServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:snapimg"})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/networks/"):
			_ = json.NewEncoder(w).Encode(network.Inspect{
				Network: network.Network{
					ID:     "net_sbx",
					Name:   SandboxNetworkName,
					Driver: "bridge",
					IPAM:   network.IPAM{Config: []network.IPAMConfig{{Gateway: netip.MustParseAddr("172.30.0.1")}}},
				},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
			var body struct {
				Labels map[string]string `json:"Labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			createdLabels = body.Labels
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "ctr_snap1"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			events = append(events, "start")
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:     "ctr_snap1",
				Config: &container.Config{Labels: createdLabels},
				State:  &container.State{Running: true},
				NetworkSettings: &container.NetworkSettings{
					Networks: map[string]*network.EndpointSettings{
						SandboxNetworkName: {IPAddress: netip.MustParseAddr("172.30.0.9")},
					},
				},
			})
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/containers/"):
			events = append(events, "container_remove")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))

	pulls := NewPullLedger("", slog.New(slog.DiscardHandler))
	pulls.record("sha256:snapimg", principalAnyone)
	rt := &Runtime{
		cli:     cli,
		engine:  engine.Config{Kind: engine.Docker},
		log:     slog.New(slog.DiscardHandler),
		pulls:   pulls,
		redact:  map[string][]string{},
		sbxPrev: map[string]sandboxCPUSample{"ctr_snap1": {total: 1, at: now}},
		sbxNow:  func() time.Time { return now },
	}

	var gotIPs []netip.Addr
	hooks := &SandboxCreateHooks{
		BeforeSnapshot: func(_ context.Context, _ string, ips []netip.Addr) error {
			mu.Lock()
			events = append(events, "before_snapshot")
			gotIPs = append([]netip.Addr(nil), ips...)
			mu.Unlock()
			return nil
		},
		OnRollback: func(_ context.Context) {
			mu.Lock()
			events = append(events, "on_rollback")
			mu.Unlock()
		},
	}

	// Pass an invalid SnapshotKey so restoreSandboxSnapshot fails immediately AFTER BeforeSnapshot.
	_, err := rt.CreateSandbox(context.Background(), &agentpb.CreateSandbox{
		SandboxId:        "sbx_snap_hook",
		OrgId:            "org_a",
		Image:            "alpine:3.21",
		NetworkMode:      "allowlist",
		EgressAllowlist:  []string{"pypi.org"},
		HardDeadlineUnix: now.Add(time.Hour).Unix(),
		SnapshotS3:       &agentpb.S3Target{Endpoint: "https://s3.example", Bucket: "b"},
		SnapshotKey:      "../invalid",
	}, &SandboxProxyConfig{
		URL:      "http://sbx_snap_hook:tok@172.30.0.1:41234",
		Username: "sbx_snap_hook",
		Password: "tok",
	}, hooks)
	if err == nil || !strings.Contains(err.Error(), "restore sandbox snapshot") {
		t.Fatalf("expected snapshot restore error, got %v", err)
	}
	mu.Lock()
	ev := append([]string(nil), events...)
	ips := append([]netip.Addr(nil), gotIPs...)
	mu.Unlock()
	if !slices.Equal(ips, []netip.Addr{netip.MustParseAddr("172.30.0.9")}) {
		t.Fatalf("BeforeSnapshot ips = %v, want [172.30.0.9]", ips)
	}
	wantOrder := []string{"start", "before_snapshot", "container_remove", "on_rollback"}
	if !slices.Equal(ev, wantOrder) {
		t.Fatalf("event order = %v, want %v", ev, wantOrder)
	}
	rt.statsMu.Lock()
	_, leakedPrev := rt.sbxPrev["ctr_snap1"]
	rt.statsMu.Unlock()
	if leakedPrev {
		t.Fatal("rollback did not remove ctr_snap1 from sbxPrev")
	}
}
