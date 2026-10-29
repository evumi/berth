package previews_test

import (
	"testing"

	"github.com/evumi/berth/internal/core"
)

// A preview gets its own D2 database (torn down with the environment); the Valkey and object
// storage stay production-only.
func TestPreviewDeploysD2ButNotOtherPlatformServices(t *testing.T) {
	w := newWorld(t)
	os := w.db.Org(w.a.org.ID)
	mk := func(slug, platform string, src core.Source) *core.Service {
		svc := &core.Service{ProjectID: w.a.project.ID, Name: slug, Slug: slug, Platform: platform, Source: src}
		svc.Defaults()
		w.must(os.CreateService(w.ctx, svc))
		return svc
	}
	d2 := mk("berth-d2-test", core.PlatformD2, core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql"})
	valkey := mk("berth-valkey-test", core.PlatformValkey, core.Source{Type: core.SourceImage, Image: "valkey/valkey:8"})
	storage := mk("berth-storage-test", core.PlatformStorage, core.Source{Type: core.SourceImage, Image: "example/vaults3:1"})
	w.send("pull_request", pr(w.a, "opened", 73, sha1, w.a.repo))
	env := w.previewEnv(w.a, 73)
	if got := w.deployments(w.a, d2, env.ID); len(got) != 0 {
		t.Fatalf("D2 deployed into a PR environment: %+v", got)
	}
	for _, svc := range []*core.Service{valkey, storage} {
		if got := w.deployments(w.a, svc, env.ID); len(got) != 0 {
			t.Fatalf("%s deployed into a preview: %+v", svc.Platform, got)
		}
	}
	w.assertBUntouched()
}
