package sqlite

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func addCICrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(*testing.T)) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	now := time.Now().UTC()

	nf := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}

	hA := sha256.Sum256([]byte("bmt_alpha_secret"))
	mtA := &store.MachineToken{
		ProjectID: a.project.ID, Name: "ci-alpha", Role: core.RoleMember,
		Scopes: []string{"deploy", "services:read"}, AllowCIDRs: []string{"203.0.113.0/24"},
		Hash: hA[:], Last4: "cret", ExpiresAt: now.Add(30 * 24 * time.Hour), CreatedBy: a.user.ID, CreatedAt: now,
	}
	must(t, sa.CreateMachineToken(ctx, mtA, 50))

	dhAHash := sha256.Sum256([]byte("bdh_alpha_hook"))
	dhA := &store.DeployHook{
		ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Name: "prod-hook-a", Mode: "rebuild",
		AllowRefOverride: true, Hash: dhAHash[:], Last4: "hook", CreatedBy: a.user.ID, CreatedAt: now,
	}
	must(t, sa.CreateDeployHook(ctx, dhA, 10))

	trust := func(id string) *store.DeployTrust {
		return &store.DeployTrust{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, RepositoryID: id, Ref: "refs/heads/main", CreatedBy: a.user.ID, CreatedAt: now}
	}
	trA := trust("42")
	must(t, sa.CreateDeployTrust(ctx, trA, 10))
	grant := func(secret, trustID string) *store.DeployGrant {
		h := sha256.Sum256([]byte(secret))
		return &store.DeployGrant{TrustID: trustID, Hash: h[:], CreatedAt: now, ExpiresAt: now.Add(15 * time.Minute)}
	}

	cases["CreateDeployTrust"] = func(t *testing.T) {
		nf(t, sb.CreateDeployTrust(ctx, trust("43"), 10))
		preview := trust("44")
		preview.EnvironmentID = a.preview.ID
		if err := sa.CreateDeployTrust(ctx, preview, 10); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("preview deploy trust: want ErrInvalid, got %v", err)
		}
		open := trust("45")
		open.Ref = ""
		if err := sa.CreateDeployTrust(ctx, open, 10); !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("trust of every branch: want ErrInvalid, got %v", err)
		}
		if err := sa.CreateDeployTrust(ctx, trust("42"), 10); !errors.Is(err, core.ErrConflict) {
			t.Fatalf("duplicate deploy trust: want ErrConflict, got %v", err)
		}
		if err := sa.CreateDeployTrust(ctx, trust("46"), 1); !errors.Is(err, core.ErrQuotaExceeded) {
			t.Fatalf("deploy trust limit: want ErrQuotaExceeded, got %v", err)
		}
	}
	cases["DeployTrusts"] = func(t *testing.T) {
		_, err := sb.DeployTrusts(ctx, a.service.ID)
		nf(t, err)
	}
	cases["DeployTrust"] = func(t *testing.T) {
		_, err := sb.DeployTrust(ctx, trA.ID)
		nf(t, err)
	}
	cases["DeleteDeployTrust"] = func(t *testing.T) {
		nf(t, sb.DeleteDeployTrust(ctx, trA.ID))
		if _, err := sa.DeployTrust(ctx, trA.ID); err != nil {
			t.Fatalf("org A deploy trust deleted by org B: %v", err)
		}
	}
	cases["CreateDeployGrant"] = func(t *testing.T) {
		nf(t, sb.CreateDeployGrant(ctx, grant("bdg_b", trA.ID), "jti-b", now.Add(time.Hour)))
		if got, err := sa.DeployTrust(ctx, trA.ID); err != nil || !got.LastUsedAt.IsZero() {
			t.Fatalf("org A deploy trust used by org B: %+v %v", got, err)
		}
		// The refused request did not spend the jti; the accepted one does, exactly once.
		must(t, sa.CreateDeployGrant(ctx, grant("bdg_a", trA.ID), "jti-b", now.Add(time.Hour)))
		if err := sa.CreateDeployGrant(ctx, grant("bdg_replay", trA.ID), "jti-b", now.Add(time.Hour)); !errors.Is(err, core.ErrConflict) {
			t.Fatalf("replayed jti: want ErrConflict, got %v", err)
		}
		_, err := db.System().DeployGrantByHash(ctx, grant("bdg_replay", "").Hash)
		nf(t, err)

		// Deleting a trust revokes its grants.
		tr := trust("47")
		must(t, sa.CreateDeployTrust(ctx, tr, 10))
		must(t, sa.CreateDeployGrant(ctx, grant("bdg_c", tr.ID), "jti-c", now.Add(time.Hour)))
		g, err := db.System().DeployGrantByHash(ctx, grant("bdg_c", "").Hash)
		must(t, err)
		if g.OrgID != a.org.ID || g.TrustID != tr.ID || !g.ExpiresAt.Equal(now.Add(15*time.Minute).Truncate(time.Nanosecond)) {
			t.Fatalf("grant %+v", g)
		}
		must(t, sa.DeleteDeployTrust(ctx, tr.ID))
		_, err = db.System().DeployGrantByHash(ctx, grant("bdg_c", "").Hash)
		nf(t, err)
	}
	cases["CreateMachineToken"] = func(t *testing.T) {
		h := sha256.Sum256([]byte("bmt_cross_proj"))
		err := sb.CreateMachineToken(ctx, &store.MachineToken{
			ProjectID: a.project.ID, Name: "hijack", Role: core.RoleViewer,
			Scopes: []string{"services:read"}, Hash: h[:], Last4: "proj",
			ExpiresAt: now.Add(24 * time.Hour), CreatedBy: b.user.ID,
		}, 50)
		nf(t, err)
	}
	cases["MachineTokens"] = func(t *testing.T) {
		l, err := sb.MachineTokens(ctx)
		must(t, err)
		for _, x := range l {
			if x.OrgID == a.org.ID || x.ID == mtA.ID {
				t.Fatalf("org A machine token leaked to B: %+v", x)
			}
		}
	}
	cases["MachineToken"] = func(t *testing.T) {
		_, err := sb.MachineToken(ctx, mtA.ID)
		nf(t, err)
	}
	cases["RevokeMachineToken"] = func(t *testing.T) {
		nf(t, sb.RevokeMachineToken(ctx, mtA.ID, now))
		got, err := sa.MachineToken(ctx, mtA.ID)
		must(t, err)
		if !got.RevokedAt.IsZero() {
			t.Fatal("org A machine token was revoked by org B")
		}
	}
	cases["TouchMachineToken"] = func(t *testing.T) {
		nf(t, sb.TouchMachineToken(ctx, mtA.ID, now))
		got, err := sa.MachineToken(ctx, mtA.ID)
		must(t, err)
		if !got.LastUsedAt.IsZero() {
			t.Fatal("org A machine token was touched by org B")
		}
	}
	cases["CreateDeployHook"] = func(t *testing.T) {
		h := sha256.Sum256([]byte("bdh_cross_svc"))
		nf(t, sb.CreateDeployHook(ctx, &store.DeployHook{
			ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Name: "hijack", Mode: "rebuild",
			Hash: h[:], Last4: "xxxx", CreatedBy: b.user.ID,
		}, 10))
		// Preview environment rejected even in own org.
		h2 := sha256.Sum256([]byte("bdh_preview_own"))
		err := sa.CreateDeployHook(ctx, &store.DeployHook{
			ServiceID: a.service.ID, EnvironmentID: a.preview.ID, Name: "bad-preview", Mode: "rebuild",
			Hash: h2[:], Last4: "xxxx", CreatedBy: a.user.ID,
		}, 10)
		if !errors.Is(err, core.ErrInvalid) {
			t.Fatalf("preview deploy hook: want ErrInvalid, got %v", err)
		}
	}
	cases["DeployHooks"] = func(t *testing.T) {
		_, err := sb.DeployHooks(ctx, a.service.ID)
		nf(t, err)
	}
	cases["DeployHook"] = func(t *testing.T) {
		_, err := sb.DeployHook(ctx, dhA.ID)
		nf(t, err)
	}
	cases["DeleteDeployHook"] = func(t *testing.T) {
		nf(t, sb.DeleteDeployHook(ctx, dhA.ID))
		if _, err := sa.DeployHook(ctx, dhA.ID); err != nil {
			t.Fatalf("org A deploy hook deleted by org B: %v", err)
		}
	}
	cases["RecordDeployHookTrigger"] = func(t *testing.T) {
		nf(t, sb.RecordDeployHookTrigger(ctx, dhA.ID, now))
		got, err := sa.DeployHook(ctx, dhA.ID)
		must(t, err)
		if got.TriggerCount != 0 || !got.LastTriggeredAt.IsZero() {
			t.Fatal("org A deploy hook triggered by org B")
		}
	}
}
