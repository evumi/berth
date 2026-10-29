//go:build docker

package docker

import (
	"context"
	"testing"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

// TestOrphanVolumesDocker: only service volumes that no container mounts and whose prefix the
// panel no longer knows are reported, and RemoveOrphanVolume refuses one a container mounts.
// Image pruning is not exercised here: it would remove every unused image of the test host.
func TestOrphanVolumesDocker(t *testing.T) {
	r, run := newTestRuntime(t)
	ctx := context.Background()
	org, svc, env := "org_c"+run, "svc_c"+run, "env_c"+run
	known := "berth-" + org + "-" + svc + "-" + env + "-"
	orphan := "berth-" + org + "-svc_gone" + run + "-" + env + "-data"
	mounted := "berth-" + org + "-svc_used" + run + "-" + env + "-data"
	names := []string{known + "data", orphan, mounted, "berth-buildkit-" + org + "-state-rootless"}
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
	must(t, r.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: "berth-" + env, Labels: map[string]string{"berth.org": org, "berth.env": env}}))
	t.Cleanup(func() { _, _ = r.cli.NetworkRemove(context.Background(), "berth-"+env, client.NetworkRemoveOptions{}) })
	res, err := r.RunContainer(ctx, &agentpb.RunContainer{InstanceId: "ins_c" + run, Image: imgBusybox, Name: "berth-t-ins_c" + run,
		Network: "berth-" + env, Command: []string{"sleep", "300"}, Labels: map[string]string{"berth.org": org, "berth.env": env},
		Volumes: []*agentpb.VolumeMount{{Name: mounted, MountPath: "/data"}}})
	must(t, err)
	t.Cleanup(func() { _ = r.RemoveContainer(context.Background(), res.GetContainerId()) })

	vols, err := r.orphanVolumes(ctx, []string{known})
	must(t, err)
	var got []string
	for _, v := range vols {
		if v.GetName() == orphan || v.GetName() == mounted || v.GetName() == known+"data" || v.GetName() == names[3] {
			got = append(got, v.GetName())
		}
	}
	if len(got) != 1 || got[0] != orphan {
		t.Fatalf("orphans %v", got)
	}
	if err := r.RemoveOrphanVolume(ctx, mounted); err == nil {
		t.Fatal("removed a mounted volume")
	}
	if err := r.RemoveOrphanVolume(ctx, names[3]); err == nil {
		t.Fatal("removed a buildkitd volume")
	}
	must(t, r.RemoveOrphanVolume(ctx, orphan))
	if _, err := r.cli.VolumeInspect(ctx, orphan, client.VolumeInspectOptions{}); err == nil {
		t.Fatal("orphan still there")
	}
}
