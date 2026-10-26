//go:build docker

package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

type dockerExecer struct{ rt *docker.Runtime }

func (d dockerExecer) Exec(ctx context.Context, req *agentpb.ExecStart) (*ExecHandle, error) {
	p, err := d.rt.Exec(ctx, req)
	if err != nil {
		return nil, err
	}
	return &ExecHandle{Proc: p, Argv: p.Argv, Redact: p.Redact}, nil
}

// TestExecDocker opens real terminals in a busybox container: echo with redaction, resize, exit
// code, idle timeout, hangup on close, and refusals (system containers, other instances, no
// shell). Everything it creates carries berth.test=1 and a run label and is removed afterwards.
func TestExecDocker(t *testing.T) {
	ctx := context.Background()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	run := hex.EncodeToString(b)
	rt, err := docker.New(ctx, docker.Options{ExtraLabels: map[string]string{docker.LabelTest: "1", "berth.test.run": run}})
	if err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	cli := rt.Client()
	t.Cleanup(func() {
		c := context.Background()
		list, _ := cli.ContainerList(c, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "berth.test.run="+run)})
		for _, it := range list.Items {
			_, _ = cli.ContainerRemove(c, it.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
		rt.Close()
	})
	for _, img := range []string{"busybox:latest", "traefik/whoami:latest"} {
		if _, err := cli.ImageInspect(ctx, img); err != nil {
			if err := rt.PullImage(ctx, img, nil); err != nil {
				t.Fatalf("pull %s: %v", img, err)
			}
		}
	}
	secret := "sk_term_" + run + "Qq9"
	inst := "term-" + run
	res, err := rt.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: inst, Image: "busybox:latest", Name: "berth-test-term-" + run,
		Env: map[string]string{"API_KEY": secret}, Command: []string{"sleep", "600"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cid := res.GetContainerId()

	m, s := newTestExec(dockerExecer{rt}, execLimits{HangupGrace: 500 * time.Millisecond, DropGrace: 500 * time.Millisecond})
	m.log = slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("echo resize exit", func(t *testing.T) {
		m.start(ctx, "req_echo", &agentpb.ExecStart{InstanceId: inst, ContainerId: cid, Cols: 100, Rows: 30})
		waitReady(t, s, "req_echo")
		m.input(input("req_echo", "echo key=$API_KEY; stty size\r"))
		s.waitData(t, "req_echo", "30 100")
		s.waitData(t, "req_echo", "key=***")
		m.resize(&agentpb.ExecResize{StreamId: "req_echo", Cols: 120, Rows: 40})
		time.Sleep(200 * time.Millisecond)
		m.input(input("req_echo", "stty size\r"))
		s.waitData(t, "req_echo", "40 120")
		m.input(input("req_echo", "exit 7\r"))
		data, last := s.wait(t, "req_echo", 10*time.Second)
		if strings.Contains(data, secret) || strings.Contains(data, run+"Qq9") {
			t.Fatalf("secret leaked: %q", data)
		}
		if last.GetExitCode() != 7 || last.GetErrorCode() != "" {
			t.Fatalf("last %+v", last)
		}
	})

	t.Run("close hangs up", func(t *testing.T) {
		m.start(ctx, "req_close", &agentpb.ExecStart{InstanceId: inst, ContainerId: cid})
		waitReady(t, s, "req_close")
		m.input(input("req_close", "sleep 300\r"))
		time.Sleep(300 * time.Millisecond)
		m.close("req_close")
		_, last := s.wait(t, "req_close", 10*time.Second)
		waitGone(t, m, "req_close")
		if os.Geteuid() != 0 {
			// Signalling the exec needs root on the host; the session still ends and frees its slot.
			t.Logf("not root: the exec process may outlive the session (exit code %d)", last.GetExitCode())
			return
		}
		if last.GetExitCode() == -1 {
			t.Fatalf("exec process still running after close: %+v", last)
		}
		top, err := cli.ContainerTop(ctx, cid, client.ContainerTopOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range top.Processes {
			if strings.Contains(strings.Join(p, " "), "sleep 300") {
				t.Fatalf("job of the closed terminal survived: %v", p)
			}
		}
	})

	t.Run("idle timeout", func(t *testing.T) {
		mi, si := newTestExec(dockerExecer{rt}, execLimits{Idle: time.Second, HangupGrace: 500 * time.Millisecond, DropGrace: 500 * time.Millisecond})
		mi.start(ctx, "req_idle", &agentpb.ExecStart{InstanceId: inst, ContainerId: cid})
		waitReady(t, si, "req_idle")
		_, last := si.wait(t, "req_idle", 10*time.Second)
		if last.GetErrorCode() != execCodeIdle {
			t.Fatalf("last %+v", last)
		}
	})

	// containers the agent must never open a terminal in
	sys, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: "berth-test-envproxy-" + run,
		Config: &container.Config{Image: "busybox:latest", Cmd: []string{"sleep", "600"},
			Labels: map[string]string{"berth.system": "envproxy", docker.LabelTest: "1", "berth.test.run": run}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ContainerStart(ctx, sys.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	disguised, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: "berth-test-disguised-" + run,
		Config: &container.Config{Image: "busybox:latest", Cmd: []string{"sleep", "600"},
			Labels: map[string]string{"berth.system": "envproxy", docker.LabelInstance: "fake-" + run, docker.LabelTest: "1", "berth.test.run": run}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ContainerStart(ctx, disguised.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	scratch, err := rt.RunContainer(ctx, &agentpb.RunContainer{InstanceId: "noshell-" + run, Image: "traefik/whoami:latest", Name: "berth-test-noshell-" + run})
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct {
		req  *agentpb.ExecStart
		code string
	}{
		{&agentpb.ExecStart{InstanceId: "x", ContainerId: sys.ID}, execCodeNotFound},
		{&agentpb.ExecStart{InstanceId: "fake-" + run, ContainerId: disguised.ID}, execCodeNotFound},
		{&agentpb.ExecStart{InstanceId: "other-" + run, ContainerId: cid}, execCodeNotFound},
		{&agentpb.ExecStart{InstanceId: inst, ContainerId: "does-not-exist"}, execCodeNotFound},
		{&agentpb.ExecStart{InstanceId: "noshell-" + run, ContainerId: scratch.GetContainerId()}, execCodeNoShell},
		{&agentpb.ExecStart{InstanceId: inst, ContainerId: cid, Argv: []string{"/bin/bash"}}, execCodeNoShell},
	} {
		id := "req_refuse_" + string(rune('a'+i))
		m.start(ctx, id, c.req)
		_, last := s.wait(t, id, 10*time.Second)
		if last.GetErrorCode() != c.code {
			t.Errorf("%d: error_code %q, want %q", i, last.GetErrorCode(), c.code)
		}
	}
}
