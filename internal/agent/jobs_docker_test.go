//go:build docker

package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

// TestJobsDocker runs real one-off job containers and HTTP deliveries. Run it against a
// throwaway daemon (dind): DOCKER_HOST=tcp://127.0.0.1:28202, and BERTH_TEST_BACKEND_IP set to
// the dind container's address so published ports are reachable from the test process.
// Everything it creates carries berth.test=1 and a run label and is removed afterwards.
func TestJobsDocker(t *testing.T) {
	ctx := context.Background()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	run := hex.EncodeToString(b)
	backend := os.Getenv("BERTH_TEST_BACKEND_IP")
	if backend == "" {
		backend = "127.0.0.1"
	}
	rt, err := docker.New(ctx, docker.Options{BackendIP: backend, ExtraLabels: map[string]string{docker.LabelTest: "1", "berth.test.run": run}})
	if err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	cli := rt.Client()
	netName := "berth-envjob" + run
	t.Cleanup(func() {
		c := context.Background()
		list, _ := cli.ContainerList(c, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "berth.test.run="+run)})
		for _, it := range list.Items {
			_, _ = cli.ContainerRemove(c, it.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
		_, _ = cli.NetworkRemove(c, netName, client.NetworkRemoveOptions{})
		rt.Close()
	})
	for _, img := range []string{"busybox:latest", "traefik/whoami:latest"} {
		if _, err := cli.ImageInspect(ctx, img); err != nil {
			if err := rt.PullImage(ctx, img, nil); err != nil {
				t.Fatalf("pull %s: %v", img, err)
			}
		}
	}
	if err := rt.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: netName}); err != nil {
		t.Fatal(err)
	}
	s := newSink()
	d := newTestDispatcher(t, &fakeRuntime{}, s)
	d.rt = rt
	d.jobSem = make(chan struct{}, 8)
	d.httpSem = make(chan struct{}, 8)
	secret := "sk_job_" + run + "Zz7"
	job := func(id, runID string, argv []string, timeout int32) *agentpb.PanelMessage {
		return &agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_RunJob{RunJob: &agentpb.RunJob{
			JobId: "crj_x", RunId: runID, TimeoutSeconds: timeout, StopGraceSeconds: 1,
			Container: &agentpb.RunContainer{Image: "busybox:latest", Network: netName, Command: argv,
				Env:    map[string]string{"SECRET": secret, "PORT": "8080"},
				Labels: map[string]string{"berth.org": "org_t", "berth.service": "svc_t"}, MemoryMb: 64},
		}}}
	}
	gone := func(t *testing.T, runID string) {
		t.Helper()
		list, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", docker.LabelJob+"="+runID)})
		if err != nil || len(list.Items) != 0 {
			t.Fatalf("job container of %s left behind (%v)", runID, err)
		}
	}

	t.Run("exit code and redacted output", func(t *testing.T) {
		rid := "run_env" + run
		d.handle(ctx, ctx, job("j1", rid, []string{"env"}, 30))
		res := s.nextResult(t, "j1")
		if !res.GetOk() || res.GetRunJob().GetExitCode() != 0 || res.GetRunJob().GetTimedOut() {
			t.Fatalf("%+v", res)
		}
		logs, eof := s.logs("j1")
		if !eof || strings.Contains(logs, secret) || !strings.Contains(logs, "SECRET=***") || !strings.Contains(logs, "PORT=8080") {
			t.Fatalf("logs %q", logs)
		}
		gone(t, rid)

		d.handle(ctx, ctx, job("j2", "run_false"+run, []string{"false"}, 30))
		if r := s.nextResult(t, "j2"); !r.GetOk() || r.GetRunJob().GetExitCode() != 1 {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		rid := "run_slow" + run
		start := time.Now()
		d.handle(ctx, ctx, job("j3", rid, []string{"sleep", "60"}, 2))
		res := s.nextResult(t, "j3")
		if !res.GetOk() || !res.GetRunJob().GetTimedOut() || res.GetRunJob().GetExitCode() != -1 || time.Since(start) > 20*time.Second {
			t.Fatalf("%+v after %s", res, time.Since(start))
		}
		gone(t, rid)
	})

	t.Run("cancel and listed while running", func(t *testing.T) {
		rid := "run_cancel" + run
		d.handle(ctx, ctx, job("j4", rid, []string{"sleep", "60"}, 600))
		deadline := time.Now().Add(20 * time.Second)
		for {
			jobs, err := rt.ListJobs(ctx)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, j := range jobs {
				found = found || (j.GetRunId() == rid && j.GetState() == "running")
			}
			if found {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("running job not listed")
			}
			time.Sleep(100 * time.Millisecond)
		}
		managed, _ := rt.ListManaged(ctx)
		for _, m := range managed {
			if strings.Contains(m.GetContainerId(), rid) || m.GetInstanceId() == "" {
				t.Fatalf("a job container is listed as an instance: %+v", m)
			}
		}
		d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "c4", Cmd: &agentpb.PanelMessage_CancelJob{CancelJob: &agentpb.CancelJob{RunId: rid}}})
		res := s.nextResult(t, "j4")
		if !res.GetOk() || !res.GetRunJob().GetCancelled() {
			t.Fatalf("%+v", res)
		}
		gone(t, rid)
	})

	t.Run("removed run is refused", func(t *testing.T) {
		rid := "run_removed" + run
		if err := rt.RemoveJob(ctx, rid); err != nil {
			t.Fatal(err)
		}
		_, err := rt.RunJob(ctx, job("x", rid, []string{"true"}, 10).GetRunJob(), nil, func(docker.LogLine) {})
		if err == nil || !strings.Contains(err.Error(), "removed by the panel") {
			t.Fatalf("err %v", err)
		}
	})

	t.Run("leftover of a restart", func(t *testing.T) {
		rid := "run_left" + run
		_, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Name: docker.JobContainerName(rid),
			Config: &container.Config{Image: "busybox:latest", Cmd: []string{"sleep", "60"},
				Labels: map[string]string{docker.LabelJob: rid, docker.LabelManaged: "1", docker.LabelOrg: "org_t", docker.LabelTest: "1", "berth.test.run": run}}})
		if err != nil {
			t.Fatal(err)
		}
		_, err = rt.RunJob(ctx, job("x", rid, []string{"true"}, 10).GetRunJob(), nil, func(docker.LogLine) {})
		if !errors.Is(err, docker.ErrJobRestarted) {
			t.Fatalf("err %v", err)
		}
		gone(t, rid)
	})

	t.Run("RemoveContainer by job run id stops a running job", func(t *testing.T) {
		rid := "run_rm" + run
		d.handle(ctx, ctx, job("j5", rid, []string{"sleep", "60"}, 600))
		time.Sleep(time.Second)
		d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "r5", Cmd: &agentpb.PanelMessage_Remove{Remove: &agentpb.RemoveContainer{JobRunId: rid}}})
		if r := s.nextResult(t, "r5"); !r.GetOk() {
			t.Fatalf("%+v", r)
		}
		if r := s.nextResult(t, "j5"); !r.GetOk() || !r.GetRunJob().GetCancelled() {
			t.Fatalf("%+v", r)
		}
		gone(t, rid)
	})

	t.Run("invoke http", func(t *testing.T) {
		inst := "ins_inv" + run
		res, err := rt.RunContainer(ctx, &agentpb.RunContainer{InstanceId: inst, Image: "traefik/whoami:latest", Name: "berth-test-inv-" + run,
			ContainerPort: 80, Env: map[string]string{"SECRET": secret}})
		if err != nil {
			t.Fatal(err)
		}
		addr := res.GetBackendAddr()
		time.Sleep(500 * time.Millisecond)
		d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "h1", Cmd: &agentpb.PanelMessage_InvokeHttp{InvokeHttp: &agentpb.InvokeHTTP{
			BackendAddr: addr, Method: "POST", Path: "/cron?x=1", Body: []byte("{}"),
			Headers: map[string]string{"Authorization": "Bearer tok_" + run, "X-Echo": secret, "Berth-Source": "cron", "Berth-Signature": "t=1,v1=sig" + run},
		}}})
		r := s.nextResult(t, "h1")
		ir := r.GetInvokeHttp()
		snip := string(ir.GetBodySnippet())
		if !r.GetOk() || ir.GetStatus() != 200 || ir.GetError() != "" {
			t.Fatalf("%+v", r)
		}
		if strings.Contains(snip, "tok_"+run) || strings.Contains(snip, secret) || strings.Contains(snip, "sig"+run) || !strings.Contains(snip, "Berth-Source: cron") || !strings.Contains(snip, "POST /cron?x=1") {
			t.Fatalf("snippet %q", snip)
		}
		host, _, _ := strings.Cut(addr, ":")
		d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "h2", Cmd: &agentpb.PanelMessage_InvokeHttp{InvokeHttp: &agentpb.InvokeHTTP{
			BackendAddr: host + ":2375", Method: "GET", Path: "/version"}}}) // the daemon itself
		if r := s.nextResult(t, "h2"); r.GetOk() || !strings.Contains(r.GetError(), "not the address of a running instance") {
			t.Fatalf("%+v", r)
		}
	})
}
