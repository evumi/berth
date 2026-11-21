package memstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// TestPreviewKeysCrossTenant mirrors the SQLite checks for preview keys and push heads.
func TestPreviewKeysCrossTenant(t *testing.T) {
	ctx := context.Background()
	s := New()
	mk := func(org string) store.OrgStore {
		if err := s.System().CreateOrg(ctx, &core.Org{ID: org}, "usr", nil); err != nil {
			t.Fatal(err)
		}
		os := s.Org(org)
		if _, err := os.CreateProject(ctx, &core.Project{ID: "prj_" + org}); err != nil {
			t.Fatal(err)
		}
		return os
	}
	a, b := mk("org_a"), mk("org_b")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(a.CreateEnvironment(ctx, &core.Environment{ID: "env_1", ProjectID: "prj_org_a", Kind: core.EnvPreview, Name: "pr-5-web", PRNumber: 5, PRRepoID: 11}))
	must(a.CreateEnvironment(ctx, &core.Environment{ID: "env_2", ProjectID: "prj_org_a", Kind: core.EnvPreview, Name: "pr-5-api", PRNumber: 5, PRRepoID: 12}))
	if err := a.CreateEnvironment(ctx, &core.Environment{ID: "env_3", ProjectID: "prj_org_a", Kind: core.EnvPreview, Name: "pr-5-x", PRNumber: 5, PRRepoID: 11}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("duplicate (repo, PR): %v", err)
	}
	if e, err := a.EnvironmentForPR(ctx, "prj_org_a", core.RepoRef{ID: 12}, 5); err != nil || e.ID != "env_2" {
		t.Fatalf("by repo: %+v %v", e, err)
	}
	if _, err := b.EnvironmentForPR(ctx, "prj_org_a", core.RepoRef{ID: 11}, 5); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org EnvironmentForPR: %v", err)
	}

	must(a.SetPushHead(ctx, &store.PushHead{RepoID: 11, Branch: "main", SHA: "a", PushedAt: time.Unix(100, 0)}))
	if _, err := b.PushHead(ctx, core.RepoRef{ID: 11}, "main"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org PushHead: %v", err)
	}
	must(b.SetPushHead(ctx, &store.PushHead{OrgID: "org_a", RepoID: 11, Branch: "main", SHA: "evil", PushedAt: time.Unix(200, 0)}))
	must(a.SetPushHead(ctx, &store.PushHead{RepoID: 11, Branch: "main", SHA: "old", PushedAt: time.Unix(50, 0)}))
	if h, err := a.PushHead(ctx, core.RepoRef{ID: 11}, "main"); err != nil || h.SHA != "a" {
		t.Fatalf("A's push head: %+v %v", h, err)
	}
}
