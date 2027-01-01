package sandboxes

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/scheduler"
)

func TestNewStartupValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		in    core.SandboxStartupInput
		field string
	}{
		"no argv":        {core.SandboxStartupInput{}, "startup.argv"},
		"empty program":  {core.SandboxStartupInput{Argv: []string{"", "x"}}, "startup.argv"},
		"nul":            {core.SandboxStartupInput{Argv: []string{"a", "b\x00"}}, "startup.argv"},
		"too many args":  {core.SandboxStartupInput{Argv: slices.Repeat([]string{"a"}, maxExecArgs+1)}, "startup.argv"},
		"relative cwd":   {core.SandboxStartupInput{Argv: []string{"a"}, Cwd: "src"}, "startup.cwd"},
		"unclean cwd":    {core.SandboxStartupInput{Argv: []string{"a"}, Cwd: "/home/../etc"}, "startup.cwd"},
		"unknown policy": {core.SandboxStartupInput{Argv: []string{"a"}, Restart: "sometimes"}, "startup.restart"},
	} {
		t.Run(name, func(t *testing.T) {
			var in *InputError
			if _, err := newStartup(&tc.in); !errors.As(err, &in) || in.Field != tc.field {
				t.Fatalf("err = %v, want field %s", err, tc.field)
			}
		})
	}
	st, err := newStartup(&core.SandboxStartupInput{Argv: []string{"/bin/app"}})
	if err != nil || st.spec.Cwd != sandboxHomeDir || st.spec.Restart != core.SandboxRestartAlways {
		t.Fatalf("defaults = %+v, %v", st.spec, err)
	}
}

func TestStartupIsSavedSealedAndSentOnEveryStart(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const secret = "startup-secret-value"
	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Template: "debian", StorageMode: core.SandboxStorageVolume, LifecycleMode: core.SandboxLifecyclePersistent, IdleAction: core.SandboxIdleStop,
		Startup: &core.SandboxStartupInput{Argv: []string{"/bin/app", "--serve"}, Env: map[string]string{"APP_TOKEN": secret}, Restart: core.SandboxRestartOnFailure},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sbx.StartupEnvCiphertext) != 0 || len(sbx.Startup.Env) != 1 || sbx.Startup.Env[0].Last4 != "alue" {
		t.Fatalf("returned startup = %+v", sbx.Startup)
	}
	stored := f.st.sandboxes[sbx.ID]
	if !strings.HasPrefix(string(stored.StartupEnvCiphertext), "enc:") {
		t.Fatal("startup env is not sealed")
	}
	if !f.picker.lastReq.RequireStartup {
		t.Fatal("placement ignored the startup process")
	}
	if _, err := f.mgr.Stop(ctx, "org_a", "usr_1", sbx.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.mgr.Start(ctx, "org_a", "usr_1", sbx.ID); err != nil {
		t.Fatal(err)
	}
	var specs []*agentpb.CreateSandbox
	for _, c := range f.agents.calls {
		if s := c.msg.GetCreateSandbox(); s != nil {
			specs = append(specs, s)
		}
		if s := c.msg.GetStartSandbox(); s != nil {
			specs = append(specs, s.GetSpec())
		}
	}
	if len(specs) != 2 {
		t.Fatalf("got %d specs, want create and start", len(specs))
	}
	for i, s := range specs {
		st := s.GetStartup()
		if !slices.Equal(st.GetArgv(), []string{"/bin/app", "--serve"}) || st.GetEnv()["APP_TOKEN"] != secret || st.GetRestart() != "on-failure" {
			t.Fatalf("spec %d startup = %v", i, st)
		}
		if !slices.Contains(s.GetRedact(), secret) {
			t.Fatalf("spec %d does not redact the startup env", i)
		}
	}
}

