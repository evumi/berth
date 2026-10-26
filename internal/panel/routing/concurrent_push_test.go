package routing

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// Many concurrent callers mutating the store and pushing: no caller sees a stale error, and
// the agent ends on the newest content. (Passes: ordering/coalescing holds.)
func TestConcurrentPushesStayOrdered(t *testing.T) {
	ctx := context.Background()
	st := routeStore(t)
	ag := &versionAgent{applied: map[string]string{}}
	r := NewRefresher(st, ag, ingress{{ID: "n1"}, {ID: "n2"}}, kek{}, Options{}, nil)
	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = st.Org("org1").CreateInstance(ctx, &core.Instance{ID: fmt.Sprintf("x%d", i), ServiceID: "svc_web", EnvironmentID: "env1", BackendAddr: fmt.Sprintf("127.0.0.1:%d", 1000+i), Weight: 100, State: core.InstanceHealthy})
			if err := r.RefreshRoutes(ctx); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if err := r.RefreshRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	if ag.applied["n1"] != r.lastVer || ag.applied["n2"] != r.lastVer {
		t.Fatalf("agents on %s/%s, refresher at %s", ag.applied["n1"], ag.applied["n2"], r.lastVer)
	}
}
