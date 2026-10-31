//go:build docker

package docker

import (
	"context"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/health"
	"github.com/evumi/berth/internal/agentpb"
)

// Docker restarts a crashed container on its fixed backend port: once while it starts (an app
// whose first initialization fails) and once while it serves. The address the panel was given
// stays the one that answers, Hello reports it, and every start event carries it.
func TestDockerRestartKeepsBackendAddr(t *testing.T) {
	r, run := newTestRuntime(t, imgBusybox)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inst := "restart-" + run
	evs := make(chan *agentpb.ContainerEvent, 100)
	go func() { _ = r.Events(ctx, func(e *agentpb.ContainerEvent) { evs <- e }) }()
	time.Sleep(200 * time.Millisecond)

	// Run 1 fails at once; run 2 serves for 3 s and crashes; run 3 serves.
	script := `if [ ! -f /data/a ]; then touch /data/a; exit 1; fi
mkdir -p /www
if [ ! -f /data/b ]; then touch /data/b; httpd -p 8080 -h /www; sleep 3; exit 1; fi
exec httpd -f -p 8080 -h /www`
	res, err := r.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: inst, Image: imgBusybox, Name: "berth-test-restart-" + run,
		Command: []string{"sh", "-c", script}, ContainerPort: 8080,
		Volumes: []*agentpb.VolumeMount{{Name: "berth-test-" + run + "-restart", MountPath: "/data"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	addr := res.GetBackendAddr()
	ins, err := r.cli.ContainerInspect(ctx, res.GetContainerId(), client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if p := boundPorts(ins.Container.HostConfig.PortBindings); len(p) != 1 {
		t.Fatalf("backend port not fixed: %+v", ins.Container.HostConfig.PortBindings)
	}

	chk := &health.Checker{State: r}
	probe := func(what string) {
		t.Helper()
		h := chk.Check(ctx, &agentpb.CheckHealth{BackendAddr: addr, IntervalSeconds: 1, HealthyThreshold: 1,
			StartTimeoutSeconds: 30, ContainerId: res.GetContainerId()})
		if !h.GetHealthy() {
			t.Fatalf("%s: %+v", what, h)
		}
	}
	probe("starting instance after a restart") // restarting is not a failed start

	deadline := time.Now().Add(30 * time.Second)
	for {
		ins, err = r.cli.ContainerInspect(ctx, res.GetContainerId(), client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if ins.Container.RestartCount >= 2 && ins.Container.State.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("restarts %d, state %+v", ins.Container.RestartCount, ins.Container.State)
		}
		time.Sleep(200 * time.Millisecond)
	}
	probe("live instance after a restart")

	list, err := r.ListManaged(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.GetInstanceId() == inst && c.GetBackendAddr() != addr {
			t.Fatalf("Hello reports %s, the panel has %s", c.GetBackendAddr(), addr)
		}
	}
	starts := 0
	for starts < 3 {
		select {
		case e := <-evs:
			if e.GetInstanceId() != inst || e.GetAction() != "start" {
				continue
			}
			starts++
			if e.GetBackendAddr() != addr {
				t.Fatalf("start %d reports %q, want %s", starts, e.GetBackendAddr(), addr)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("saw %d start events", starts)
		}
	}
}
