package otel

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/otelstore"
)

func TestQueryAlertREDIdleAfterIncident(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 12, 45, 0, 0, time.UTC)
	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_a", Slug: "acmeinc", Name: "Acme"}, "usr_a", nil); err != nil {
		t.Fatal(err)
	}
	tel, err := otelstore.Open(t.TempDir(), otelstore.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer tel.Close()
	incident := now.Add(-6 * time.Hour)
	if _, err := tel.IngestBatch(ctx, "org_a", "acmeinc", "b1", []otelwire.REDBucket{{
		OrgID: "org_a", ServiceID: "svc_a", EnvironmentID: "env_a", BucketUnix: incident.Unix(),
		Operation: "GET /x", Requests: 100, Errors: 100, DurationSumUS: 500_000_000, Hist: []uint32{0, 0, 100},
	}}, nil, incident); err != nil {
		t.Fatal(err)
	}
	m := New(Config{Store: st, Telemetry: tel, Now: func() time.Time { return now }})

	snap, ok := m.QueryAlertRED(ctx, "org_a", "svc_a", "env_a", 5*time.Minute)
	if !ok {
		t.Fatal("no snapshot")
	}
	if snap.Requests != 0 || snap.Errors != 0 || snap.ErrorRate != 0 || snap.P95MS != 0 {
		t.Fatalf("idle service snapshot = %+v", snap)
	}
}
