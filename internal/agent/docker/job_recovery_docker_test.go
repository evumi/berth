//go:build docker

package docker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/client"
)

func TestRecoverableJobDockerRestart(t *testing.T) {
	for _, scenario := range []string{"completion", "deadline", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			var random [6]byte
			_, _ = rand.Read(random[:])
			tag := hex.EncodeToString(random[:])
			run := "run_recovery_" + tag
			opts := Options{JobStateDir: t.TempDir() + "/jobs", ExtraLabels: map[string]string{LabelTest: "1", "berth.test.run": tag}}
			r, err := New(ctx, opts)
			if err != nil {
				t.Skipf("docker unavailable: %v", err)
			}
			current := r
			t.Cleanup(func() {
				list, _ := current.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: client.Filters{}.Add("label", "berth.test.run="+tag)})
				for _, c := range list.Items {
					_, _ = current.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
				}
				current.Close()
			})
			if err := r.PullImage(ctx, "busybox:latest", nil); err != nil {
				t.Fatal(err)
			}
			req := &agentpb.RunJob{RunId: run, Recoverable: true, TimeoutSeconds: 30, StopGraceSeconds: 1, Container: &agentpb.RunContainer{Image: "busybox:latest", Command: []string{"sleep", "3"}, Labels: map[string]string{LabelOrg: "org_recovery"}, MemoryMb: 64}}
			if scenario != "completion" {
				req.Container.Command = []string{"sleep", "60"}
			}
			if scenario == "deadline" {
				req.TimeoutSeconds = 3
			}
			callCtx, detach := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { _, err := r.RunJob(callCtx, req, nil, func(LogLine) {}); done <- err }()
			var original string
			deadline := time.Now().Add(20 * time.Second)
			for time.Now().Before(deadline) {
				st, err := r.InspectJob(ctx, run, "org_recovery")
				if err != nil {
					t.Fatal(err)
				}
				if st.State == "running" {
					rec, _ := r.jobState.get(run)
					original = rec.ContainerID
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if original == "" {
				t.Fatal("job never started")
			}
			rec, _ := r.jobState.get(run)
			detach()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("caller did not detach")
			}
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			if scenario == "deadline" {
				time.Sleep(3500 * time.Millisecond)
			}
			current, err = New(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			r2 := current
			if scenario == "cancel" {
				if err := r2.CancelJob(ctx, run, "org_recovery"); err != nil {
					t.Fatal(err)
				}
			}
			var result *agentpb.RunJobResult
			deadline = time.Now().Add(15 * time.Second)
			for time.Now().Before(deadline) {
				st, err := r2.InspectJob(ctx, run, "org_recovery")
				if err != nil {
					t.Fatal(err)
				}
				if st.State == "completed" {
					result = st.Result
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if result == nil || result.ContainerId != original {
				t.Fatalf("result=%v original=%s", result, original)
			}
			if scenario == "deadline" && !result.TimedOut || scenario == "cancel" && !result.Cancelled || scenario == "completion" && result.ExitCode != 0 {
				t.Fatalf("wrong outcome: %v", result)
			}
			recovered, _ := r2.jobState.get(run)
			if !recovered.Deadline.Equal(rec.Deadline) {
				t.Fatal("deadline reset")
			}
			again, err := r2.RunJob(ctx, req, nil, func(LogLine) { t.Error("duplicate replayed logs") })
			if err != nil || again.ContainerId != original {
				t.Fatalf("duplicate=%v err=%v", again, err)
			}
			if err := r2.RemoveJobScoped(ctx, run, "org_recovery"); err != nil {
				t.Fatal(err)
			}
			if err := r2.Close(); err != nil {
				t.Fatal(err)
			}
			current, err = New(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := current.RunJob(ctx, req, nil, func(LogLine) {}); err == nil || !strings.Contains(err.Error(), "removed") {
				t.Fatalf("tombstone lost: %v", err)
			}
		})
	}
}
