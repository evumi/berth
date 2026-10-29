package capabilities

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestPreviewReclaimPreservesNamespace(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	os := f.st.Org("org1")
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
		t.Fatal(err)
	}
	pv := f.live(t, "nodeA")
	old, _, err := f.m.ensureUser(ctx, os, f.prev, pv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.UpdateEnvironmentStatus(ctx, f.prev.ID, core.EnvActive, core.EnvArchiving, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Reclaim(ctx, "org1", f.prev.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.UpdateEnvironmentStatus(ctx, f.prev.ID, core.EnvArchiving, core.EnvActive, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	fresh, _, err := f.m.ensureUser(ctx, os, f.prev, pv)
	if err != nil {
		t.Fatal(err)
	}
	if old.Username != fresh.Username || UserPrefix(old) != UserPrefix(fresh) {
		t.Fatal("archive changed resource identity")
	}
}
