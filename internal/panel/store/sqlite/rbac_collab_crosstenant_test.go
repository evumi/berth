package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func addRBACCollabCrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(*testing.T)) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)

	// Seed a project membership and alert silence in org A.
	pmA := &core.ProjectMembership{ProjectID: a.project.ID, UserID: a.member.ID, Role: core.RoleQA, CreatedBy: a.user.ID}
	must(t, sa.PutProjectMembership(ctx, pmA))

	silA := &store.AlertSilence{
		ProjectID: a.project.ID,
		ServiceID: a.service.ID,
		Kind:      "cpu",
		Reason:    "maintenance",
		StartsAt:  time.Now().Add(-time.Minute),
		EndsAt:    time.Now().Add(time.Hour),
		CreatedBy: a.user.ID,
	}
	must(t, sa.CreateAlertSilence(ctx, silA))

	varsA, err := sa.Variables(ctx, a.prod.ID)
	must(t, err)
	if len(varsA) == 0 {
		t.Fatal("expected seeded variables in org A")
	}
	varA := varsA[0]

	notFound := func(t *testing.T, err error) {
		t.Helper()
		isErr(t, err, core.ErrNotFound)
	}

	cases["Variable"] = func(t *testing.T) {
		_, err := sb.Variable(ctx, varA.ID)
		notFound(t, err)
	}
	cases["AddMemberWithScope"] = func(t *testing.T) {
		// Adding to a non-existent org returns not found; adding to B never affects A.
		notFound(t, db.Org("org_missing").AddMemberWithScope(ctx, a.user.ID, core.RoleQA, core.ScopeSelectedProjects))
	}
	cases["UpdateMember"] = func(t *testing.T) {
		notFound(t, sb.UpdateMember(ctx, a.member.ID, core.RoleQA, core.ScopeSelectedProjects))
	}
	cases["ProjectMembers"] = func(t *testing.T) {
		_, _, err := sb.ProjectMembers(ctx, a.project.ID)
		notFound(t, err)
	}
	cases["UserProjectMemberships"] = func(t *testing.T) {
		ms, err := sb.UserProjectMemberships(ctx, a.member.ID)
		must(t, err)
		if len(ms) != 0 {
			t.Fatalf("org B saw org A project memberships: %+v", ms)
		}
	}
	cases["ProjectMembership"] = func(t *testing.T) {
		_, err := sb.ProjectMembership(ctx, a.project.ID, a.member.ID)
		notFound(t, err)
	}
	cases["PutProjectMembership"] = func(t *testing.T) {
		notFound(t, sb.PutProjectMembership(ctx, &core.ProjectMembership{ProjectID: a.project.ID, UserID: b.member.ID, Role: core.RoleEng}))
		notFound(t, sb.PutProjectMembership(ctx, &core.ProjectMembership{ProjectID: b.project.ID, UserID: a.member.ID, Role: core.RoleEng}))
	}
	cases["DeleteProjectMembership"] = func(t *testing.T) {
		notFound(t, sb.DeleteProjectMembership(ctx, a.project.ID, a.member.ID))
		if _, err := sa.ProjectMembership(ctx, a.project.ID, a.member.ID); err != nil {
			t.Fatalf("org B deleted org A project membership: %v", err)
		}
	}
	cases["AlertSilences"] = func(t *testing.T) {
		l, err := sb.AlertSilences(ctx)
		must(t, err)
		for _, s := range l {
			if s.ID == silA.ID {
				t.Fatal("org B saw org A silence")
			}
		}
	}
	cases["AlertSilence"] = func(t *testing.T) {
		_, err := sb.AlertSilence(ctx, silA.ID)
		notFound(t, err)
	}
	cases["CreateAlertSilence"] = func(t *testing.T) {
		notFound(t, sb.CreateAlertSilence(ctx, &store.AlertSilence{
			ProjectID: a.project.ID,
			Reason:    "cross-org",
			StartsAt:  time.Now(),
			EndsAt:    time.Now().Add(time.Hour),
		}))
		notFound(t, sb.CreateAlertSilence(ctx, &store.AlertSilence{
			ServiceID: a.service.ID,
			Reason:    "cross-org",
			StartsAt:  time.Now(),
			EndsAt:    time.Now().Add(time.Hour),
		}))
	}
	cases["UpdateAlertSilence"] = func(t *testing.T) {
		notFound(t, sb.UpdateAlertSilence(ctx, &store.AlertSilence{
			ID:     silA.ID,
			Reason: "tampered",
			EndsAt: time.Now().Add(2 * time.Hour),
		}))
		got, err := sa.AlertSilence(ctx, silA.ID)
		must(t, err)
		if got.Reason != "maintenance" {
			t.Fatalf("org B modified org A silence: %+v", got)
		}
	}
	cases["DeleteAlertSilence"] = func(t *testing.T) {
		notFound(t, sb.DeleteAlertSilence(ctx, silA.ID))
		if _, err := sa.AlertSilence(ctx, silA.ID); err != nil {
			t.Fatalf("org B deleted org A silence: %v", err)
		}
	}
}

