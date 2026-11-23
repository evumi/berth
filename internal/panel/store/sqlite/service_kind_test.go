package sqlite

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// Rows written before 0083 have no kind; the column default makes them HTTP services.
func TestServiceKindMigrationDefault(t *testing.T) {
	skipPG(t) // edits or reads the SQLite schema directly
	db := openTest(t)
	var dflt string
	if err := db.db.QueryRow(`SELECT dflt_value FROM pragma_table_info('services') WHERE name = 'kind'`).Scan(&dflt); err != nil {
		t.Fatal(err)
	}
	if dflt != "'http'" {
		t.Fatalf("kind default %q", dflt)
	}
}

func TestServiceKindRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 7)
	os := db.Org(g.org.ID)
	for _, tc := range []struct {
		name string
		in   core.ServiceKind
		want core.ServiceKind
	}{
		{"unset", "", core.ServiceHTTP},
		{"grpc", core.ServiceGRPC, core.ServiceGRPC},
		{"background", core.ServiceBackground, core.ServiceBackground},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &core.Service{ProjectID: g.project.ID, Slug: "k-" + tc.name, Name: "k-" + tc.name, Kind: tc.in,
				Source: core.Source{Type: core.SourceImage, Image: "busybox:1"},
				Health: core.HealthCheck{GRPCService: "pkg.Svc", Command: []string{"/bin/check", "--quick"}}}
			must(t, os.CreateService(ctx, s))
			got, err := os.Service(ctx, s.ID)
			must(t, err)
			if got.Kind != tc.want || got.Health.GRPCService != "pkg.Svc" || len(got.Health.Command) != 2 {
				t.Fatalf("read back kind %q health %+v", got.Kind, got.Health)
			}
			got.Kind = core.ServiceBackground
			must(t, os.UpdateService(ctx, got))
			if again, _ := os.Service(ctx, s.ID); again.Kind != core.ServiceBackground {
				t.Fatalf("updated kind %q", again.Kind)
			}
		})
	}
}

// An instance keeps the kind and health check its container was created with.
func TestInstanceKindSnapshot(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "acme", 8)
	os := db.Org(g.org.ID)
	i := &core.Instance{DeploymentID: g.deployment.ID, NodeID: g.instance.NodeID, Kind: core.ServiceBackground, Healthcheck: true, GRPCService: "pkg.Svc"}
	must(t, os.CreateInstance(ctx, i))
	got, err := os.Instance(ctx, i.ID)
	must(t, err)
	if got.Kind != core.ServiceBackground || !got.Healthcheck || got.GRPCService != "pkg.Svc" {
		t.Fatalf("instance %+v", got)
	}
	// Rows written without a kind read as http.
	if old, _ := os.Instance(ctx, g.instance.ID); old.ServiceKind() != core.ServiceHTTP || old.Healthcheck {
		t.Fatalf("legacy instance %+v", old)
	}
}
