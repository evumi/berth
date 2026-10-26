package quota

import (
	"context"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

// TestLockSerializesCheckAndCreate: N concurrent check+create at limit-1 under Lock leave
// exactly one new service; other orgs are not blocked; the lock table is cleaned up.
func TestLockSerializesCheckAndCreate(t *testing.T) {
	ctx := context.Background()
	img := core.Source{Type: core.SourceImage, Image: "a:1"}
	os, project := setup(t, core.Org{MaxServices: 3},
		core.Service{Name: "a", Source: img}, core.Service{Name: "b", Source: img})
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := Lock(os.OrgID())
			defer unlock()
			s := &core.Service{ID: ids.New(ids.Service), ProjectID: project, Name: ids.Random(8), Source: img}
			if err := (Checker{}).CheckServices(ctx, os, &core.Service{ProjectID: project, Name: s.Name, Source: img}); err != nil {
				return
			}
			if err := os.CreateService(ctx, s); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("%d creates passed the quota at limit-1", ok)
	}
	// Another org's lock is independent.
	held := Lock("org_a")
	done := make(chan struct{})
	go func() { Lock("org_b")(); close(done) }()
	<-done
	held()
	held() // idempotent
	locksMu.Lock()
	n := len(locks)
	locksMu.Unlock()
	if n != 0 {
		t.Fatalf("%d locks left", n)
	}
}
