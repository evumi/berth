package analytics

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func onlyConnectionID(t *testing.T, e *testEnv) string {
	t.Helper()
	if len(e.org.conns) != 1 {
		t.Fatalf("connections = %d, want 1", len(e.org.conns))
	}
	for id := range e.org.conns {
		return id
	}
	return ""
}

func TestDeleteConnectionRevokesAndUnlinksBinding(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	e.org.bindings["svc_1|env_1"].CollectionMode = core.AnalyticsCollectionHost
	routes := &countRouter{}
	revoked, err := e.svc.DeleteConnection(context.Background(), "org_1", "usr_1", onlyConnectionID(t, e), routes)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if routes.n != 1 {
		t.Fatalf("routes refreshed %d times, want once so edge stops injecting", routes.n)
	}
	if b := e.org.bindings["svc_1|env_1"]; b.CollectionMode != core.AnalyticsCollectionOff {
		t.Fatalf("collection mode %q, want off", b.CollectionMode)
	}
	if !revoked || len(e.evu.revoked) != 1 || e.evu.revoked[0] != "RT2" {
		t.Fatalf("revoked = %v (%v), want the refresh token revoked", e.evu.revoked, revoked)
	}
	if len(e.org.conns) != 0 {
		t.Fatal("connection still stored")
	}
	if b := e.org.bindings["svc_1|env_1"]; b == nil || b.ConnectionID != "" {
		t.Fatalf("binding = %+v, want kept and unlinked", b)
	}
}

func TestDeleteConnectionDeletesWhenRevocationFails(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	e.evu.revokeFails = true
	revoked, err := e.svc.DeleteConnection(context.Background(), "org_1", "usr_1", onlyConnectionID(t, e), nil)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if revoked || len(e.org.conns) != 0 {
		t.Fatalf("revoked = %v, conns = %d; want unconfirmed and deleted", revoked, len(e.org.conns))
	}
}

func TestRemoveProviderRevokesEveryConnection(t *testing.T) {
	e := newTestEnv(t)
	e.connectAndFinish(t, "example.com")
	routes := &countRouter{}
	if err := e.svc.RemoveProvider(context.Background(), "org_1", "usr_1", "anp_1", routes); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if routes.n != 1 {
		t.Fatalf("routes refreshed %d times, want once", routes.n)
	}
	if len(e.evu.revoked) != 1 {
		t.Fatalf("revoked = %v, want one", e.evu.revoked)
	}
	if len(e.org.providers) != 0 || len(e.org.conns) != 0 {
		t.Fatalf("providers = %d, conns = %d; want both gone", len(e.org.providers), len(e.org.conns))
	}
	if _, ok := e.org.bindings["svc_1|env_1"]; ok {
		t.Fatal("binding of a removed provider's connection kept")
	}
}
