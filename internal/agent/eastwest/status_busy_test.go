package eastwest

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

type slowPull struct {
	*fakeDocker
	pulling, release chan struct{}
}

func (d slowPull) PullImage(context.Context, string) error {
	close(d.pulling)
	<-d.release
	return nil
}

// The heartbeat reads DBIngressStatus: it must not wait for a reconcile, which can spend
// minutes pulling the proxy image, or the panel takes the node for offline.
func TestDBIngressStatusDoesNotWaitForAReconcile(t *testing.T) {
	d := slowPull{fakeDocker: newFakeDocker("berth-env_a"), pulling: make(chan struct{}), release: make(chan struct{})}
	ap := &fakeRouteApplier{}
	m := New(Config{Docker: d, Ingress: ap, Log: quiet(), HostAddrs: hosts})
	m.spawn = func(func()) {}
	ctx := context.Background()
	if _, err := m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "1", Listeners: []*agentpb.DBIngressListener{{
		Id: "in_1", Port: 25432, Kind: "postgres", Backends: []string{"192.0.2.2:6432"},
	}}}); err != nil {
		t.Fatal(err)
	}
	applied := make(chan error, 1)
	go func() {
		_, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{{
			EnvId: "env_a", Network: "berth-env_a",
			Services: []*agentpb.ProxiedService{{Alias: "db", Port: 5432, Backends: []string{"192.0.2.3:5432"}}},
		}}})
		applied <- err
	}()
	defer func() {
		close(d.release)
		if err := <-applied; err != nil {
			t.Error(err)
		}
	}()
	<-d.pulling
	got := make(chan *agentpb.DBIngressStatus, 1)
	go func() { got <- m.DBIngressStatus() }()
	select {
	case st := <-got:
		if st.GetVersion() != "1" || len(st.GetListeners()) != 1 {
			t.Fatalf("status = %+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DBIngressStatus waited for the image pull")
	}
}
