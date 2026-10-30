//go:build docker

package build

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	bkclient "github.com/moby/buildkit/client"
	gateway "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/util/progress/progressui"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
	"github.com/tonistiigi/fsutil"
)

// The daemon can answer ListWorkers even when its nested runc cannot start a frontend.
// Use a malformed plan to prove the frontend starts and reads the session mount without
// depending on language-tool downloads or an application's base images.
func TestRailpackFrontendStandardGateway(t *testing.T) {
	e := newEnv(t)
	b := e.builder(Config{Mode: ModeStandard})
	org := e.org("frontend")
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	var logs logBuf
	out := newLineWriter(NewRedactor(nil), logs.write)
	defer out.Flush()
	bk, release, err := b.daemons.acquire(ctx, pool{org: org}, out)
	if err != nil {
		t.Fatalf("prepare daemon: %v\n%s", err, logs.String())
	}
	defer release()
	assertStandardBuildkitIsolation(t, ctx, b, org)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, railpackPlanFile), []byte("{invalid plan"), 0o600); err != nil {
		t.Fatal(err)
	}
	planFS, err := fsutil.NewFS(dir)
	if err != nil {
		t.Fatal(err)
	}
	status := make(chan *bkclient.SolveStatus)
	display, err := progressui.NewDisplay(out, progressui.PlainMode)
	if err != nil {
		t.Fatal(err)
	}
	displayed := make(chan struct{})
	go func() {
		defer close(displayed)
		_, _ = display.UpdateFrom(context.WithoutCancel(ctx), status)
	}()
	_, err = bk.Build(ctx, bkclient.SolveOpt{
		LocalMounts: map[string]fsutil.FS{"dockerfile": planFS},
	}, "berth", func(ctx context.Context, c gateway.Client) (*gateway.Result, error) {
		return c.Solve(ctx, gateway.SolveRequest{
			Frontend: "gateway.v0",
			FrontendOpt: map[string]string{
				"source":   b.cfg.RailpackFrontend,
				"filename": railpackPlanFile,
			},
		})
	}, status)
	<-displayed
	out.Flush()
	if err == nil || !strings.Contains(err.Error(), "failed to parse railpack plan") {
		// This daemon belongs only to this test, with no tenant secrets or other builds.
		var stderr bytes.Buffer
		if stream, logErr := e.docker.ContainerLogs(ctx, b.daemons.containerName(pool{org: org}), client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "80"}); logErr == nil {
			_, _ = stdcopy.StdCopy(&stderr, &stderr, stream)
			_ = stream.Close()
		}
		t.Fatalf("frontend never returned the expected plan parse error: %v\n%s\ndaemon:\n%s", err, logs.String(), stderr.String())
	}
}

func assertStandardBuildkitIsolation(t *testing.T, ctx context.Context, b *Builder, org string) {
	t.Helper()
	name := b.daemons.containerName(pool{org: org})
	ins, err := b.docker.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctr := ins.Container
	if ctr.HostConfig == nil || ctr.HostConfig.Privileged || string(ctr.HostConfig.NetworkMode) != name || string(ctr.HostConfig.CgroupnsMode) != "private" {
		t.Fatalf("daemon lost its private namespaces or gained privileged mode: %+v", ctr.HostConfig)
	}
	if len(ctr.Mounts) != 1 || ctr.Mounts[0].Type != "volume" || len(ctr.HostConfig.PortBindings) != 0 {
		t.Fatal("daemon must have only its cache volume and no published ports")
	}
	if ctr.Config.Labels[labelRuntime] != b.daemons.spec(ModeStandard).runtimeKey() {
		t.Fatal("daemon runtime configuration identity was not recorded")
	}
	ex, err := b.docker.ExecCreate(ctx, name, client.ExecCreateOptions{Cmd: []string{"cat", "/proc/self/status"}, AttachStdout: true, AttachStderr: true})
	if err != nil {
		t.Fatal(err)
	}
	att, err := b.docker.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var status bytes.Buffer
	_, err = stdcopy.StdCopy(&status, &status, att.Reader)
	att.Close()
	if err != nil {
		t.Fatal(err)
	}
	insExec, err := b.docker.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
	if err != nil || insExec.ExitCode != 0 {
		t.Fatalf("read daemon capabilities: exit %d: %v", insExec.ExitCode, err)
	}
	for _, field := range []string{"CapEff:", "CapBnd:"} {
		found := false
		for _, line := range strings.Split(status.String(), "\n") {
			words := strings.Fields(line)
			if len(words) == 2 && words[0] == field {
				caps, err := strconv.ParseUint(words[1], 16, 64)
				const required = uint64(1<<12 | 1<<21) // NET_ADMIN and SYS_ADMIN
				if err != nil || caps&required != required {
					t.Fatalf("daemon %s lacks nested runc capabilities: %s", field, words[1])
				}
				found = true
			}
		}
		if !found {
			t.Fatalf("daemon status omitted %s", field)
		}
	}
}
