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
