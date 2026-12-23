package previews

import (
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestLockPushEvictsUnusedEntries(t *testing.T) {
	m := New(Config{}, Deps{})
	repo1 := core.RepoRef{Connection: "gcn_1", ID: 101}
	repo2 := core.RepoRef{Connection: "gcn_1", ID: 202}

	// Single holder, unlocked twice (early + defer): map empties cleanly.
	u1 := m.lockPush("org_a", repo1)
	m.mu.Lock()
	if len(m.pushLocks) != 1 {
		m.mu.Unlock()
		t.Fatalf("pushLocks len = %d while held, want 1", len(m.pushLocks))
	}
	m.mu.Unlock()
	u1()
	u1()
	m.mu.Lock()
	if len(m.pushLocks) != 0 {
		m.mu.Unlock()
		t.Fatalf("pushLocks len = %d after unlock, want 0", len(m.pushLocks))
	}
	m.mu.Unlock()

	// Concurrent waiters on the same repo stay serialized and evict once the last unlocks.
	u := m.lockPush("org_a", repo1)
	const waiters = 8
	var wg sync.WaitGroup
	var active int
	for range waiters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel := m.lockPush("org_a", repo1)
			active++
			if active != 1 {
				t.Errorf("concurrent holders = %d, want 1", active)
			}
			active--
			rel()
		}()
	}
	// Another repo simultaneously locks and unlocks independently.
	u2 := m.lockPush("org_a", repo2)
	u2()
	u()
	wg.Wait()

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.pushLocks) != 0 {
		t.Fatalf("pushLocks leaked %d entries after all waiters unlocked", len(m.pushLocks))
	}
}
