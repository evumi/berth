package sqlite

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestNodeOfflineSurvivesAgentUpdates(t *testing.T) {
	ctx := context.Background()
	sys := openTest(t).System()
	must(t, sys.UpsertNode(ctx, &core.Node{ID: "n", Name: "worker", Status: core.NodeOnline, CertSerial: "serial"}))
	stale, err := sys.Node(ctx, "n")
	must(t, err)
	at := time.Now().UTC().Truncate(time.Second)
	must(t, sys.SetNodeOffline(ctx, "n", core.NodeOfflineMoving, "", &at))
	stale.Version = "upgraded"
	must(t, sys.UpsertNode(ctx, stale))
	must(t, sys.UpdateNodeIfSerial(ctx, stale, "serial"))
	got, err := sys.Node(ctx, "n")
	must(t, err)
	if got.OfflineState != core.NodeOfflineMoving || got.OfflineAt == nil || !got.OfflineAt.Equal(at) {
		t.Fatalf("agent update erased admin state: %+v", got)
	}
	must(t, sys.SetNodeOffline(ctx, "n", core.NodeOfflineFailed, "interrupted", &at))
	got, err = sys.Node(ctx, "n")
	must(t, err)
	if got.OfflineError != "interrupted" {
		t.Fatal("failure missing")
	}
	must(t, sys.SetNodeOffline(ctx, "n", core.NodeInService, "", nil))
	got, err = sys.Node(ctx, "n")
	must(t, err)
	if got.OfflineState != "" || got.OfflineAt != nil || got.OfflineError != "" {
		t.Fatalf("not cleared: %+v", got)
	}
	if err := sys.SetNodeOffline(ctx, "missing", core.NodeOfflineDone, "", nil); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestExternalTLSRoundTripAndTenantIsolation(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a, b := buildGraph(t, db, "alpha", 1), buildGraph(t, db, "beta", 2)
	os := db.Org(a.org.ID)
	row := &store.ExternalAccess{ServiceID: a.service.ID, TLS: true, TLSCertPEM: "public certificate", TLSKeySealed: []byte("sealed ciphertext"), TLSHosts: []string{"db.example.org", "192.0.2.1"}, AllowCIDRs: []string{"192.0.2.0/24"}}
	must(t, os.SetExternalAccess(ctx, row))
	got, err := os.ExternalAccess(ctx, a.service.ID)
	must(t, err)
	if !got.TLS || got.TLSCertPEM != row.TLSCertPEM || !bytes.Equal(got.TLSKeySealed, row.TLSKeySealed) || !reflect.DeepEqual(got.TLSHosts, row.TLSHosts) {
		t.Fatal("TLS fields did not round-trip")
	}
	other := db.Org(b.org.ID)
	if _, err := other.ExternalAccess(ctx, a.service.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant read: %v", err)
	}
	if err := other.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: a.service.ID, TLSCertPEM: "replacement"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant write: %v", err)
	}
	got, err = os.ExternalAccess(ctx, a.service.ID)
	must(t, err)
	if got.TLSCertPEM != row.TLSCertPEM {
		t.Fatal("another org changed certificate")
	}
}
