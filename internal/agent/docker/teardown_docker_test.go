//go:build docker

package docker

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

// TestTeardownDocker: RemoveVolumes removes only the service's (or environment's) volumes and
// leaves one still in use; RemoveInstance removes a container whose start is still running and
// refuses a later start; RemoveNetwork checks ownership and attached containers.
func TestTeardownDocker(t *testing.T) {
	r, run := newTestRuntime(t)
	ctx := context.Background()
	org, svc, other := "org_t"+run, "svc_t"+run, "svc_o"+run
	scoped := "svc_evumi_" + strings.Map(func(r rune) rune { return 'a' + (r % 26) }, run)[:6]
	envA, envB := "env_a"+run, "env_b"+run
	names := []string{
		"berth-" + org + "-" + svc + "-" + envA + "-data",
		"berth-" + org + "-" + svc + "-" + envA + "-cache",
		"berth-" + org + "-" + svc + "-" + envB + "-data",
		"berth-" + org + "-" + other + "-" + envA + "-data",  // another service of the org
		"berth-" + org + "x-" + svc + "-" + envA + "-data",   // an org whose id extends this one
		"berth-" + org + "-" + scoped + "-" + envA + "-data", // an org-scoped service id
		"berth-" + org + "-" + scoped + "x-" + envA + "-data",
	}
	for _, n := range names {
		if _, err := r.cli.VolumeCreate(ctx, client.VolumeCreateOptions{Name: n, Labels: map[string]string{LabelTest: "1", "berth.test.run": run}}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, n := range names {
			_, _ = r.cli.VolumeRemove(context.Background(), n, client.VolumeRemoveOptions{Force: true})
		}
	})
	exists := func(n string) bool {
		_, err := r.cli.VolumeInspect(ctx, n, client.VolumeInspectOptions{})
		return err == nil
	}

	// A container of env B uses its volume: that one stays (in use).
	must(t, r.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: "berth-" + envB, Labels: map[string]string{"berth.org": org, "berth.env": envB}}))
	t.Cleanup(func() { _, _ = r.cli.NetworkRemove(context.Background(), "berth-"+envB, client.NetworkRemoveOptions{}) })
	res, err := r.RunContainer(ctx, &agentpb.RunContainer{InstanceId: "ins_b" + run, Image: imgBusybox, Name: "berth-t-ins_b" + run,
		Network: "berth-" + envB, Command: []string{"sleep", "300"},
		Labels:  map[string]string{"berth.org": org, "berth.env": envB},
		Volumes: []*agentpb.VolumeMount{{Name: names[2], MountPath: "/data"}}})
	must(t, err)

	removed, err := r.RemoveVolumes(ctx, &agentpb.RemoveVolumes{OrgId: org, ServiceId: svc, EnvironmentId: envA})
	must(t, err)
	if len(removed) != 2 || exists(names[0]) || exists(names[1]) {
		t.Fatalf("env A: removed %v", removed)
	}
	removed, err = r.RemoveVolumes(ctx, &agentpb.RemoveVolumes{OrgId: org, ServiceId: svc})
	if err == nil || !strings.Contains(err.Error(), "in use") || len(removed) != 0 || !exists(names[2]) {
		t.Fatalf("in-use volume: removed %v err %v", removed, err)
	}
	if !exists(names[3]) || !exists(names[4]) || !exists(names[5]) || !exists(names[6]) {
		t.Fatal("a volume of another service or org was removed")
	}
	// An org-scoped service id (svc_<org slug>_<suffix>) is a panel id too, and its prefix
	// stays exact: the service whose id extends it keeps its volume.
	removed, err = r.RemoveVolumes(ctx, &agentpb.RemoveVolumes{OrgId: org, ServiceId: scoped})
	if err != nil || len(removed) != 1 || exists(names[5]) || !exists(names[6]) {
		t.Fatalf("scoped service id: removed %v err %v", removed, err)
	}

	// The network is refused while the container is attached, and for another org.
	if err := r.RemoveNetwork(ctx, &agentpb.RemoveNetwork{OrgId: "org_z" + run, EnvironmentId: envB}); err == nil {
		t.Fatal("removed another org's network")
	}
	if err := r.RemoveNetwork(ctx, &agentpb.RemoveNetwork{OrgId: org, EnvironmentId: envB}); err == nil || !strings.Contains(err.Error(), "attached") {
		t.Fatalf("network with a container: %v", err)
	}
	must(t, r.RemoveContainer(ctx, res.GetContainerId()))
	removed, err = r.RemoveVolumes(ctx, &agentpb.RemoveVolumes{OrgId: org, ServiceId: svc})
	if err != nil || len(removed) != 1 || exists(names[2]) {
		t.Fatalf("after the container: removed %v err %v", removed, err)
	}
	must(t, r.RemoveNetwork(ctx, &agentpb.RemoveNetwork{OrgId: org, EnvironmentId: envB}))
	must(t, r.RemoveNetwork(ctx, &agentpb.RemoveNetwork{OrgId: org, EnvironmentId: envB})) // gone: fine

	// RemoveInstance while the start is in progress: it waits for the start, removes the
	// container, and a later start of the instance is refused.
	inst := "ins_r" + run
	var wg sync.WaitGroup
	wg.Add(1)
	var runErr error
	go func() {
		defer wg.Done()
		_, runErr = r.RunContainer(ctx, &agentpb.RunContainer{InstanceId: inst, Image: imgBusybox, Name: "berth-t-" + inst,
			Command: []string{"sleep", "300"}})
	}()
	time.Sleep(20 * time.Millisecond)
	must(t, r.RemoveInstance(ctx, inst))
	wg.Wait()
	_ = runErr // either finished before the remove (then removed) or refused
	if id, _ := r.findInstance(ctx, inst); id != "" {
		t.Fatalf("container of a removed instance left: %s", id)
	}
	if _, err := r.RunContainer(ctx, &agentpb.RunContainer{InstanceId: inst, Image: imgBusybox, Name: "berth-t-" + inst,
		Command: []string{"sleep", "300"}}); err == nil || !strings.Contains(err.Error(), "removed") {
		t.Fatalf("start after removal: %v", err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
