package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/flags"
	"github.com/evumi/berth/internal/panel/store"
)

func flagWrite(raw string, base int64) store.FlagWrite {
	b := []byte(raw)
	return store.FlagWrite{
		Document:    b,
		Digest:      flags.Digest(b),
		BaseVersion: base,
		Action:      "update",
		By:          "usr_1",
		At:          time.Unix(1_700_000_000, 0).UTC(),
		Keep:        50,
	}
}

func TestFlagDocumentLifecycle(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)

	if _, err := os.FlagDocument(ctx, g.prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("empty FlagDocument: got %v, want ErrNotFound", err)
	}

	d, err := os.PutFlagDocument(ctx, g.prod.ID, flagWrite(`{"flags":[{"key":"a"}]}`, 0))
	must(t, err)
	if d.Version != 1 {
		t.Fatalf("version = %d, want 1", d.Version)
	}
	// Stale base_version conflicts.
	if _, err := os.PutFlagDocument(ctx, g.prod.ID, flagWrite(`{"flags":[{"key":"b"}]}`, 0)); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("stale write: got %v, want ErrConflict", err)
	}
	// Identical document is a no-op.
	d2, err := os.PutFlagDocument(ctx, g.prod.ID, flagWrite(`{"flags":[{"key":"a"}]}`, 1))
	must(t, err)
	if d2.Version != 1 {
		t.Fatalf("no-op version = %d, want 1", d2.Version)
	}
	// Snapshot (-1) does not overwrite an existing document.
	d3, err := os.PutFlagDocument(ctx, g.prod.ID, flagWrite(`{"flags":[{"key":"snap"}]}`, -1))
	must(t, err)
	if d3.Version != 1 {
		t.Fatalf("snapshot overwrite version = %d, want 1", d3.Version)
	}
	// Quota check.
	w := flagWrite(`{"flags":[{"key":"big"}]}`, 1)
	w.MaxOrgBytes = 5
	if _, err := os.PutFlagDocument(ctx, g.prod.ID, w); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("quota check: got %v, want ErrQuotaExceeded", err)
	}
	// Write version 2 and inspect versions.
	_, err = os.PutFlagDocument(ctx, g.prod.ID, flagWrite(`{"flags":[{"key":"b"}]}`, 1))
	must(t, err)
	vs, err := os.FlagVersions(ctx, g.prod.ID, 0, 10)
	must(t, err)
	if len(vs) != 2 || vs[0].Version != 2 || vs[1].Version != 1 {
		t.Fatalf("versions = %+v", vs)
	}
	v1, err := os.FlagVersion(ctx, g.prod.ID, 1)
	must(t, err)
	if string(v1.Document) != `{"flags":[{"key":"a"}]}` {
		t.Fatalf("v1 doc = %s", v1.Document)
	}
	n, err := os.FlagBytes(ctx)
	must(t, err)
	if n != int64(len(`{"flags":[{"key":"b"}]}`)) {
		t.Fatalf("FlagBytes = %d", n)
	}
	must(t, os.DeleteFlags(ctx, g.prod.ID))
	if _, err := os.FlagDocument(ctx, g.prod.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("after delete: got %v, want ErrNotFound", err)
	}
}

