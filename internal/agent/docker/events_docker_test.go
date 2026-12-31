//go:build docker

package docker

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/stops"
	"github.com/evumi/berth/internal/agentpb"
)

// A stop by hand on a real engine is told from Berth's own, survives an agent restart and ends
// with the next start. Restarting the engine itself is left to the fake (events_test.go): the
// host's other containers belong to the user.
func TestOperatorStopIsRemembered(t *testing.T) {
	r, run := newTestRuntime(t, imgBusybox)
	ledger := filepath.Join(t.TempDir(), "stopped.json")
	r.stops = stops.Open(ledger, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inst := "stop-" + run
	res, err := r.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: inst, Image: imgBusybox, Name: "berth-test-stop-" + run, Command: []string{"sleep", "600"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := res.GetContainerId()

	var mu sync.Mutex
	seen := map[string]int{}
	go func() {
		for ctx.Err() == nil {
			_ = r.Events(ctx, func(ev *agentpb.ContainerEvent) {
				if ev.GetInstanceId() == inst {
					mu.Lock()
					seen[ev.GetAction()]++
					mu.Unlock()
				}
			})
		}
	}()
	event := func(action string, n int) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			mu.Lock()
			got := seen[action]
			mu.Unlock()
			if got >= n {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d %s events, want %d", got, action, n)
			}
		}
	}
	held := func(want bool) {
		t.Helper()
		list, err := r.ListManaged(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range list {
			if c.GetInstanceId() == inst && c.GetStoppedOutside() != want {
				t.Errorf("stopped outside = %v, want %v", c.GetStoppedOutside(), want)
			}
		}
	}
	recover := func(want string) {
		t.Helper()
		out, err := r.RecoverContainer(ctx, &agentpb.RecoverContainer{InstanceId: inst, ContainerId: id})
		if err != nil || out.GetOutcome() != want {
			t.Fatalf("recover: %v %v, want %s", out, err, want)
		}
	}
	time.Sleep(time.Second) // the event stream is open

	grace := 1
	if _, err := r.cli.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &grace}); err != nil {
		t.Fatal(err)
	}
	event("stop", 1)
	held(true)
	recover(RecoverStoppedOutside)
	if !stops.Open(ledger, slog.New(slog.DiscardHandler)).Marked(id) {
		t.Error("an agent restart would forget the stop")
	}

	if _, err := r.cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	event("start", 1)
	held(false)

	if err := r.StopContainer(ctx, &agentpb.StopContainer{ContainerId: id, GraceSeconds: 1}); err != nil {
		t.Fatal(err)
	}
	event("stop", 2)
	held(false)
	recover(RecoverStarted)
}
