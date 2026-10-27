package capabilities

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestPreviewReclaimCreatesFreshNamespace(t *testing.T) {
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
	if err = f.m.Reclaim(ctx, "org1", f.prev.ID); !errors.Is(err, core.ErrConflict) {
		t.Fatal("active preview was reclaimed")
	}
	if err = os.UpdateEnvironmentStatus(ctx, f.prev.ID, core.EnvActive, core.EnvArchiving, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err = f.m.Reclaim(ctx, "org1", f.prev.ID); err != nil {
		t.Fatal(err)
	}
	var cleanupPattern string
	for _, c := range f.agents.commands("nodeA") {
		if len(c) > 3 && c[0] == "EVAL" {
			cleanupPattern = c[3]
		}
	}
	if cleanupPattern != UserPrefix(old)+"*" {
		t.Fatal("cleanup did not target old generation")
	}
	if err = os.UpdateEnvironmentStatus(ctx, f.prev.ID, core.EnvArchiving, core.EnvArchived, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err = os.UpdateEnvironmentStatus(ctx, f.prev.ID, core.EnvArchived, core.EnvActive, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	fresh, _, err := f.m.ensureUser(ctx, os, f.prev, pv)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Username == old.Username || strings.HasPrefix(UserPrefix(fresh), strings.TrimSuffix(cleanupPattern, "*")) || strings.HasPrefix(UserPrefix(fresh), Prefix(f.prev.ID)) {
		t.Fatal("old cleanup can reach fresh preview data")
	}
}
