package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestServiceDeploymentRegions(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "bravo", 2)
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)

	// A service created without regions reads back as [] (JSON [], never null).
	got, err := sa.Service(ctx, a.service.ID)
	must(t, err)
	if got.DeploymentRegions == nil || len(got.DeploymentRegions) != 0 {
		t.Fatalf("default = %#v, want []", got.DeploymentRegions)
	}
	if j, _ := json.Marshal(got); !json.Valid(j) || !strings.Contains(string(j), `"deployment_regions":[]`) {
		t.Fatalf("json %s", j)
	}

	// Rows that predate the column read as Auto.
	_, err = db.db.ExecContext(ctx, `UPDATE services SET deployment_regions = '' WHERE id = ?`, a.service.ID)
	must(t, err)
	got, err = sa.Service(ctx, a.service.ID)
	must(t, err)
	if got.DeploymentRegions == nil || len(got.DeploymentRegions) != 0 {
		t.Fatalf("empty column = %#v", got.DeploymentRegions)
	}
	var raw string
	must(t, db.db.QueryRowContext(ctx, `SELECT deployment_regions FROM services WHERE id = ?`, b.service.ID).Scan(&raw))
	if raw != "[]" {
		t.Fatalf("stored default %q", raw)
	}

	// Round trip through create, update and list, order kept.
	sv := &core.Service{ProjectID: a.project.ID, Slug: "api", Name: "api", DeploymentRegions: []string{"us-west", "hk"},
		Source: core.Source{Type: core.SourceImage, Image: "x:1"}}
	sv.Defaults()
	must(t, sa.CreateService(ctx, sv))
	got, err = sa.Service(ctx, sv.ID)
	must(t, err)
	if !reflect.DeepEqual(got.DeploymentRegions, []string{"us-west", "hk"}) {
		t.Fatalf("created %v", got.DeploymentRegions)
	}
	got.DeploymentRegions = []string{"sg"}
	must(t, sa.UpdateService(ctx, got))
	list, err := sa.Services(ctx, a.project.ID)
	must(t, err)
	for _, s := range list {
		if s.ID == sv.ID && !reflect.DeepEqual(s.DeploymentRegions, []string{"sg"}) {
			t.Fatalf("updated %v", s.DeploymentRegions)
		}
		if s.DeploymentRegions == nil {
			t.Fatalf("nil regions for %s", s.ID)
		}
	}
	got.DeploymentRegions = nil
	must(t, sa.UpdateService(ctx, got))
	must(t, db.db.QueryRowContext(ctx, `SELECT deployment_regions FROM services WHERE id = ?`, sv.ID).Scan(&raw))
	if raw != "[]" {
		t.Fatalf("nil stored as %q", raw)
	}

	// Cross tenant: org B can neither read nor change A's list.
	got.DeploymentRegions = []string{"hk"}
	must(t, sa.UpdateService(ctx, got))
	if _, err := sb.Service(ctx, sv.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("B read A's service: %v", err)
	}
	evil := *got
	evil.DeploymentRegions = []string{"evil"}
	if err := sb.UpdateService(ctx, &evil); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("B updated A's service: %v", err)
	}
	bl, err := sb.Services(ctx, a.project.ID)
	must(t, err)
	if len(bl) != 0 {
		t.Fatalf("B listed A's services: %v", bl)
	}
	got, err = sa.Service(ctx, sv.ID)
	must(t, err)
	if !reflect.DeepEqual(got.DeploymentRegions, []string{"hk"}) {
		t.Fatalf("A's list changed to %v", got.DeploymentRegions)
	}
}
