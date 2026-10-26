package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// shareCrossTenant: org B can neither see, create on, nor revoke org A's share links.
func shareCrossTenant(t *testing.T, db *DB, a, b *graph) map[string]func(*testing.T) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	la := &core.ShareLink{EnvironmentID: a.preview.ID, Host: "web-pr-1.alpha.example.com", CreatedBy: a.user.ID,
		ExpiresAt: time.Now().Add(time.Hour)}
	must(t, sa.CreateShareLink(ctx, la))
	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	return map[string]func(*testing.T){
		"CreateShareLink": func(t *testing.T) {
			l := &core.ShareLink{OrgID: a.org.ID, EnvironmentID: a.preview.ID, Host: "x", CreatedBy: b.user.ID, ExpiresAt: time.Now().Add(time.Hour)}
			notFound(t, sb.CreateShareLink(ctx, l))
		},
		"ShareLink": func(t *testing.T) { _, err := sb.ShareLink(ctx, la.ID); notFound(t, err) },
		"ShareLinks": func(t *testing.T) {
			ls, err := sb.ShareLinks(ctx, a.preview.ID, time.Time{})
			must(t, err)
			if len(ls) != 0 {
				t.Fatalf("B listed A's links: %+v", ls)
			}
		},
		"RevokeShareLink": func(t *testing.T) {
			notFound(t, sb.RevokeShareLink(ctx, la.ID, time.Now()))
			l, err := sa.ShareLink(ctx, la.ID)
			must(t, err)
			if l.RevokedAt != nil {
				t.Fatal("A's link was revoked by B")
			}
		},
	}
}

func TestShareLinks(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 111)
	os := db.Org(g.org.ID)
	now := time.Now().UTC()
	mk := func(exp time.Duration) *core.ShareLink {
		l := &core.ShareLink{EnvironmentID: g.preview.ID, Host: "h.example.com", CreatedBy: g.user.ID, CreatedAt: now, ExpiresAt: now.Add(exp)}
		must(t, os.CreateShareLink(ctx, l))
		return l
	}
	live, old, revoked := mk(time.Hour), mk(-time.Hour), mk(2*time.Hour)
	must(t, os.RevokeShareLink(ctx, revoked.ID, now))
	must(t, os.RevokeShareLink(ctx, revoked.ID, now.Add(time.Minute))) // idempotent: first time kept
	got, err := os.ShareLink(ctx, revoked.ID)
	must(t, err)
	if got.RevokedAt == nil || !got.RevokedAt.Equal(now) {
		t.Fatalf("revoked_at = %v", got.RevokedAt)
	}
	ls, err := os.ShareLinks(ctx, g.preview.ID, now.Add(-2*time.Hour))
	must(t, err)
	if len(ls) != 3 {
		t.Fatalf("list with grace = %d links", len(ls))
	}
	ls, err = os.ShareLinks(ctx, g.preview.ID, now.Add(time.Second))
	must(t, err)
	if len(ls) != 1 || ls[0].ID != live.ID {
		t.Fatalf("current list = %+v (old %s)", ls, old.ID)
	}
	ids, err := db.System().RevokedShareLinks(ctx, now)
	must(t, err)
	if len(ids) != 1 || ids[0] != revoked.ID {
		t.Fatalf("revoked = %v", ids)
	}
	ids, err = db.System().RevokedShareLinks(ctx, now.Add(3*time.Hour))
	must(t, err)
	if len(ids) != 0 {
		t.Fatalf("expired revoked links still listed: %v", ids)
	}
}

func TestProjectProtectionColumns(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 111)
	os := db.Org(g.org.ID)
	p, err := os.Project(ctx, g.project.ID)
	must(t, err)
	p.Protection = core.Protection{Previews: false, Production: true, ForwardUser: true}
	p.Toolbar = core.ToolbarSettings{Previews: false, Production: true}
	must(t, os.UpdateProject(ctx, p))
	got, err := os.Project(ctx, g.project.ID)
	must(t, err)
	if got.Protection != p.Protection || got.Toolbar != p.Toolbar {
		t.Fatalf("got %+v %+v", got.Protection, got.Toolbar)
	}
	np := &core.Project{Slug: "fresh", Name: "fresh", Protection: core.DefaultProtection, Toolbar: core.DefaultToolbar}
	_, err = os.CreateProject(ctx, np)
	must(t, err)
	got, err = os.Project(ctx, np.ID)
	must(t, err)
	if got.Protection != core.DefaultProtection || got.Toolbar != core.DefaultToolbar {
		t.Fatalf("defaults not stored: %+v %+v", got.Protection, got.Toolbar)
	}
}
