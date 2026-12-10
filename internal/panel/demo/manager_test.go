package demo

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/nodecleanup"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

type fakeNodeCleanup struct {
	runs atomic.Int32
	put  atomic.Int32
	last nodecleanup.Settings
}

func (f *fakeNodeCleanup) RunNow() error {
	f.runs.Add(1)
	return nil
}

func (f *fakeNodeCleanup) Put(_ context.Context, s nodecleanup.Settings) error {
	f.put.Add(1)
	f.last = s
	return nil
}

func setupTestEnv(t *testing.T) (*sqlite.DB, *secrets.Box, string, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	box, err := secrets.New(key, db.System())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	setupAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	admin := &core.User{ID: "usr_admin", Email: "admin@example.com", Name: "Admin", PasswordHash: "hash", CreatedAt: setupAt}
	if err := db.System().CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	firstOrg := &core.Org{ID: "org_first", Slug: "firstorg", Name: "First Org", CreatedAt: setupAt}
	orgKey, err := box.NewOrgKey(firstOrg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.System().CreateOrg(ctx, firstOrg, admin.ID, orgKey); err != nil {
		t.Fatal(err)
	}
	return db, box, firstOrg.ID, admin.ID
}

func TestEnsureRequiresSetupFirst(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "empty.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	box, err := secrets.New(make([]byte, 32), db.System())
	if err != nil {
		t.Fatal(err)
	}
	m := New(Config{Enabled: true, Store: db, Keys: box})
	if _, _, err := m.Ensure(context.Background()); !errors.Is(err, ErrNotSetup) {
		t.Fatalf("want ErrNotSetup, got %v", err)
	}
}

func TestEnsureAndSweepAndCleanNow(t *testing.T) {
	db, box, firstOrgID, adminID := setupTestEnv(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nc := &fakeNodeCleanup{}

	m := New(Config{
		Enabled:             true,
		DefaultTTL:          4 * time.Hour,
		NodeCleanupCooldown: 30 * time.Minute,
		Store:               db,
		Keys:                box,
		NodeCleanup:         nc,
		Now:                 func() time.Time { return now },
	})

	demoUser, demoOrgID, err := m.Ensure(ctx)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if demoOrgID == firstOrgID {
		t.Fatal("demo org must be separate from first org")
	}
	if demoUser.PasswordHash != "" {
		t.Fatal("demo user must have empty password hash")
	}
	if !m.IsDemoUser(demoUser.ID) || !m.IsDemoOrg(demoOrgID) {
		t.Fatal("cached demo identity mismatch")
	}
	if nc.put.Load() != 1 || nc.last.KeepDeployments != 1 {
		t.Fatalf("expected default demo node cleanup settings to be saved once, got put=%d keep=%d", nc.put.Load(), nc.last.KeepDeployments)
	}

	// Verify roles: admin is owner, demo user is eng (never owner).
	memDemo, err := db.System().Membership(ctx, demoOrgID, demoUser.ID)
	if err != nil || memDemo.Role != core.RoleEng || memDemo.AccessScope != core.ScopeAllProjects {
		t.Fatalf("demo user membership = %+v, err = %v", memDemo, err)
	}
	memAdmin, err := db.System().Membership(ctx, demoOrgID, adminID)
	if err != nil || memAdmin.Role != core.RoleOwner {
		t.Fatalf("admin membership = %+v, err = %v", memAdmin, err)
	}

	// Idempotent Ensure returns same IDs.
	u2, o2, err := m.Ensure(ctx)
	if err != nil || u2.ID != demoUser.ID || o2 != demoOrgID {
		t.Fatalf("second Ensure returned (%v, %q, %v)", u2, o2, err)
	}

	// Create a project in First Org (must NEVER be swept).
	firstProj := &core.Project{Slug: "admin-app", Name: "Admin App", CreatedAt: now.Add(-10 * time.Hour)}
	if _, err := db.Org(firstOrgID).CreateProject(ctx, firstProj); err != nil {
		t.Fatal(err)
	}

	os := db.Org(demoOrgID)
	// Protected showcase project (must NEVER be swept, even past TTL or CleanNow).
	showcase := &core.Project{Slug: "showcase", Name: "Showcase", CreatedAt: now.Add(-10 * time.Hour)}
	if _, err := os.CreateProject(ctx, showcase); err != nil {
		t.Fatal(err)
	}
	if err := os.SetProjectDemoProtected(ctx, showcase.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateService(ctx, &core.Service{
		ProjectID: showcase.ID, Slug: "blog", Name: "Blog",
		Source: core.Source{Type: core.SourceImage, Image: "nginx:alpine"},
		Kind:   core.ServiceHTTP, Port: 80, CreatedAt: now.Add(-10 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// Temporary project 1: created 4h30m ago with one expired service (4h10m) and one fresh service (1h).
	// Expired service should be deleted; project + fresh service should survive until hard cap (5h).
	temp1 := &core.Project{Slug: "temp1", Name: "Temp 1", CreatedAt: now.Add(-4*time.Hour - 30*time.Minute)}
	if _, err := os.CreateProject(ctx, temp1); err != nil {
		t.Fatal(err)
	}
	oldSvc := &core.Service{
		ProjectID: temp1.ID, Slug: "old-app", Name: "Old App",
		Source: core.Source{Type: core.SourceImage, Image: "nginx:alpine"},
		Kind:   core.ServiceHTTP, Port: 80, CreatedAt: now.Add(-4*time.Hour - 10*time.Minute),
	}
	freshSvc := &core.Service{
		ProjectID: temp1.ID, Slug: "fresh-app", Name: "Fresh App",
		Source: core.Source{Type: core.SourceImage, Image: "nginx:alpine"},
		Kind:   core.ServiceHTTP, Port: 80, CreatedAt: now.Add(-1 * time.Hour),
	}
	if err := os.CreateService(ctx, oldSvc); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateService(ctx, freshSvc); err != nil {
		t.Fatal(err)
	}

	// Temporary project 2: created 5h10m ago (past TTL + 1h hard cap) -> whole project removed.
	temp2 := &core.Project{Slug: "temp2", Name: "Temp 2", CreatedAt: now.Add(-5*time.Hour - 10*time.Minute)}
	if _, err := os.CreateProject(ctx, temp2); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateService(ctx, &core.Service{
		ProjectID: temp2.ID, Slug: "still-fresh", Name: "Still Fresh",
		Source: core.Source{Type: core.SourceImage, Image: "nginx:alpine"},
		Kind:   core.ServiceHTTP, Port: 80, CreatedAt: now.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	// Add an expired session to verify session pruning.
	expiredHash := []byte("expired-session-hash-32-bytes-00")
	liveHash := []byte("live-session-hash-32-bytes-00000")
	if err := db.System().CreateSession(ctx, expiredHash, demoUser.ID, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := db.System().CreateSession(ctx, liveHash, demoUser.ID, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	rep := m.Sweep(ctx)
	if rep.ProjectsDeleted != 1 || rep.ServicesDeleted != 2 || !rep.NodeCleanupTriggered {
		t.Fatalf("unexpected sweep report: %+v", rep)
	}
	// First Org project & Showcase project intact.
	if _, err := db.Org(firstOrgID).Project(ctx, firstProj.ID); err != nil {
		t.Fatalf("first org project missing: %v", err)
	}
	if _, err := os.Project(ctx, showcase.ID); err != nil {
		t.Fatalf("showcase project missing: %v", err)
	}
	// temp2 gone; temp1 survives with only freshSvc.
	if _, err := os.Project(ctx, temp2.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("temp2 should be deleted, got %v", err)
	}
	if _, err := os.Service(ctx, oldSvc.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("oldSvc should be deleted, got %v", err)
	}
	if _, err := os.Service(ctx, freshSvc.ID); err != nil {
		t.Fatalf("freshSvc should survive: %v", err)
	}
	// Live session survives; expired session pruned.
	if _, err := db.System().SessionUser(ctx, liveHash, now); err != nil {
		t.Fatalf("live session lost: %v", err)
	}

	// Status counts reflect 1 protected project and 1 temporary project with 1 service.
	st, err := m.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !st.Enabled || !st.Initialized || st.ProtectedProjects != 1 || st.TemporaryProjects != 1 || st.TemporaryServices != 1 {
		t.Fatalf("unexpected status: %+v", st)
	}

	// CleanNow removes temp1 immediately but keeps showcase & first org.
	cleanRep, err := m.CleanNow(ctx)
	if err != nil {
		t.Fatalf("CleanNow: %v", err)
	}
	if cleanRep.ProjectsDeleted != 1 || cleanRep.ServicesDeleted != 1 || !cleanRep.NodeCleanupTriggered {
		t.Fatalf("unexpected CleanNow report: %+v", cleanRep)
	}
	if _, err := os.Project(ctx, temp1.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("temp1 should be deleted after CleanNow, got %v", err)
	}
	if _, err := os.Project(ctx, showcase.ID); err != nil {
		t.Fatalf("showcase must survive CleanNow: %v", err)
	}
}

func TestUpdateTTLValidationAndPersistence(t *testing.T) {
	db, box, _, _ := setupTestEnv(t)
	ctx := context.Background()
	m := New(Config{Enabled: true, DefaultTTL: 4 * time.Hour, Store: db, Keys: box})
	if _, _, err := m.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	// Before any explicit UpdateTTL, restarting with a different --demo-ttl flag takes effect.
	mRestart := New(Config{Enabled: true, DefaultTTL: 5 * time.Hour, Store: db, Keys: box})
	if err := mRestart.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if mRestart.TTL() != 5*time.Hour {
		t.Fatalf("restarted TTL without override = %v, want 5h", mRestart.TTL())
	}

	if err := m.UpdateTTL(ctx, 10*time.Minute); err == nil {
		t.Fatal("expected error for TTL < 1h")
	}
	if err := m.UpdateTTL(ctx, 48*time.Hour); err == nil {
		t.Fatal("expected error for TTL > 24h")
	}
	if err := m.UpdateTTL(ctx, 3*time.Hour); err != nil {
		t.Fatalf("UpdateTTL(3h): %v", err)
	}
	if m.TTL() != 3*time.Hour {
		t.Fatalf("TTL = %v, want 3h", m.TTL())
	}
	// Reload in a fresh manager to verify persistence of explicit admin override.
	m2 := New(Config{Enabled: true, DefaultTTL: 4 * time.Hour, Store: db, Keys: box})
	if err := m2.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if m2.TTL() != 3*time.Hour {
		t.Fatalf("reloaded TTL = %v, want 3h", m2.TTL())
	}
}

func TestCleanNowAndPeriodicSweepInvokeSandboxCleaner(t *testing.T) {
	if DefaultDemoQuotas.MaxSandboxCPUMilli < DefaultDemoQuotas.MaxSandboxes*MaxSandboxCPUMilli ||
		DefaultDemoQuotas.MaxSandboxMemoryMB < DefaultDemoQuotas.MaxSandboxes*MaxSandboxMemoryMB {
		t.Fatalf("DefaultDemoQuotas sandbox totals (%dm/%dMB) cannot fit MaxSandboxes=%d (%dm/%dMB each)",
			DefaultDemoQuotas.MaxSandboxCPUMilli, DefaultDemoQuotas.MaxSandboxMemoryMB,
			DefaultDemoQuotas.MaxSandboxes, MaxSandboxCPUMilli, MaxSandboxMemoryMB)
	}
	db, box, _, _ := setupTestEnv(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var cleanedOrg string
	var cutoffs []time.Time
	nc := &fakeNodeCleanup{}
	m := New(Config{
		Enabled:     true,
		DefaultTTL:  4 * time.Hour,
		Store:       db,
		Keys:        box,
		NodeCleanup: nc,
		Now:         func() time.Time { return now },
		CleanSandboxes: func(_ context.Context, orgID string, olderThan time.Time) (int, error) {
			cleanedOrg = orgID
			cutoffs = append(cutoffs, olderThan)
			if olderThan.IsZero() {
				return 2, nil
			}
			return 1, nil
		},
	})
	_, demoOrgID, err := m.Ensure(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Periodic Sweep passes now-TTL so long-lived visitor sandboxes cannot outlive Demo TTL.
	sweepRep := m.Sweep(ctx)
	if len(cutoffs) != 1 || cleanedOrg != demoOrgID || !cutoffs[0].Equal(now.Add(-4*time.Hour)) {
		t.Fatalf("Sweep cutoffs=%v org=%q want [%v], %q", cutoffs, cleanedOrg, now.Add(-4*time.Hour), demoOrgID)
	}
	if sweepRep.SandboxesDeleted != 1 || !sweepRep.NodeCleanupTriggered {
		t.Fatalf("Sweep report = %+v, want SandboxesDeleted=1 and NodeCleanupTriggered=true", sweepRep)
	}
	// CleanNow passes zero cutoff to remove every unprotected sandbox immediately.
	rep, err := m.CleanNow(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cutoffs) != 2 || !cutoffs[1].IsZero() {
		t.Fatalf("CleanNow cutoffs=%v, want second cutoff to be zero", cutoffs)
	}
	if rep.SandboxesDeleted != 2 || !rep.NodeCleanupTriggered {
		t.Fatalf("CleanNow report = %+v, want SandboxesDeleted=2 and NodeCleanupTriggered=true", rep)
	}
}

func TestEnsurePreservesFirstOrgWhenClockStepsBackward(t *testing.T) {
	dir := t.TempDir()
	db, err := sqlite.Open(filepath.Join(dir, "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	box, err := secrets.New(key, db.System())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Simulate First Org created 3h ahead of Manager.Now (e.g. backward NTP clock step).
	firstCreatedAt := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	demoNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	admin := &core.User{ID: "usr_admin", Email: "admin@example.com", Name: "Admin", PasswordHash: "hash", CreatedAt: firstCreatedAt}
	if err := db.System().CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	firstOrg := &core.Org{ID: "org_first", Slug: "firstorg", Name: "First Org", CreatedAt: firstCreatedAt}
	orgKey, err := box.NewOrgKey(firstOrg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.System().CreateOrg(ctx, firstOrg, admin.ID, orgKey); err != nil {
		t.Fatal(err)
	}

	m := New(Config{
		Enabled: true,
		Store:   db,
		Keys:    box,
		Now:     func() time.Time { return demoNow },
	})
	u1, o1, err := m.Ensure(ctx)
	if err != nil {
		t.Fatalf("first Ensure: %v", err)
	}
	gotFirst, err := db.System().FirstOrgID(ctx)
	if err != nil || gotFirst != firstOrg.ID {
		t.Fatalf("FirstOrgID = %q (err=%v), want %q", gotFirst, err, firstOrg.ID)
	}
	demoOrg, err := db.Org(o1).Get(ctx)
	if err != nil {
		t.Fatalf("load demo org: %v", err)
	}
	if !demoOrg.CreatedAt.After(firstCreatedAt) {
		t.Fatalf("demo org CreatedAt=%v must be after First Org CreatedAt=%v", demoOrg.CreatedAt, firstCreatedAt)
	}
	u2, o2, err := m.Ensure(ctx)
	if err != nil || u2.ID != u1.ID || o2 != o1 {
		t.Fatalf("second Ensure returned (%v, %q, %v), want (%s, %q, nil)", u2, o2, err, u1.ID, o1)
	}
}
