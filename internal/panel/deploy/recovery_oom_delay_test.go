package deploy

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// An oom event carries no exit code. It is a kill, not a clean exit, so recovery waits the
// engine's grace and not the 3 s of a code-0 exit (incident review of wave1, finding 10).
func TestOOMEventArmsRecoveryWithTheGrace(t *testing.T) {
	const grace = 11*time.Hour + 17*time.Second // no other wait uses it
	for _, tc := range []struct {
		action string
		want   time.Duration
	}{
		{"oom", grace},
		{"die", cleanExitDelay}, // exit code 0 stays the short wait
	} {
		t.Run(tc.action, func(t *testing.T) {
			var mu sync.Mutex
			var waits []time.Duration
			e := newTestEnv(t, 1, func(c *Config) {
				c.RecoverGrace = grace
				c.Sleep = func(ctx context.Context, d time.Duration) error {
					mu.Lock()
					waits = append(waits, d)
					mu.Unlock()
					<-ctx.Done()
					return ctx.Err()
				}
			})
			_, _, inst := liveOne(t, e, "svc_oomd_"+tc.action, nil)
			mu.Lock()
			waits = nil
			mu.Unlock()
			e.o.OnEvent("node1", &agentpb.ContainerEvent{InstanceId: inst.ID, ContainerId: inst.ContainerID, Action: tc.action})
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				mu.Lock()
				n := len(waits)
				mu.Unlock()
				if n > 0 {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(waits) == 0 || waits[0] != tc.want {
				t.Fatalf("waits %v, want first %v", waits, tc.want)
			}
		})
	}
}