func TestRBACAndCollabStore(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)

	// Legacy "member" normalizes to "eng"; owners cannot have selected_projects.
	u2 := &core.User{Email: "qa@example.com", Name: "QA", PasswordHash: "x"}
	must(t, db.System().CreateUser(ctx, u2))
	if err := os.AddMemberWithScope(ctx, u2.ID, core.RoleOwner, core.ScopeSelectedProjects); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("owner + selected_projects = %v, want ErrInvalid", err)
	}
	must(t, os.AddMemberWithScope(ctx, u2.ID, core.RoleQA, core.ScopeSelectedProjects))
	mem, err := db.System().Membership(ctx, g.org.ID, u2.ID)
	must(t, err)
	if mem.Role != core.RoleQA || mem.AccessScope != core.ScopeSelectedProjects {
		t.Fatalf("membership = %+v", mem)
	}

	// Project membership CRUD.
	must(t, os.PutProjectMembership(ctx, &core.ProjectMembership{ProjectID: g.project.ID, UserID: u2.ID, Role: core.RoleProjectAdmin, CreatedBy: g.user.ID}))
	pm, err := os.ProjectMembership(ctx, g.project.ID, u2.ID)
	must(t, err)
	if pm.Role != core.RoleProjectAdmin {
		t.Fatalf("pm role = %q", pm.Role)
	}
	pms, users, err := os.ProjectMembers(ctx, g.project.ID)
	must(t, err)
	if len(pms) != 1 || len(users) != 1 || users[0].ID != u2.ID {
		t.Fatalf("project members = %+v %+v", pms, users)
	}
	// Removing org member also removes their project memberships.
	must(t, os.RemoveMember(ctx, u2.ID))
	if _, err := os.ProjectMembership(ctx, g.project.ID, u2.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("project membership survived RemoveMember: %v", err)
	}

	// Chat identity pairing and lookup.
	now := time.Now().UTC()
	hash := []byte("pairing-hash-1234567890")
	must(t, db.System().CreateChatIdentityPairing(ctx, &store.ChatIdentityPairing{
		CodeHash:  hash,
		UserID:    g.user.ID,
		Provider:  "telegram",
		ExpiresAt: now.Add(10 * time.Minute),
		CreatedAt: now,
	}))
	// Wrong provider must not consume.
	if _, err := db.System().ConsumeChatIdentityPairing(ctx, hash, "slack", now); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("wrong provider consumed: %v", err)
	}
	p, err := db.System().ConsumeChatIdentityPairing(ctx, hash, "telegram", now)
	must(t, err)
	if p.UserID != g.user.ID {
		t.Fatalf("consumed user = %q", p.UserID)
	}
	// Second consume fails (single use).
	if _, err := db.System().ConsumeChatIdentityPairing(ctx, hash, "telegram", now); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("replayed pairing: %v", err)
	}

	cid := &store.ChatIdentity{UserID: g.user.ID, Provider: "telegram", ExternalUserID: "12345", DisplayName: "@alice"}
	must(t, db.System().PutChatIdentity(ctx, cid))
	origID := cid.ID
	// Same-user update preserves existing ID and updates display name (P1-9).
	cidUpd := &store.ChatIdentity{UserID: g.user.ID, Provider: "telegram", ExternalUserID: "12345", DisplayName: "@alice_new"}
	must(t, db.System().PutChatIdentity(ctx, cidUpd))
	if cidUpd.ID != origID {
		t.Fatalf("same-user PutChatIdentity changed ID from %q to %q", origID, cidUpd.ID)
	}
	got, err := db.System().ChatIdentityByExternal(ctx, "telegram", "", "12345")
	must(t, err)
	if got.UserID != g.user.ID || got.ID != origID || got.DisplayName != "@alice_new" {
		t.Fatalf("lookup after update = %+v", got)
	}
	// Another user cannot steal the same external id.
	if err := db.System().PutChatIdentity(ctx, &store.ChatIdentity{UserID: u2.ID, Provider: "telegram", ExternalUserID: "12345"}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("cross-user hijack = %v, want ErrConflict", err)
	}
	// Another user cannot delete g.user's identity.
	if err := db.System().DeleteChatIdentity(ctx, u2.ID, cid.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-user delete = %v, want ErrNotFound", err)
	}
	must(t, db.System().DeleteChatIdentity(ctx, g.user.ID, cid.ID))

	// UpdateAlertSilence persists starts_at alongside reason and ends_at (P1-5).
	t1 := now.Truncate(time.Second)
	t2 := t1.Add(time.Hour)
	sil := &store.AlertSilence{
		ProjectID: g.project.ID,
		Reason:    "before",
		StartsAt:  t1,
		EndsAt:    t2,
		CreatedBy: g.user.ID,
	}
	must(t, os.CreateAlertSilence(ctx, sil))
	newStart := t1.Add(15 * time.Minute)
	newEnd := t2.Add(30 * time.Minute)
	sil.StartsAt = newStart
	sil.EndsAt = newEnd
	sil.Reason = "after"
	must(t, os.UpdateAlertSilence(ctx, sil))
	reloaded, err := os.AlertSilence(ctx, sil.ID)
	must(t, err)
	if !reloaded.StartsAt.Equal(newStart) || !reloaded.EndsAt.Equal(newEnd) || reloaded.Reason != "after" {
		t.Fatalf("UpdateAlertSilence round-trip failed: got start=%s end=%s reason=%q, want start=%s end=%s reason=after",
			reloaded.StartsAt, reloaded.EndsAt, reloaded.Reason, newStart, newEnd)
	}
}
