package flags

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	ff "github.com/evumi/berth/internal/flags"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

func openFlagsTestDB(t *testing.T) (*sqlite.DB, string, string, *core.Project, *core.Environment, *core.Environment) {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	u := &core.User{ID: "usr_admin", Email: "admin@example.com", Name: "Admin", PasswordHash: "x", CreatedAt: time.Now()}
	if err := db.System().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	orgA := &core.Org{ID: "org_alpha", Slug: "alpha1", Name: "Alpha", CreatedAt: time.Now()}
	if err := db.System().CreateOrg(ctx, orgA, u.ID, &core.OrgKey{OrgID: orgA.ID, WrappedDEK: []byte("k"), KEKVersion: 1, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	orgB := &core.Org{ID: "org_beta", Slug: "beta01", Name: "Beta", CreatedAt: time.Now()}
	if err := db.System().CreateOrg(ctx, orgB, u.ID, &core.OrgKey{OrgID: orgB.ID, WrappedDEK: []byte("k"), KEKVersion: 1, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	proj := &core.Project{ID: "prj_1", OrgID: orgA.ID, Slug: "app", Name: "App", CreatedAt: time.Now()}
	prod, err := db.Org(orgA.ID).CreateProject(ctx, proj)
	if err != nil {
		t.Fatal(err)
	}
	prev := &core.Environment{ID: "env_pr1", OrgID: orgA.ID, ProjectID: proj.ID, Name: "pr-1", Kind: core.EnvPreview, Status: core.EnvActive, CreatedAt: time.Now()}
	if err := db.Org(orgA.ID).CreateEnvironment(ctx, prev); err != nil {
		t.Fatal(err)
	}
	return db, orgA.ID, orgB.ID, proj, prod, prev
}

func TestPlatformServiceRolloutAndInternalIsolation(t *testing.T) {
	ctx := context.Background()
	db, orgA, orgB, _, _, _ := openFlagsTestDB(t)
	svc := &PlatformService{Store: db}

	// Catalog appears in Summary even with 0 org overrides.
	sum, err := svc.Summary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(sum) < len(PlatformCatalog) {
		t.Fatalf("summary len = %d, want >= %d", len(sum), len(PlatformCatalog))
	}

	// Contractual org-only flag rejects internal_access.
	if _, err := svc.SetInternalAccess(ctx, "zero-retention-logs", true, "usr_admin"); err == nil {
		t.Fatal("expected error enabling internal_access on org-only flag zero-retention-logs")
	}

	// Rollout catalog flag accepts internal_access and follows internal users.
	v, err := svc.SetInternalAccess(ctx, "experimental-storage-cluster", true, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	if v.InternalAccess == nil || !*v.InternalAccess {
		t.Fatalf("expected internal_access true: %+v", v)
	}
	if ok, err := svc.IsEnabled(ctx, orgA, true, "experimental-storage-cluster"); err != nil || !ok {
		t.Fatalf("internal user should see flag: ok=%v err=%v", ok, err)
	}
	if ok, err := svc.IsEnabled(ctx, orgA, false, "experimental-storage-cluster"); err != nil || ok {
		t.Fatalf("external user should not see 0%% flag: ok=%v err=%v", ok, err)
	}

	// Explicit org override grants external user access and preserves custom backend slugs.
	if _, err := svc.ReplaceOrgFlags(ctx, orgA, []OrgFlagAssignment{
		{Key: "experimental-storage-cluster"},
		{Key: "zero-retention-logs"},
		{Key: "backend-only:v2"},
	}, "usr_admin"); err != nil {
		t.Fatal(err)
	}
	resA, enabledA, err := svc.Effective(ctx, orgA, false)
	if err != nil {
		t.Fatal(err)
	}
	if !resA["experimental-storage-cluster"].Enabled || !resA["zero-retention-logs"].Enabled || !resA["backend-only:v2"].Enabled {
		t.Fatalf("expected orgA overrides enabled: %+v (%v)", resA, enabledA)
	}
	// Org B does NOT inherit org A's contractual zero-retention-logs even for an internal admin!
	if ok, err := svc.IsEnabled(ctx, orgB, true, "zero-retention-logs"); err != nil || ok {
		t.Fatalf("orgB internal user leaked zero-retention-logs: ok=%v err=%v", ok, err)
	}

	// Create custom percentage rollout flag with holdout_required.
	pct := 50.0
	hold := true
	created, err := svc.Create(ctx, PlatformFlagInput{
		Key:             "new-scheduler-v2",
		Percentage:      &pct,
		HoldoutRequired: &hold,
	}, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	if !created.HoldoutRequired || created.Percentage != 50 {
		t.Fatalf("created = %+v", created)
	}
	// Lowering percentage on running holdout flag must fail.
	lower := 20.0
	if _, err := svc.Update(ctx, "new-scheduler-v2", PlatformFlagInput{Percentage: &lower}, "usr_admin"); err == nil {
		t.Fatal("expected error lowering percentage on holdout_required flag")
	}

	// Running holdout platform flag rejects org override changes via ReplaceOrgFlags (H5).
	if _, err := svc.ReplaceOrgFlags(ctx, orgA, []OrgFlagAssignment{
		{Key: "new-scheduler-v2"},
	}, "usr_admin"); err == nil {
		t.Fatal("expected error adding org override to running holdout_required platform flag")
	}

	// Deleting an off custom platform flag purges org_feature_flags so overrides do NOT resurrect as custom slugs (H3).
	offStatus := ff.StatusOff
	if _, err := svc.Create(ctx, PlatformFlagInput{
		Key:    "ephemeral-entitlement",
		Status: &offStatus,
	}, "usr_admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReplaceOrgFlags(ctx, orgB, []OrgFlagAssignment{{Key: "ephemeral-entitlement"}}, "usr_admin"); err != nil {
		t.Fatal(err)
	}
	if ok, err := svc.IsEnabled(ctx, orgB, false, "ephemeral-entitlement"); err != nil || ok {
		t.Fatalf("off platform flag should be disabled even with org override: ok=%v err=%v", ok, err)
	}
	if err := svc.Delete(ctx, "ephemeral-entitlement"); err != nil {
		t.Fatal(err)
	}
	if ok, err := svc.IsEnabled(ctx, orgB, false, "ephemeral-entitlement"); err != nil || ok {
		t.Fatalf("deleted off platform flag resurrected as custom org override: ok=%v err=%v", ok, err)
	}

	// Binary <-> multi-arm switch with internal_access=true auto-remaps internal_variant and migrates org variants (M5).
	allowInt := true
	intOn := true
	if _, err := svc.Create(ctx, PlatformFlagInput{
		Key:            "layout-exp",
		Status:         &offStatus,
		AllowInternal:  &allowInt,
		InternalAccess: &intOn,
	}, "usr_admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReplaceOrgFlags(ctx, orgB, []OrgFlagAssignment{{Key: "layout-exp", Variant: "treatment"}}, "usr_admin"); err != nil {
		t.Fatal(err)
	}
	updated, err := svc.Update(ctx, "layout-exp", PlatformFlagInput{
		HasVariants: true,
		Variants:    map[string]int{"compact": 1, "dense": 1},
	}, "usr_admin")
	if err != nil {
		t.Fatalf("switching binary -> multi-arm with internal_access=true failed: %v", err)
	}
	if updated.InternalVariant != "compact" && updated.InternalVariant != "dense" {
		t.Fatalf("expected valid remapped internal_variant, got %q", updated.InternalVariant)
	}
	orgsForExp, err := svc.ListFlagOrgs(ctx, "layout-exp", 50, 0)
	if err != nil || len(orgsForExp) != 1 || (orgsForExp[0].Variant != "compact" && orgsForExp[0].Variant != "dense") {
		t.Fatalf("expected org_feature_flags variant migrated to new arm, got %+v err=%v", orgsForExp, err)
	}

	// Conflicting internal_access=false + non-empty internal_variant is rejected (L2).
	intOff := false
	badVar := "compact"
	if _, err := svc.Update(ctx, "layout-exp", PlatformFlagInput{
		InternalAccess:  &intOff,
		InternalVariant: &badVar,
	}, "usr_admin"); err == nil {
		t.Fatal("expected error for conflicting internal_access=false with internal_variant")
	}
}

type fakePusher struct {
	envs   []string
	routes int
}

func (f *fakePusher) EnvChanged(_, envID string)          { f.envs = append(f.envs, envID) }
func (f *fakePusher) RefreshRoutes(context.Context) error { f.routes++; return nil }

func TestProjectServiceLifecycleAndPublicHandler(t *testing.T) {
	ctx := context.Background()
	db, orgA, _, proj, prod, prev := openFlagsTestDB(t)
	pusher := &fakePusher{}
	svc := &ProjectService{Store: db, Pusher: pusher, Routes: pusher}

	// Empty initially.
	doc, err := svc.Get(ctx, orgA, prod.ID)
	if err != nil || doc.Version != 0 || len(doc.Flags) != 0 {
		t.Fatalf("initial get = %+v, %v", doc, err)
	}

	// Upsert server-only flag: pushes to agent, does NOT refresh edge routes.
	doc, ch, err := svc.UpsertFlag(ctx, orgA, prod.ID, ff.Flag{
		Key:        "new_checkout",
		Status:     ff.StatusRunning,
		Percentage: 25,
		Overrides:  map[string]string{"u_1": "treatment"},
	}, 0, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	if doc.Version != 1 || len(ch.Added) != 1 || len(pusher.envs) != 1 || pusher.routes != 0 {
		t.Fatalf("after server-only upsert: ver=%d ch=%+v envs=%v routes=%d", doc.Version, ch, pusher.envs, pusher.routes)
	}

	// Upsert client_exposed flag: refreshes edge routes too!
	doc, _, err = svc.UpsertFlag(ctx, orgA, prod.ID, ff.Flag{
		Key:           "banner_v2",
		Status:        ff.StatusRunning,
		Percentage:    100,
		ClientExposed: true,
	}, 1, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	if doc.Version != 2 || pusher.routes != 1 {
		t.Fatalf("expected edge route refresh on client_exposed flag: ver=%d routes=%d", doc.Version, pusher.routes)
	}

	// Preview snapshot copies production flags independently and refreshes edge routes when exposed.
	if err := svc.SnapshotPreview(ctx, orgA, prev); err != nil {
		t.Fatal(err)
	}
	prevDoc, err := svc.Get(ctx, orgA, prev.ID)
	if err != nil || prevDoc.Version != 1 || len(prevDoc.Flags) != 2 || pusher.routes != 2 {
		t.Fatalf("preview snapshot = %+v, err=%v routes=%d", prevDoc, err, pusher.routes)
	}

	// Rollback production to version 1.
	doc, _, err = svc.Rollback(ctx, orgA, prod.ID, 1, 2, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	if doc.Version != 3 || len(doc.Flags) != 1 || pusher.routes != 3 {
		t.Fatalf("after rollback: ver=%d flags=%d routes=%d", doc.Version, len(doc.Flags), pusher.routes)
	}

	// Public /v1/flags handler using BERTH_CONFIG_TOKEN.
	tok, err := configdoc.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Org(orgA).CreateConfigToken(ctx, &store.ConfigToken{
		OrgID: orgA, ProjectID: proj.ID, EnvironmentID: prod.ID,
		Hash: configdoc.HashToken(tok), Cipher: []byte("c"), Nonce: []byte("n"), CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	h := svc.PublicHandler()
	req := httptest.NewRequest(http.MethodPost, "/v1/flags/evaluate", bytes.NewBufferString(`{"subject":"u_1"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("public evaluate: %d %s", rec.Code, rec.Body.String())
	}
	var evalResp struct {
		Version int64                `json:"version"`
		Flags   map[string]ff.Result `json:"flags"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &evalResp); err != nil {
		t.Fatal(err)
	}
	if evalResp.Version != 3 || !evalResp.Flags["new_checkout"].Enabled || evalResp.Flags["new_checkout"].Reason != ff.ReasonOverride {
		t.Fatalf("unexpected public eval: %+v", evalResp)
	}

	// Server stamps UpdatedBy/UpdatedAt even when client supplies spoofed values (L1),
	// and stale baseVersion returns ErrConflict BEFORE transition validation (H5).
	spoofTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	doc, _, err = svc.PutDocument(ctx, orgA, prod.ID, []ff.Flag{{
		Key:             "holdout_guard",
		Status:          ff.StatusRunning,
		Percentage:      30,
		HoldoutRequired: true,
		UpdatedBy:       "usr_spoofed",
		UpdatedAt:       spoofTime,
	}}, 3, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	if doc.Flags[0].UpdatedBy != "usr_admin" || !doc.Flags[0].UpdatedAt.After(spoofTime) {
		t.Fatalf("attribution not server-stamped: %+v", doc.Flags[0])
	}
	// Stale baseVersion=3 with a forbidden holdout removal must return ErrConflict (409), not validation error.
	if _, _, err := svc.PutDocument(ctx, orgA, prod.ID, []ff.Flag{}, 3, "usr_admin"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("stale CAS write got %v, want core.ErrConflict", err)
	}
}

// readDuringTx reads the flags after a change is written but before it commits, as a request
// served by another connection would.
type readDuringTx struct {
	store.Store
	before func()
}

func (s readDuringTx) Tx(ctx context.Context, fn func(store.Store) error) error {
	return s.Store.Tx(ctx, func(st store.Store) error {
		if err := fn(st); err != nil {
			return err
		}
		s.before()
		return nil
	})
}

func TestPlatformFlagChangeIsVisibleOnceCommitted(t *testing.T) {
	ctx := context.Background()
	db, org, _, _, _, _ := openFlagsTestDB(t)
	const key = "experimental-storage-cluster"
	svc := &PlatformService{Store: db}
	old, err := svc.platformFlags(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The reader finds the cache empty and stores the rows it read before the commit.
	svc.Store = readDuringTx{db, func() {
		svc.cacheMu.Lock()
		svc.cachedFlags, svc.cachedAt, svc.cachedValid = old, svc.now(), true
		svc.cacheMu.Unlock()
	}}
	if _, err := svc.SetInternalAccess(ctx, key, true, "usr_admin"); err != nil {
		t.Fatal(err)
	}
	if ok, err := svc.IsEnabled(ctx, org, true, key); err != nil || !ok {
		t.Fatalf("flag still reads as before the change: %v %v", ok, err)
	}
}

// afterRead changes the flags between a reader's query and its cache write.
type afterRead struct {
	store.Store
	fn func()
}

type afterReadSystem struct {
	store.SystemStore
	fn func()
}

func (s afterRead) System() store.SystemStore { return afterReadSystem{s.Store.System(), s.fn} }

func (s afterReadSystem) PlatformFeatureFlags(ctx context.Context) ([]store.PlatformFeatureFlag, error) {
	fs, err := s.SystemStore.PlatformFeatureFlags(ctx)
	s.fn()
	return fs, err
}

func TestPlatformFlagsReadBeforeAChangeAreNotCached(t *testing.T) {
	db, _, _, _, _, _ := openFlagsTestDB(t)
	svc := &PlatformService{Store: db}
	svc.Store = afterRead{db, svc.invalidatePlatformFlags}
	if _, err := svc.platformFlags(context.Background()); err != nil {
		t.Fatal(err)
	}
	if svc.cachedValid {
		t.Fatal("rows read before a change were cached after it")
	}
}
