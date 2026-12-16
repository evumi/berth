package api

import (
	"slices"
	"testing"

	ff "github.com/evumi/berth/internal/flags"
	panelflags "github.com/evumi/berth/internal/panel/flags"
)

func setupFlagUsers(t *testing.T, h *harness, w *world) (viewer *client, other *client, orgB string) {
	t.Helper()
	h.createUser("viewer-ff@example.com", "viewer password 123")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer-ff@example.com", "role": "viewer"}, nil)
	viewer = h.login("viewer-ff@example.com", "viewer password 123")

	h.createUser("other-ff@example.com", "other password 123")
	other = h.login("other-ff@example.com", "other password 123")
	var ob struct {
		ID string `json:"id"`
	}
	other.must(201, "POST", "/orgs", map[string]string{"name": "Beta Org"}, &ob)
	return viewer, other, ob.ID
}

func TestProjectFlagsAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	viewer, other, _ := setupFlagUsers(t, h, w)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/environments/" + w.prod + "/flags"

	// 1. Initial GET returns empty version 0.
	var got projectFlagsView
	c.must(200, "GET", base, nil, &got)
	if got.Version != 0 || len(got.Flags) != 0 {
		t.Fatalf("empty flags: %+v", got)
	}

	// 2. Cross-tenant isolation (org B cannot access org A's project flags).
	other.must(404, "GET", base, nil, nil)
	other.must(404, "POST", base, map[string]any{"key": "evil", "status": "running"}, nil)

	// 3. Viewer can read and simulate, but cannot mutate.
	viewer.must(200, "GET", base, nil, nil)
	viewer.must(200, "POST", base+"/evaluate", map[string]any{"subject": "u1"}, nil)
	viewer.must(403, "POST", base, map[string]any{"key": "nope", "status": "running"}, nil)

	// 4. Create a multi-arm flag with overrides and rules.
	c.must(200, "POST", base, map[string]any{
		"key":              "checkout_v2",
		"name":             "Checkout v2",
		"status":           "running",
		"percentage":       25.5,
		"variants":         map[string]int{"fast": 1, "classic": 1},
		"overrides":        map[string]string{"usr_vip": "fast"},
		"internal_variant": "fast",
		"client_exposed":   true,
	}, &got)
	if got.Version != 1 || len(got.Flags) != 1 || got.Flags[0].Salt == "" {
		t.Fatalf("after create: %+v", got)
	}
	origSalt := got.Flags[0].Salt

	// 5. Evaluate simulator.
	var evalOut struct {
		Version int64                `json:"version"`
		Flags   map[string]ff.Result `json:"flags"`
	}
	c.must(200, "POST", base+"/evaluate", map[string]any{"subject": "usr_vip"}, &evalOut)
	if evalOut.Version != 1 || !evalOut.Flags["checkout_v2"].Enabled || evalOut.Flags["checkout_v2"].Variant != "fast" || evalOut.Flags["checkout_v2"].Reason != ff.ReasonOverride {
		t.Fatalf("unexpected evaluate: %+v", evalOut)
	}

	// 6. Rotate salt bumps version and changes salt.
	c.must(200, "POST", base+"/checkout_v2/rotate-salt", map[string]any{"base_version": 1}, &got)
	if got.Version != 2 || got.Flags[0].Salt == origSalt {
		t.Fatalf("rotate salt failed: %+v", got)
	}

	// 7. Stale CAS PUT fails with 409.
	c.must(409, "PUT", base, map[string]any{"flags": []any{}, "base_version": 1}, nil)

	// 8. Versions + rollback to v1 restores original salt in v3.
	var vers struct {
		Items []projectFlagVersionView `json:"items"`
	}
	c.must(200, "GET", base+"/versions", nil, &vers)
	if len(vers.Items) != 2 || vers.Items[0].Version != 2 {
		t.Fatalf("versions = %+v", vers.Items)
	}
	c.must(200, "POST", base+"/rollback", map[string]any{"version": 1, "base_version": 2}, &got)
	if got.Version != 3 || got.Flags[0].Salt != origSalt {
		t.Fatalf("rollback failed: %+v", got)
	}

	// 9. Delete flag.
	c.must(200, "DELETE", base+"/checkout_v2?base_version=3", nil, &got)
	if got.Version != 4 || len(got.Flags) != 0 {
		t.Fatalf("delete failed: %+v", got)
	}

	// 10. Evaluate simulator rejects >200 keys with 422 (M1).
	tooManyKeys := make([]string, ff.MaxFlags+1)
	for i := range tooManyKeys {
		tooManyKeys[i] = "k"
	}
	c.must(422, "POST", base+"/evaluate", map[string]any{"subject": "u1", "keys": tooManyKeys}, nil)
}

func TestPlatformFlagsAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	viewer, other, orgB := setupFlagUsers(t, h, w)

	// Non-platform-admin (other org owner & orgA viewer) gets 403 on all platform flag endpoints.
	for _, cl := range []*client{other, viewer} {
		cl.must(403, "GET", "/platform/feature-flags", nil, nil)
		cl.must(403, "POST", "/platform/feature-flags", map[string]any{"key": "x"}, nil)
		cl.must(403, "GET", "/platform/orgs/"+w.orgA+"/feature-flags", nil, nil)
		cl.must(403, "PUT", "/platform/orgs/"+w.orgA+"/feature-flags", map[string]any{"feature_flags": []string{"x"}}, nil)
	}

	// Platform admin lists summary (includes built-in catalog).
	var sum struct {
		Items []panelflags.PlatformFlagView `json:"items"`
	}
	w.owner.must(200, "GET", "/platform/feature-flags", nil, &sum)
	if len(sum.Items) < len(panelflags.PlatformCatalog) {
		t.Fatalf("summary too short: %+v", sum.Items)
	}

	// Toggle internal-access: allowed on rollout flag, rejected (422) on org-only contractual flag.
	w.owner.must(422, "PUT", "/platform/feature-flags/zero-retention-logs/internal-access", map[string]any{"enabled": true}, nil)
	var toggled panelflags.PlatformFlagView
	w.owner.must(200, "PUT", "/platform/feature-flags/experimental-storage-cluster/internal-access", map[string]any{"enabled": true}, &toggled)
	if toggled.InternalAccess == nil || !*toggled.InternalAccess {
		t.Fatalf("internal_access not enabled: %+v", toggled)
	}

	// Create custom platform flag with holdout_required.
	var created panelflags.PlatformFlagView
	w.owner.must(201, "POST", "/platform/feature-flags", map[string]any{
		"key":              "rollout-v2",
		"name":             "Rollout V2",
		"status":           "running",
		"percentage":       10,
		"holdout_required": true,
	}, &created)
	if created.Key != "rollout-v2" || !created.HoldoutRequired {
		t.Fatalf("created = %+v", created)
	}
	// Holdout blocks lowering percentage.
	w.owner.must(422, "PUT", "/platform/feature-flags/rollout-v2", map[string]any{"percentage": 5}, nil)
	// Holdout blocks deleting while running.
	w.owner.must(422, "DELETE", "/platform/feature-flags/rollout-v2", nil, nil)

	// Duplicate custom platform flag key returns 409 with field="key" (M7).
	var dupErr struct {
		Error struct {
			Code  string `json:"code"`
			Field string `json:"field"`
		} `json:"error"`
	}
	w.owner.must(409, "POST", "/platform/feature-flags", map[string]any{"key": "rollout-v2"}, &dupErr)
	if dupErr.Error.Field != "key" {
		t.Fatalf("duplicate platform flag error field = %q, want %q", dupErr.Error.Field, "key")
	}

	// Grant orgB explicit flags (including a custom backend slug).
	var orgView panelflags.OrgPlatformFlagsView
	w.owner.must(200, "PUT", "/platform/orgs/"+orgB+"/feature-flags", map[string]any{
		"feature_flags": []string{"zero-retention-logs", "custom-backend-entitlement"},
	}, &orgView)
	if !slices.Contains(orgView.FeatureFlags, "zero-retention-logs") || !slices.Contains(orgView.FeatureFlags, "custom-backend-entitlement") {
		t.Fatalf("orgB flags = %+v", orgView.FeatureFlags)
	}

	// Simulator evaluates orgB.
	var sim ff.Result
	w.owner.must(200, "POST", "/platform/feature-flags/zero-retention-logs/evaluate", map[string]any{
		"org_id": orgB,
	}, &sim)
	if !sim.Enabled || sim.Reason != ff.ReasonOverride {
		t.Fatalf("sim = %+v", sim)
	}

	// Org B member sees its effective flags via /me and /orgs/{org}/feature-flags,
	// without leaking platform-admin-only internal flags.
	var meOut struct {
		Orgs []struct {
			Org          struct{ ID string } `json:"org"`
			FeatureFlags []string            `json:"feature_flags"`
		} `json:"orgs"`
	}
	other.must(200, "GET", "/me", nil, &meOut)
	foundOrgB := false
	for _, o := range meOut.Orgs {
		if o.Org.ID == orgB {
			foundOrgB = true
			if !slices.Contains(o.FeatureFlags, "zero-retention-logs") || !slices.Contains(o.FeatureFlags, "custom-backend-entitlement") {
				t.Fatalf("/me missing orgB flags: %v", o.FeatureFlags)
			}
			if slices.Contains(o.FeatureFlags, "experimental-storage-cluster") {
				t.Fatalf("/me leaked internal-only flag to non-admin: %v", o.FeatureFlags)
			}
		}
	}
	if !foundOrgB {
		t.Fatal("orgB missing from /me")
	}

	var effOut struct {
		FeatureFlags []string                  `json:"feature_flags"`
		Flags        map[string]map[string]any `json:"flags"`
	}
	other.must(200, "GET", "/orgs/"+orgB+"/feature-flags", nil, &effOut)
	if !slices.Contains(effOut.FeatureFlags, "zero-retention-logs") {
		t.Fatalf("GET /orgs/{org}/feature-flags = %+v", effOut)
	}
	// Non-admin must NOT see disabled/off/internal-only platform flags or internal reason/rule_id diagnostics (H4).
	if _, leaked := effOut.Flags["experimental-storage-cluster"]; leaked {
		t.Fatalf("non-admin GET /orgs/{org}/feature-flags leaked disabled/internal flag: %+v", effOut.Flags)
	}
	if zrl, ok := effOut.Flags["zero-retention-logs"]; !ok {
		t.Fatalf("expected enabled zero-retention-logs in flags map: %+v", effOut.Flags)
	} else {
		if _, hasReason := zrl["reason"]; hasReason {
			t.Fatalf("non-admin flag leaked reason: %+v", zrl)
		}
		if _, hasRule := zrl["rule_id"]; hasRule {
			t.Fatalf("non-admin flag leaked rule_id: %+v", zrl)
		}
	}
}