func TestPlatformFeatureFlagsStore(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "beta", 2)
	sys := db.System()

	pf := &store.PlatformFeatureFlag{
		Key:             "ai-gateway",
		Name:            "AI Gateway",
		Description:     "Managed LLM proxy",
		Status:          "running",
		PercentageBps:   2550,
		VariantsJSON:    "{}",
		PayloadsJSON:    "{}",
		Salt:            "salt_1234567890ab",
		AllowInternal:   true,
		InternalAccess:  true,
		InternalVariant: "treatment",
		UpdatedBy:       a.user.ID,
	}
	must(t, sys.PutPlatformFeatureFlag(ctx, pf))

	got, err := sys.PlatformFeatureFlag(ctx, "ai-gateway")
	must(t, err)
	if got.PercentageBps != 2550 || !got.AllowInternal || !got.InternalAccess {
		t.Fatalf("got = %+v", got)
	}

	all, err := sys.PlatformFeatureFlags(ctx)
	must(t, err)
	if len(all) != 1 || all[0].Key != "ai-gateway" {
		t.Fatalf("all = %+v", all)
	}

	must(t, sys.SetOrgFeatureFlag(ctx, store.OrgFeatureFlag{
		OrgID: a.org.ID, Key: "ai-gateway", Variant: "treatment", UpdatedBy: a.user.ID,
	}))
	must(t, sys.ReplaceOrgFeatureFlags(ctx, b.org.ID, []store.OrgFeatureFlag{
		{Key: "ai-gateway", Variant: "treatment", UpdatedBy: a.user.ID},
		{Key: "custom-only-flag", Variant: "treatment", UpdatedBy: a.user.ID},
	}))

	counts, err := sys.CountOrgFeatureFlags(ctx)
	must(t, err)
	if counts["ai-gateway"] != 2 || counts["custom-only-flag"] != 1 {
		t.Fatalf("counts = %+v", counts)
	}

	orgs, err := sys.ListOrgFeatureFlagsByKey(ctx, "ai-gateway", 10, 0)
	must(t, err)
	if len(orgs) != 2 {
		t.Fatalf("orgs = %+v", orgs)
	}

	// Org-scoped read returns only that org's flags.
	aFlags, err := db.Org(a.org.ID).OrgFeatureFlags(ctx)
	must(t, err)
	if len(aFlags) != 1 || aFlags[0].Key != "ai-gateway" {
		t.Fatalf("aFlags = %+v", aFlags)
	}

	must(t, sys.DeleteOrgFeatureFlag(ctx, a.org.ID, "ai-gateway"))
	must(t, sys.DeletePlatformFeatureFlag(ctx, "ai-gateway"))
	if _, err := sys.PlatformFeatureFlag(ctx, "ai-gateway"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("after delete: got %v, want ErrNotFound", err)
	}
}

func addFlagsCrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(*testing.T)) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	_, err := sa.PutFlagDocument(ctx, a.prod.ID, flagWrite(`{"flags":[{"key":"alpha_only"}]}`, 0))
	must(t, err)
	must(t, db.System().SetOrgFeatureFlag(ctx, store.OrgFeatureFlag{
		OrgID: a.org.ID, Key: "alpha-platform-flag", Variant: "treatment", UpdatedBy: a.user.ID,
	}))
	must(t, db.System().SetOrgFeatureFlag(ctx, store.OrgFeatureFlag{
		OrgID: b.org.ID, Key: "beta-platform-flag", Variant: "treatment", UpdatedBy: b.user.ID,
	}))

	cases["FlagDocument"] = func(t *testing.T) {
		_, err := sb.FlagDocument(ctx, a.prod.ID)
		notFound(t, err)
	}
	cases["PutFlagDocument"] = func(t *testing.T) {
		for _, base := range []int64{-1, 0, 1} {
			_, err := sb.PutFlagDocument(ctx, a.prod.ID, flagWrite(`{"flags":[{"key":"evil"}]}`, base))
			notFound(t, err)
		}
	}
	cases["FlagVersions"] = func(t *testing.T) {
		vs, err := sb.FlagVersions(ctx, a.prod.ID, 0, 10)
		must(t, err)
		if len(vs) != 0 {
			t.Fatalf("got %d versions of org A", len(vs))
		}
	}
	cases["FlagVersion"] = func(t *testing.T) {
		_, err := sb.FlagVersion(ctx, a.prod.ID, 1)
		notFound(t, err)
	}
	cases["DeleteFlags"] = func(t *testing.T) {
		notFound(t, sb.DeleteFlags(ctx, a.prod.ID))
		d, err := sa.FlagDocument(ctx, a.prod.ID)
		must(t, err)
		if d.Version != 1 {
			t.Fatalf("org A flags modified: %+v", d)
		}
	}
	cases["FlagBytes"] = func(t *testing.T) {
		n, err := sb.FlagBytes(ctx)
		must(t, err)
		if n != 0 {
			t.Fatalf("org B saw %d bytes from org A", n)
		}
	}
	cases["OrgFeatureFlags"] = func(t *testing.T) {
		l, err := sb.OrgFeatureFlags(ctx)
		must(t, err)
		for _, f := range l {
			if f.OrgID != b.org.ID || f.Key == "alpha-platform-flag" {
				t.Fatalf("org B saw org A flag: %+v", f)
			}
		}
	}
}
