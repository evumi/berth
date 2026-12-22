package publictcp

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// A dropped agent stream is not a dead node: as for HTTP routes and east-west proxies
// (presence.Clock), its backends stay through the reconnect window. Withdrawing the last
// backend closes the listener and every client session on it.
func TestBackendsSurviveAControlStreamDrop(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "n_ing", Name: "ing", Status: core.NodeOnline, Ingress: true})
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "n_w1", Name: "w1", Status: core.NodeOnline, Worker: true})
	_ = st.System().CreateOrg(ctx, &core.Org{ID: "org_1", Slug: "acme"}, "usr_1", &core.OrgKey{})
	os := st.Org("org_1")
	env, err := os.CreateProject(ctx, &core.Project{ID: "prj_1", Slug: "app"})
	if err != nil {
		t.Fatal(err)
	}
	_ = os.CreateService(ctx, &core.Service{ID: "svc_1", ProjectID: "prj_1", Slug: "broker", Port: 1883})
	if err := os.SetServicePublicPorts(ctx, "svc_1", []core.ServicePublicPort{
		{ID: "pp_1", ContainerPort: 1883, Protocol: core.PublicPortTCP, HostPort: 21883, Mode: core.PublicPortForwarded, ListenerNodeID: "n_ing"},
	}); err != nil {
		t.Fatal(err)
	}
	_ = os.CreateInstance(ctx, &core.Instance{ID: "ins_1", ServiceID: "svc_1", EnvironmentID: env.ID, NodeID: "n_w1", BackendAddr: "192.0.2.10:41883", State: core.InstanceHealthy, Weight: 1})
	mgr := New(st, &fakeNodes{}, Config{})
	backends := func() []string {
		byNode, err := mgr.compute(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return byNode["n_ing"][0].GetBackends()
	}
	want := []string{"192.0.2.10:41883"}

	if err := st.System().SetNodeStatus(ctx, "n_w1", core.NodeOffline, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := backends(); !slices.Equal(got, want) {
		t.Fatalf("just disconnected: backends %v, want %v", got, want)
	}
	if err := st.System().SetNodeStatus(ctx, "n_w1", core.NodeOffline, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := backends(); len(got) != 0 {
		t.Fatalf("long gone: backends %v, want none", got)
	}
}
