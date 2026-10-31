package eastwest

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

func TestOfflineBackendRemovedButDrainingStillServes(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org1")
	if err := os.CreateEnvironment(ctx, &core.Environment{ID: "env", ProjectID: "prj", Kind: core.EnvProduction, DNSCode: "abc234"}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []core.Service{svc("svc_app", "org1", "prj", "app", 3000), svc("svc_db", "org1", "prj", "db", 5432)} {
		if err := os.CreateService(ctx, &s); err != nil {
			t.Fatal(err)
		}
	}
	for _, i := range []core.Instance{inst("app", "org1", "svc_app", "env", "a", "100.64.0.1:3000", core.InstanceHealthy, 100), inst("db", "org1", "svc_db", "env", "b", "100.64.0.2:5432", core.InstanceHealthy, 100)} {
		if err := os.CreateInstance(ctx, &i); err != nil {
			t.Fatal(err)
		}
	}
	m := New(st, nil, nodes{"a", "b"}, Config{Log: quiet()})
	count := func(sets map[string][]*agentpb.EnvProxy) int {
		n := 0
		for _, e := range sets["a"] {
			for _, s := range e.Services {
				if s.Alias == "db" {
					n += len(s.Backends)
				}
			}
		}
		return n
	}
	for _, tt := range []struct {
		name   string
		status core.NodeStatus
		state  core.NodeOfflineState
		want   int
	}{
		{"online", core.NodeOnline, core.NodeInService, 1},
		{"moving", core.NodeOnline, core.NodeOfflineMoving, 1},
		{"failed", core.NodeOnline, core.NodeOfflineFailed, 1},
		{"offline", core.NodeOffline, core.NodeInService, 0},
		{"done", core.NodeOnline, core.NodeOfflineDone, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := st.System().UpsertNode(ctx, &core.Node{ID: "b", Status: tt.status}); err != nil {
				t.Fatal(err)
			}
			if err := st.System().SetNodeOffline(ctx, "b", tt.state, "", nil); err != nil {
				t.Fatal(err)
			}
			sets, err := m.Build(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got := count(sets); got != tt.want {
				t.Fatalf("backends=%d want=%d", got, tt.want)
			}
		})
	}
}