func TestBosunTemplateDefaults(t *testing.T) {
	for _, key := range []string{"bosun-claude-code", "bosun-codex"} {
		f := newFixture(t)
		sbx, err := f.mgr.Create(context.Background(), "org_a", "usr_1", CreateInput{Template: key})
		if err != nil {
			t.Fatal(err)
		}
		if sbx.CPUMilli != 1000 || sbx.MemoryMB != 2048 || sbx.DiskMB != 10240 || sbx.NetworkMode != core.SandboxNetworkInternet ||
			sbx.StorageMode != core.SandboxStorageVolume || sbx.LifecycleMode != core.SandboxLifecyclePersistent || sbx.IdleAction != core.SandboxIdleStop {
			t.Fatalf("%s defaults = %+v", key, sbx)
		}
		if sbx.Startup == nil || !slices.Equal(sbx.Startup.Argv, []string{"/usr/local/bin/bosun", "daemon"}) || sbx.Startup.Restart != core.SandboxRestartAlways {
			t.Fatalf("%s startup = %+v", key, sbx.Startup)
		}
		if !slices.Equal(f.picker.lastReq.Architectures, []string{"amd64"}) {
			t.Fatalf("%s placed without an architecture", key)
		}
	}
	for image, want := range map[string]bool{
		"ghcr.io/evumi/berth-sandbox-bosun-codex:v1":               true,
		"ghcr.io/evumi/berth-sandbox-bosun-codex@sha256:abc":       true,
		"ghcr.io/evumi/berth-sandbox-bosun-claude-code:1@sha256:a": true,
		"ghcr.io/evumi/berth-sandbox-codex:latest":                 false,
		"localhost:5000/app":                                       false,
	} {
		if got := len(imageArchitectures(image)) > 0; got != want {
			t.Errorf("imageArchitectures(%q) limited = %v, want %v", image, got, want)
		}
	}
}

func TestAttachStartupStatus(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	sbx := &core.Sandbox{ID: "sbx_1", OrgID: "org_a", NodeID: "node_1", Status: core.SandboxRunning, Startup: &core.SandboxStartup{Argv: []string{"a"}}}
	f.agents.fail(func(_ context.Context, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if op := cmd.GetSandboxProcessOp(); op.GetOp() != "get" || op.GetProcessId() != core.SandboxStartupProcessID {
			t.Errorf("unexpected command %v", cmd)
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_SandboxProcess{SandboxProcess: &agentpb.SandboxProcessResult{
			Process: &agentpb.SandboxProcessInfo{Id: "startup", Status: "backoff", ExitCode: 137, StartedUnix: 10, ExitedUnix: 20, NextRestartUnix: 22, RestartCount: 3},
		}}}, nil
	})
	f.mgr.AttachStartupStatus(ctx, sbx)
	st := sbx.Startup.Status
	if st.State != "backoff" || st.ExitCode == nil || *st.ExitCode != 137 || st.RestartCount != 3 || st.NextRestartAt.Unix() != 22 {
		t.Fatalf("status = %+v", st)
	}
	f.agents.fail(func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return nil, context.DeadlineExceeded
	})
	f.mgr.AttachStartupStatus(ctx, sbx)
	if sbx.Startup.Status.State != "unknown" || sbx.Startup.Status.ExitCode != nil {
		t.Fatalf("unreachable node status = %+v", sbx.Startup.Status)
	}
	sbx.Status = core.SandboxStopped
	f.mgr.AttachStartupStatus(ctx, sbx)
	if sbx.Startup.Status.State != "stopped" {
		t.Fatalf("stopped sandbox status = %+v", sbx.Startup.Status)
	}
}

func TestPlacementErrorsReachTheCaller(t *testing.T) {
	for _, want := range []error{scheduler.ErrNoSandboxArchNode, scheduler.ErrNoSandboxStartupNode} {
		f := newFixture(t)
		f.picker.err = errors.Join(want, scheduler.ErrNoNode)
		_, err := f.mgr.Create(context.Background(), "org_a", "usr_1", CreateInput{Template: "bosun-codex"})
		if err == nil || !strings.Contains(err.Error(), want.Error()) {
			t.Fatalf("err = %v, want %v", err, want)
		}
	}
}

