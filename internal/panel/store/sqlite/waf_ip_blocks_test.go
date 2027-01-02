package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func putIPBlock(t *testing.T, s store.WAFIPBlockStore, id string, b core.WAFIPBlock) {
	t.Helper()
	b.ID, b.CreatedBy, b.CreatedAt = id, "usr_x", time.Now().Add(-2*time.Hour)
	if b.Address == "" {
		b.Address = "203.0.113.7"
	}
	must(t, s.CreateWAFIPBlock(context.Background(), &b))
}

func TestWAFIPBlocks(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "ipb", 403)
	s, p := db.Org(g.org.ID), db.System().PlatformIPBlocks()
	soon := time.Now().Add(time.Hour)
	env := core.WAFIPBlock{Scope: core.WAFBanEnvironment, ProjectID: g.project.ID, EnvironmentID: g.prod.ID, Reason: "  scan  ", ExpiresAt: &soon}
	putIPBlock(t, s, "1-wib_env", env)
	putIPBlock(t, s, "2-wib_project", core.WAFIPBlock{Scope: core.WAFBanProject, ProjectID: g.project.ID})
	putIPBlock(t, s, "3-wib_org", core.WAFIPBlock{Scope: core.WAFBanOrganization, Address: "2001:DB8:0:1::/64"})
	putIPBlock(t, p, "4-wib_all", core.WAFIPBlock{Scope: core.WAFBlockPlatform})
	again := env
	again.ID, again.Address = "5-wib_again", "203.0.113.7"
	if err := s.CreateWAFIPBlock(ctx, &again); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("the same address twice: %v", err)
	}
	list := func(s store.WAFIPBlockStore, f core.WAFIPBlockFilter, want ...string) []core.WAFIPBlock {
		t.Helper()
		f.Limit = 10
		bs, err := s.WAFIPBlocks(ctx, f)
		must(t, err)
		if len(bs) != len(want) {
			t.Fatalf("%+v, want %v", bs, want)
		}
		for i := range want {
			if bs[i].ID != want[i] {
				t.Fatalf("%+v, want %v", bs, want)
			}
		}
		return bs
	}
	bs := list(s, core.WAFIPBlockFilter{ProjectID: g.project.ID, ActiveAt: time.Now()}, "3-wib_org", "2-wib_project", "1-wib_env")
	if bs[0].Address != "2001:db8:0:1::/64" || bs[0].ScopeID != g.org.ID || bs[0].ExpiresAt != nil || bs[2].Reason != "scan" || bs[2].ScopeID != g.prod.ID || !bs[2].ExpiresAt.Equal(soon.Truncate(time.Microsecond)) && !bs[2].ExpiresAt.Equal(soon) && bs[2].ExpiresAt.Sub(soon).Abs() > time.Second {
		t.Fatalf("%+v", bs)
	}
	list(p, core.WAFIPBlockFilter{}, "4-wib_all")
	list(s, core.WAFIPBlockFilter{Before: "2-wib_project"}, "1-wib_env")
	must(t, p.AddWAFIPBlockHits(ctx, "4-wib_all", 3, time.Now()))
	if b, err := p.WAFIPBlock(ctx, "4-wib_all"); err != nil || b.Blocked != 3 || b.LastHitAt == nil {
		t.Fatalf("%+v %v", b, err)
	}
	b, err := s.RemoveWAFIPBlock(ctx, "1-wib_env", "usr_y", time.Now())
	must(t, err)
	if b.RemovedBy != "usr_y" || b.Active(time.Now()) {
		t.Fatalf("%+v", b)
	}
	var limit core.ErrWAFBlockLimit
	if errors.As(s.CreateWAFIPBlock(ctx, &core.WAFIPBlock{ID: "6-wib_same", Scope: core.WAFBanOrganization, Address: "2001:db8:0:1::/64"}), &limit) {
		t.Fatal("blocked already is not the same as full")
	}
	if _, err := s.RemoveWAFIPBlock(ctx, "1-wib_env", "usr_y", time.Now()); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("lifted twice: %v", err)
	}
	must(t, s.CreateWAFIPBlock(ctx, &again))
	must(t, s.PruneWAFIPBlocks(ctx, time.Now().Add(time.Minute)))
	list(s, core.WAFIPBlockFilter{}, "5-wib_again", "3-wib_org", "2-wib_project")
}
