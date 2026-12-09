package deploy

import (
	"context"
	"fmt"
	"testing"
)

func TestConcurrencyLimitScalesWithOnlineNodes(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		nodes, offline, explicit, want int
	}{
		{1, 0, 0, 4},
		{2, 0, 0, 4},
		{3, 0, 0, 6},
		{5, 0, 0, 10},
		{12, 0, 0, 16},
		{5, 2, 0, 6}, // nodes that are not connected do not count
		{5, 0, 1, 1}, // an explicit value is kept exactly
		{1, 0, 40, 40},
	} {
		t.Run(fmt.Sprintf("%d_nodes_%d_offline_explicit_%d", tc.nodes, tc.offline, tc.explicit), func(t *testing.T) {
			e := newTestEnv(t, tc.nodes, func(c *Config) { c.Concurrency = tc.explicit })
			e.agents.mu.Lock() // the orchestrator's loops read it already
			for i := 1; i <= tc.offline; i++ {
				e.agents.offline[fmt.Sprintf("node%d", i)] = true
			}
			e.agents.mu.Unlock()
			if got := e.o.concurrencyLimit(ctx); got != tc.want {
				t.Fatalf("limit = %d, want %d", got, tc.want)
			}
		})
	}
}
