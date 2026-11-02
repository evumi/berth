//go:build docker

package docker

import (
	"context"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

// Incident 2026-11-01: `docker kill --signal=USR1` (a diagnostic opening the Node inspector)
// cancelled the restart manager, so a later abort (134) left the container exited although its
// policy is on-failure:5. RecoverContainer starts it again, and the fresh start re-arms the
// restart manager: the next crash is restarted by Docker itself.
func TestRecoverContainerAfterSignalCancelledRestarts(t *testing.T) {
	r, run := newTestRuntime(t, imgBusybox)
	ctx := context.Background()
	inst := "recover-" + run
	res, err := r.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: inst, Image: imgBusybox, Name: "berth-test-recover-" + run,
		Command: []string{"sh", "-c", `trap "" USR1; sleep 3; exit 134`},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := res.GetContainerId()

	got, err := r.RecoverContainer(ctx, &agentpb.RecoverContainer{InstanceId: inst, ContainerId: id})
	if err != nil || got.GetOutcome() != RecoverRunning {
		t.Fatalf("running container: %+v, %v", got, err)
	}
	if got, err := r.RecoverContainer(ctx, &agentpb.RecoverContainer{InstanceId: "other-" + run, ContainerId: id}); err != nil || got.GetOutcome() != RecoverMismatch {
		t.Fatalf("other instance: %+v, %v", got, err)
	}

	if _, err := r.cli.ContainerKill(ctx, id, client.ContainerKillOptions{Signal: "USR1"}); err != nil {
		t.Fatal(err)
	}
	waitState(t, r, id, func(s string, restarts int) bool { return s == "exited" }, "exited without restart")
	ins, _ := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if ins.Container.RestartCount != 0 {
		t.Fatalf("Docker restarted it %d times; the kill should have cancelled that", ins.Container.RestartCount)
	}

	got, err = r.RecoverContainer(ctx, &agentpb.RecoverContainer{InstanceId: inst, ContainerId: id})
	if err != nil || got.GetOutcome() != RecoverStarted || got.GetExitCode() != 134 || got.GetState() != "exited" {
		t.Fatalf("recover: %+v, %v", got, err)
	}
	// The recovered container crashes again after 3 s; Docker restarts it now.
	waitState(t, r, id, func(s string, restarts int) bool { return restarts >= 1 }, "restarted by Docker after recovery")

	// RemoveInstance wins over a late recovery.
	if err := r.RemoveInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if got, err := r.RecoverContainer(ctx, &agentpb.RecoverContainer{InstanceId: inst, ContainerId: id}); err != nil || got.GetOutcome() != RecoverNotFound {
		t.Fatalf("removed instance: %+v, %v", got, err)
	}
}

func waitState(t *testing.T, r *Runtime, id string, ok func(state string, restarts int) bool, what string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		ins, err := r.cli.ContainerInspect(context.Background(), id, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if ok(string(ins.Container.State.Status), ins.Container.RestartCount) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: state %s, restarts %d", what, ins.Container.State.Status, ins.Container.RestartCount)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// A live PID with a broken readiness endpoint must not be mistaken for recovery.
func TestRecoverRunningUnhealthyContainer(t *testing.T) {
	r, run := newTestRuntime(t, imgBusybox)
	ctx := context.Background()
	inst := "health-" + run
	res, err := r.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: inst, Image: imgBusybox, Name: "berth-test-health-" + run, ContainerPort: 8080,
		Command: []string{"sh", "-c", "mkdir -p /tmp/www; echo ready > /tmp/www/ready; exec httpd -f -p 8080 -h /tmp/www"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := res.GetContainerId()
	req := &agentpb.RecoverContainer{InstanceId: inst, ContainerId: id, InspectOnly: true, GraceSeconds: 1,
		Health: &agentpb.CheckHealth{ContainerId: id, BackendAddr: res.GetBackendAddr(), Path: "/ready", StartTimeoutSeconds: 2, TimeoutSeconds: 1, HealthyThreshold: 1},
	}
	if got, err := r.RecoverContainer(ctx, req); err != nil || got.GetOutcome() != "healthy" {
		t.Fatalf("initial health: %v %v", got, err)
	}
	ex, err := r.cli.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: []string{"rm", "/tmp/www/ready"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.cli.ExecStart(ctx, ex.ID, client.ExecStartOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, err := r.RecoverContainer(ctx, req); err != nil || got.GetOutcome() != "unhealthy" {
		t.Fatalf("live unhealthy process: %v %v", got, err)
	}
	before, _ := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	req.InspectOnly = false
	if got, err := r.RecoverContainer(ctx, req); err != nil || got.GetOutcome() != RecoverStarted {
		t.Fatalf("restart unhealthy: %v %v", got, err)
	}
	req.InspectOnly = true
	if got, err := r.RecoverContainer(ctx, req); err != nil || got.GetOutcome() != "healthy" {
		t.Fatalf("verify restart: %v %v", got, err)
	}
	after, _ := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if before.Container.State.StartedAt == after.Container.State.StartedAt {
		t.Fatal("did not actually restart")
	}
	if after.Container.HostConfig.RestartPolicy.Name != "on-failure" || after.Container.HostConfig.RestartPolicy.MaximumRetryCount != 5 {
		t.Fatal("restart policy changed")
	}
}
