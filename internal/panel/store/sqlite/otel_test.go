package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestOTelDestinationsAndServiceOTelCrossTenant(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "beta", 2)

	// Enable 'otel' project capability in org A.
	must(t, db.Org(a.org.ID).SetProjectCapability(ctx, a.project.ID, core.CapabilityOTel, true, a.user.ID, now()))
	caps, err := db.Org(a.org.ID).ProjectCapabilities(ctx, a.project.ID)
	must(t, err)
	if len(caps) != 1 || caps[0] != core.CapabilityOTel {
		t.Fatalf("capabilities = %v, want [otel]", caps)
	}

	// Persist Service.OTel round-trip.
	ratio := 0.25
	norm := 0.2
	svc, err := db.Org(a.org.ID).Service(ctx, a.service.ID)
	must(t, err)
	svc.OTel = &core.ServiceOTel{
		Mode:               core.OTelModeOn,
		ServiceName:        "checkout-api",
		Protocol:           core.OTelSDKProtocolHTTP,
		TracesSamplerRatio: &ratio,
		SlowThresholdMS:    300,
		StoreNormalRatio:   &norm,
		Signals:            []string{core.OTelSignalTraces, core.OTelSignalMetrics},
		EdgeTracing:        true,
	}
	must(t, db.Org(a.org.ID).UpdateService(ctx, svc))
	gotSvc, err := db.Org(a.org.ID).Service(ctx, a.service.ID)
	must(t, err)
	if gotSvc.OTel == nil || gotSvc.OTel.ServiceName != "checkout-api" || gotSvc.OTel.SlowThresholdMS != 300 || !gotSvc.OTel.EdgeTracing {
		t.Fatalf("service otel roundtrip = %+v", gotSvc.OTel)
	}

	// Create external and in-Berth service OTel destinations in org A.
	ext := &core.OTelDestination{
		ID:               "otd_ext1",
		Name:             "Grafana",
		TargetType:       core.OTelTargetExternal,
		Protocol:         core.OTelProtocolHTTP,
		Endpoint:         "https://otlp.example.com",
		Headers:          []core.OTelDestinationHeader{{Name: "Authorization", Last4: "1234"}},
		Signals:          []string{core.OTelSignalTraces, core.OTelSignalMetrics, core.OTelSignalLogs},
		ProjectIDs:       []string{a.project.ID},
		TraceURLTemplate: "https://grafana.example.com/explore?traceId={{trace_id}}",
		Enabled:          true,
		CreatedBy:        a.user.ID,
	}
	must(t, db.Org(a.org.ID).CreateOTelDestination(ctx, ext, store.SealedSecret{Cipher: []byte("ct"), Nonce: []byte("nn")}))

	svcDest := &core.OTelDestination{
		ID:              "otd_svc1",
		Name:            "Local LGTM",
		TargetType:      core.OTelTargetService,
		Protocol:        core.OTelProtocolHTTP,
		TargetServiceID: a.service.ID,
		TargetPort:      4318,
		Signals:         []string{core.OTelSignalTraces},
		Enabled:         true,
	}
	must(t, db.Org(a.org.ID).CreateOTelDestination(ctx, svcDest, store.SealedSecret{}))

	// Cross-tenant isolation: org B cannot see, read headers, update, or delete org A's destinations,
	// nor target org A's project or service.
	if listB, err := db.Org(b.org.ID).OTelDestinations(ctx); err != nil || len(listB) != 0 {
		t.Fatalf("org B saw destinations: %v %v", listB, err)
	}
	if _, err := db.Org(b.org.ID).OTelDestination(ctx, ext.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant get = %v, want ErrNotFound", err)
	}
	if _, err := db.Org(b.org.ID).OTelDestinationHeaders(ctx, ext.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant headers = %v, want ErrNotFound", err)
	}
	if err := db.Org(b.org.ID).DeleteOTelDestination(ctx, ext.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant delete = %v, want ErrNotFound", err)
	}
	badSvc := &core.OTelDestination{
		ID:              "otd_cross",
		Name:            "Cross",
		TargetType:      core.OTelTargetService,
		Protocol:        core.OTelProtocolHTTP,
		TargetServiceID: a.service.ID,
		TargetPort:      4318,
		Signals:         []string{core.OTelSignalTraces},
	}
	if err := db.Org(b.org.ID).CreateOTelDestination(ctx, badSvc, store.SealedSecret{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant target_service_id = %v, want ErrNotFound", err)
	}

	// System enumeration sees both.
	all, err := db.System().AllOTelDestinations(ctx)
	must(t, err)
	if len(all) != 2 {
		t.Fatalf("AllOTelDestinations = %d, want 2", len(all))
	}
	must(t, db.Org(a.org.ID).DeleteOTelDestination(ctx, ext.ID))
	if _, err := db.Org(a.org.ID).OTelDestination(ctx, ext.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("deleted dest still found: %v", err)
	}
}

