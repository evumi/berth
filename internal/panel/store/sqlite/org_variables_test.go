package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func orgVar(key string) *core.OrgVariable {
	return &core.OrgVariable{Key: key, Ciphertext: []byte("c-" + key), Nonce: []byte("n"), Last4: "abcd", Production: true}
}

func addOrgVariableCrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(t *testing.T)) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	av := orgVar("SHARED")
	av.ProjectIDs = []string{a.project.ID}
	must(t, sa.SetOrgVariable(ctx, av))
	isNotFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	cases["SetOrgVariable"] = func(t *testing.T) {
		v := orgVar("SCOPED")
		v.ProjectIDs = []string{a.project.ID}
		isNotFound(t, sb.SetOrgVariable(ctx, v))
		v = orgVar("SCOPED")
		v.ServiceIDs = []string{a.service.ID}
		isNotFound(t, sb.SetOrgVariable(ctx, v))
		// Same key in B and a caller-supplied id of A: a separate row in B.
		v = orgVar("SHARED")
		v.ID = av.ID
		must(t, sb.SetOrgVariable(ctx, v))
		if v.ID == av.ID || v.OrgID != b.org.ID {
			t.Fatal("org variable reused A's id or org")
		}
		got, err := sa.OrgVariable(ctx, av.ID)
		must(t, err)
		if string(got.Ciphertext) != "c-SHARED" || len(got.ProjectIDs) != 1 {
			t.Fatal("B's write changed A's org variable")
		}
	}
	cases["OrgVariable"] = func(t *testing.T) { _, err := sb.OrgVariable(ctx, av.ID); isNotFound(t, err) }
	cases["OrgVariables"] = func(t *testing.T) {
		l, err := sb.OrgVariables(ctx)
		must(t, err)
		for _, v := range l {
			if v.OrgID == a.org.ID || v.ID == av.ID {
				t.Fatal("listed A's org variable")
			}
		}
	}
	cases["DeleteOrgVariable"] = func(t *testing.T) {
		isNotFound(t, sb.DeleteOrgVariable(ctx, av.ID))
		if _, err := sa.OrgVariable(ctx, av.ID); err != nil {
			t.Fatal("cross-org delete removed A's org variable")
		}
	}
}

func TestOrgVariablesCRUD(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 111)
	os := db.Org(g.org.ID)

	v := orgVar("API_KEY")
	v.ServiceIDs = []string{g.service.ID}
	v.Previews, v.BuildTime = true, true
	must(t, os.SetOrgVariable(ctx, v))
	first := v.ID

	// Upsert by key keeps the id and replaces value and scope.
	w := orgVar("API_KEY")
	w.Ciphertext = []byte("rotated")
	must(t, os.SetOrgVariable(ctx, w))
	if w.ID != first {
		t.Fatalf("upsert changed id %s -> %s", first, w.ID)
	}
	got, err := os.OrgVariable(ctx, first)
	must(t, err)
	if string(got.Ciphertext) != "rotated" || got.Previews || got.BuildTime || len(got.ServiceIDs) != 0 || got.ProjectIDs == nil {
		t.Fatalf("upsert not applied: %+v", got)
	}
	must(t, os.SetOrgVariable(ctx, orgVar("ANOTHER")))
	l, err := os.OrgVariables(ctx)
	must(t, err)
	if len(l) != 2 || l[0].Key != "ANOTHER" || l[1].Key != "API_KEY" {
		t.Fatalf("list %+v", l)
	}
	// A deleted service stays in the scope list, so the variable never widens to the org.
	v = orgVar("ONLY_SVC")
	v.ServiceIDs = []string{g.service.ID}
	must(t, os.SetOrgVariable(ctx, v))
	must(t, os.DeleteService(ctx, g.service.ID))
	got, err = os.OrgVariable(ctx, v.ID)
	must(t, err)
	if len(got.ServiceIDs) != 1 {
		t.Fatal("service deletion changed the scope")
	}
	// The stale id never blocks a rotation, and stays in the scope.
	rot := orgVar("ONLY_SVC")
	rot.Ciphertext, rot.ServiceIDs = []byte("rotated"), got.ServiceIDs
	must(t, os.SetOrgVariable(ctx, rot))
	if got, err = os.OrgVariable(ctx, v.ID); err != nil || string(got.Ciphertext) != "rotated" || len(got.ServiceIDs) != 1 {
		t.Fatalf("rotation after the scoped service was deleted: %+v %v", got, err)
	}
	// A newly added id is still checked.
	rot.ServiceIDs = append(rot.ServiceIDs, "svc_missing")
	if err := os.SetOrgVariable(ctx, rot); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("added unknown service: %v", err)
	}
	must(t, os.DeleteOrgVariable(ctx, first))
	if _, err := os.OrgVariable(ctx, first); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("deleted variable: %v", err)
	}
	if err := os.SetOrgVariable(ctx, &core.OrgVariable{Key: "X"}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("missing ciphertext: %v", err)
	}
}
