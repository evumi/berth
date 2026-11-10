package moeplugin

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// The panel sends SetMoePlugin at every agent Hello. The same command again must not wake the
// loop, which stops the executor first: every ingress node's script hostnames would answer 503
// (fail-closed) or run without their rules (fail-open) at every panel restart.
func TestSameCommandDoesNotRestartTheExecutor(t *testing.T) {
	m := &Manager{cfg: Config{DataDir: t.TempDir()}, wake: make(chan struct{}, 1)}
	ctx := context.Background()
	woke := func() bool {
		select {
		case <-m.wake:
			return true
		default:
			return false
		}
	}
	cmd := &agentpb.SetMoePlugin{Version: "v1.2.3", MemoryLimitMb: 256}
	if err := m.Set(ctx, cmd); err != nil || !woke() {
		t.Fatalf("the first command: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := m.Set(ctx, &agentpb.SetMoePlugin{Version: "v1.2.3", MemoryLimitMb: 256}); err != nil || woke() {
			t.Fatalf("the same command again woke the loop (%v)", err)
		}
	}
	if err := m.Set(ctx, &agentpb.SetMoePlugin{Version: "v1.2.3", MemoryLimitMb: 512}); err != nil || !woke() {
		t.Fatalf("a changed command did not wake the loop (%v)", err)
	}
}