func otelCrossTenant(t *testing.T, db *DB, a, b *graph) map[string]func(*testing.T) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	d := &core.OTelDestination{
		ID:         "otd_ct_alpha",
		Name:       "Alpha OTLP",
		TargetType: core.OTelTargetExternal,
		Protocol:   core.OTelProtocolHTTP,
		Endpoint:   "https://otlp.alpha.example",
		Signals:    []string{core.OTelSignalTraces},
		Enabled:    true,
	}
	must(t, sa.CreateOTelDestination(ctx, d, store.SealedSecret{Cipher: []byte("c"), Nonce: []byte("n")}))
	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	return map[string]func(*testing.T){
		"OTelDestinations": func(t *testing.T) {
			l, err := sb.OTelDestinations(ctx)
			must(t, err)
			for _, x := range l {
				if x.ID == d.ID || x.OrgID == a.org.ID {
					t.Fatalf("leaked org A destination: %+v", x)
				}
			}
		},
		"OTelDestination":        func(t *testing.T) { _, err := sb.OTelDestination(ctx, d.ID); notFound(t, err) },
		"OTelDestinationHeaders": func(t *testing.T) { _, err := sb.OTelDestinationHeaders(ctx, d.ID); notFound(t, err) },
		"CreateOTelDestination": func(t *testing.T) {
			bad := *d
			bad.ID, bad.Name, bad.ProjectIDs = "otd_ct_bad", "CrossProj", []string{a.project.ID}
			notFound(t, sb.CreateOTelDestination(ctx, &bad, store.SealedSecret{}))
		},
		"UpdateOTelDestination": func(t *testing.T) {
			u := *d
			u.Name = "Hijacked"
			notFound(t, sb.UpdateOTelDestination(ctx, &u, nil))
		},
		"DeleteOTelDestination": func(t *testing.T) { notFound(t, sb.DeleteOTelDestination(ctx, d.ID)) },
		"PutOTelDestinationDelivery": func(t *testing.T) {
			must(t, sb.PutOTelDestinationDelivery(ctx, d.ID, now(), now(), "hijack"))
			got, err := sa.OTelDestination(ctx, d.ID)
			must(t, err)
			if got.LastErrorClass == "hijack" {
				t.Fatal("cross-tenant PutOTelDestinationDelivery modified org A")
			}
		},
		"OTelSentryKey": func(t *testing.T) {
			sk := &core.OTelSentryKey{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, PublicKey: "0123456789abcdef0123456789abcdef"}
			must(t, sa.UpsertOTelSentryKey(ctx, sk))
			_, err := sb.OTelSentryKey(ctx, a.service.ID, a.prod.ID)
			notFound(t, err)
		},
		"UpsertOTelSentryKey": func(t *testing.T) {
			notFound(t, sb.UpsertOTelSentryKey(ctx, &core.OTelSentryKey{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, PublicKey: "fedcba9876543210fedcba9876543210"}))
			notFound(t, sb.UpsertOTelSentryKey(ctx, &core.OTelSentryKey{ServiceID: b.service.ID, EnvironmentID: a.prod.ID, PublicKey: "fedcba9876543210fedcba9876543210"}))
		},
		"DeleteOTelSentryKey": func(t *testing.T) {
			sk := &core.OTelSentryKey{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, PublicKey: "abcdef0123456789abcdef0123456789"}
			must(t, sa.UpsertOTelSentryKey(ctx, sk))
			notFound(t, sb.DeleteOTelSentryKey(ctx, a.service.ID, a.prod.ID))
			got, err := sa.OTelSentryKey(ctx, a.service.ID, a.prod.ID)
			must(t, err)
			if got.ProjectNum != sk.ProjectNum {
				t.Fatalf("org A sentry key altered: %+v", got)
			}
		},
	}
}
