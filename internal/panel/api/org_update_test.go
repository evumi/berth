package api

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// interleaveStore runs hook once, inside the next Org().Get: it stands in for a concurrent
// request that lands between a handler's read and its write.
type interleaveStore struct {
	store.Store
	mu   sync.Mutex
	hook func()
}

func (s *interleaveStore) Org(id string) store.OrgStore {
	return &interleaveOrg{OrgStore: s.Store.Org(id), s: s}
}

type interleaveOrg struct {
	store.OrgStore
	s *interleaveStore
}

func (o *interleaveOrg) Get(ctx context.Context) (*core.Org, error) {
	org, err := o.OrgStore.Get(ctx)
	o.s.mu.Lock()
	hook := o.s.hook
	o.s.hook = nil
	o.s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return org, err
}

// Review 2026-10-26 (round 2): PATCH /orgs/{org} read the whole org and wrote every column
// back, so a rename racing an owner's "terminal_for_members: false" silently turned members'
// terminal access back on. Only the fields in the request are written now.
func TestPatchOrgConcurrentUpdatesDoNotUndoEachOther(t *testing.T) {
	is := &interleaveStore{}
	h := newHarness(t, func(d *Deps) { is.Store = d.Store; d.Store = is })
	w := setupWorld(t, h)
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA, map[string]any{"terminal_for_members": true}, nil)

	is.mu.Lock()
	is.hook = func() {
		off := false
		if err := h.db.Org(w.orgA).UpdateOrg(context.Background(), store.OrgUpdate{TerminalForMembers: &off}); err != nil {
			t.Error(err)
		}
	}
	is.mu.Unlock()
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA, map[string]any{"name": "Renamed"}, nil)

	o, err := h.db.Org(w.orgA).Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if o.Name != "Renamed" {
		t.Fatalf("rename lost: %q", o.Name)
	}
	if o.TerminalForMembers {
		t.Fatal("the concurrent terminal_for_members=false was undone by the rename")
	}
}

// Review 2026-10-26 (round 2): org.update was audited without saying what changed.
func TestPatchOrgAuditsChangedFields(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	// the /setup owner is the platform admin, so quotas may change too
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA, map[string]any{
		"name": "Acme Two", "terminal_for_members": true, "max_services": 7, "max_previews": 0,
	}, nil)
	es, err := h.db.Org(w.orgA).AuditLog(context.Background(), 50, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Changes map[string]struct {
			Old any `json:"old"`
			New any `json:"new"`
		} `json:"changes"`
	}
	found := false
	for _, e := range es {
		if e.Action == "org.update" {
			if err := json.Unmarshal([]byte(e.Meta), &meta); err != nil {
				t.Fatal(err)
			}
			found = true
			break // newest first
		}
	}
	if !found {
		t.Fatal("no org.update entry")
	}
	c := meta.Changes
	if len(c) != 3 {
		t.Fatalf("changes %v (unchanged max_previews must not be listed)", c)
	}
	if c["name"].Old != "Acme Inc" || c["name"].New != "Acme Two" ||
		c["terminal_for_members"].Old != false || c["terminal_for_members"].New != true ||
		c["max_services"].Old != float64(0) || c["max_services"].New != float64(7) {
		t.Fatalf("changes %+v", c)
	}
}
