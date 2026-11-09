package scheduler_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

// Database proxies created with the old allocation (500m limit, so a 100m reservation) count
// their kind's current reservation (PgBouncer 50m) without being recreated; other instances keep
// theirs.
func TestProxyReservationLoweredWithoutRecreate(t *testing.T) {
	s, st := reservationScheduler(t) // one worker, 1000m: 900m to give out
	ctx := context.Background()
	pg := &core.Service{ID: "svc_pg", ProjectID: "prj", Slug: "pg", Replicas: 3,
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17.11-alpine"}}
	if err := st.Org("org").CreateService(ctx, pg); err != nil {
		t.Fatal(err)
	}
	old := &core.Resources{CPUMilli: 500, MemoryMB: 256} // what 17109e5..v0.1.13 recorded
	for i := range 8 {
		if err := st.Org("org").CreateInstance(ctx, &core.Instance{ID: fmt.Sprint("proxy", i), ServiceID: "svc_pg", OrgID: "org",
			NodeID: "worker", State: core.InstanceHealthy, Member: databases.ProxyMember, Resources: old}); err != nil {
			t.Fatal(err)
		}
	}
	// 8 x 100m would leave 100m; 8 x 50m leaves 500m.
	_, release, err := s.ReservePlace(ctx, 1, core.Resources{CPUMilli: 1000, CPURequestMilli: 500}, nil, nil, false)
	if err != nil {
		t.Fatalf("old proxies still reserve their creation-time CPU: %v", err)
	}
	release("", nil)
	if _, _, err := s.ReservePlace(ctx, 1, core.Resources{CPUMilli: 1000, CPURequestMilli: 501}, nil, nil, false); !errors.Is(err, scheduler.ErrNoNode) {
		t.Fatalf("overbooked: %v", err)
	}
	// A member (not a proxy) keeps the reservation it was created with.
	if err := st.Org("org").CreateInstance(ctx, &core.Instance{ID: "member", ServiceID: "svc_pg", OrgID: "org", NodeID: "worker",
		State: core.InstanceHealthy, Member: 0, Resources: &core.Resources{CPUMilli: 1000, CPURequestMilli: 400}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ReservePlace(ctx, 1, core.Resources{CPUMilli: 1000, CPURequestMilli: 101}, nil, nil, false); !errors.Is(err, scheduler.ErrNoNode) {
		t.Fatalf("member reservation ignored: %v", err)
	}
}

type countStore struct {
	store.Store
	n *int
}

func (s countStore) Org(id string) store.OrgStore { return countOrg{s.Store.Org(id), s.n} }

type countOrg struct {
	store.OrgStore
	n *int
}

func (o countOrg) Service(ctx context.Context, id string) (*core.Service, error) {
	*o.n++
	return o.OrgStore.Service(ctx, id)
}

// Many proxies of one database read its service once per placement, not once per proxy.
func TestProxyReservationReadsServiceOnce(t *testing.T) {
	s, st := reservationScheduler(t)
	ctx := context.Background()
	pg := &core.Service{ID: "svc_pg", ProjectID: "prj", Slug: "pg", Replicas: 3,
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17.11-alpine"}}
	if err := st.Org("org").CreateService(ctx, pg); err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		if err := st.Org("org").CreateInstance(ctx, &core.Instance{ID: fmt.Sprint("proxy", i), ServiceID: "svc_pg", OrgID: "org",
			NodeID: "worker", State: core.InstanceHealthy, Member: databases.ProxyMember, Resources: &core.Resources{CPUMilli: 500, MemoryMB: 256}}); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	s.SetReservationStore(countStore{st, &n})
	_, release, err := s.ReservePlace(ctx, 1, core.Resources{CPUMilli: 1000, CPURequestMilli: 100}, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	release("", nil)
	if n != 1 {
		t.Fatalf("%d service reads", n)
	}
}