func TestUpdateImage(t *testing.T) {
	ctx := context.Background()
	p := func(s string) *string { return &s }
	f, sbx := volumeFixture(t, core.SandboxIdleStop)
	update := func(in UpdateInput) (*core.Sandbox, error) {
		return f.mgr.UpdateImage(ctx, "org_a", "usr_1", sbx.ID, in)
	}
	var state *StateError
	var input *InputError
	if _, err := update(UpdateInput{Image: p("debian:14")}); !errors.As(err, &state) {
		t.Fatalf("running sandbox: %v, want StateError", err)
	}
	if _, err := f.mgr.Stop(ctx, "org_a", "usr_1", sbx.ID); err != nil {
		t.Fatal(err)
	}
	for name, in := range map[string]UpdateInput{
		"nothing":        {},
		"two sources":    {Image: p("debian:14"), Template: p("debian")},
		"reserved image": {Image: p(f.registryAddr + "/x:1")},
		"bad template":   {Template: p("nope")},
	} {
		if _, err := update(in); !errors.As(err, &input) {
			t.Errorf("%s: %v, want InputError", name, err)
		}
	}
	if _, err := update(UpdateInput{Image: p("debian:14"), RegistryCredentialID: p("rcr_other")}); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("unknown credential: %v, want not found", err)
	}
	if _, err := f.mgr.UpdateImage(WithProjectScope(ctx, "prj_a"), "org_a", "usr_1", sbx.ID, UpdateInput{TemplateID: p("sbt_x")}); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("project-scoped custom template: %v, want not found", err)
	}
	if _, err := f.mgr.UpdateImage(ctx, "org_b", "usr_1", sbx.ID, UpdateInput{Image: p("debian:14")}); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("other org: %v, want not found", err)
	}

	got, err := update(UpdateInput{Image: p("debian:14")})
	if err != nil || got.ID != sbx.ID || got.Image != "debian:14" || got.VolumeName != sbx.VolumeName {
		t.Fatalf("update = %+v, %v", got, err)
	}

	// The new image cannot be pulled: the volume stays and the old image starts again.
	f.agents.reset()
	f.agents.fail(func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return &agentpb.CommandResult{Error: "pull debian:14: manifest unknown"}, nil
	})
	if _, err := f.mgr.Start(ctx, "org_a", "usr_1", sbx.ID); err == nil {
		t.Fatal("start with a missing image must fail")
	}
	f.requireKept(t, sbx.ID, core.SandboxStopped)
	f.agents.reset()
	if _, err := update(UpdateInput{Image: p("debian:13-slim")}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.mgr.Start(ctx, "org_a", "usr_1", sbx.ID); err != nil {
		t.Fatal(err)
	}
	spec := f.agents.calls[len(f.agents.calls)-1].msg.GetStartSandbox().GetSpec()
	if spec.GetImage() != "debian:13-slim" || spec.GetVolumeName() != sbx.VolumeName {
		t.Fatalf("start spec = %v", spec)
	}
}

func TestUpdateImageChecksNodeArchitecture(t *testing.T) {
	ctx := context.Background()
	tpl := "bosun-codex"
	for arch, ok := range map[string]bool{"amd64": true, "arm64": false, "": false} {
		f, sbx := volumeFixture(t, core.SandboxIdleStop)
		f.st.nodes["node_1"] = &core.Node{ID: "node_1", Arch: arch}
		if _, err := f.mgr.Stop(ctx, "org_a", "usr_1", sbx.ID); err != nil {
			t.Fatal(err)
		}
		_, err := f.mgr.UpdateImage(ctx, "org_a", "usr_1", sbx.ID, UpdateInput{Template: &tpl})
		if (err == nil) != ok {
			t.Errorf("arch %q: err = %v, want ok=%v", arch, err, ok)
		}
	}
}

func TestOnlyCodexMachinesMayNestSandboxes(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		in   CreateInput
		want bool
	}{
		{CreateInput{Template: "bosun-codex"}, true},
		{CreateInput{Template: "bosun-claude-code"}, false},
		{CreateInput{Template: "codex"}, false},
		{CreateInput{Image: "ghcr.io/acme/berth-sandbox-bosun-codex:latest"}, false},
	} {
		f := newFixture(t)
		in := tc.in
		in.StorageMode, in.LifecycleMode = core.SandboxStorageVolume, core.SandboxLifecyclePersistent
		sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", in)
		if err != nil {
			t.Fatal(err)
		}
		if got := f.agents.calls[len(f.agents.calls)-1].msg.GetCreateSandbox().GetNestedSandbox(); got != tc.want {
			t.Errorf("create %+v: nested_sandbox = %v, want %v", tc.in, got, tc.want)
		}
		if _, err := f.mgr.Stop(ctx, "org_a", "usr_1", sbx.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.mgr.Start(ctx, "org_a", "usr_1", sbx.ID); err != nil {
			t.Fatal(err)
		}
		if got := f.agents.calls[len(f.agents.calls)-1].msg.GetStartSandbox().GetSpec().GetNestedSandbox(); got != tc.want {
			t.Errorf("start %+v: nested_sandbox = %v, want %v", tc.in, got, tc.want)
		}
	}
}
