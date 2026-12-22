package deploy

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (e *tenv) editNode(id string, f func(*core.Node)) {
	e.t.Helper()
	n, err := e.st.System().Node(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	f(n)
	if err := e.st.System().UpsertNode(context.Background(), n); err != nil {
		e.t.Fatal(err)
	}
	if err := e.st.System().SetNodeScheduling(context.Background(), id, store.NodeScheduling{Worker: n.Worker, Builder: n.Builder, Cordoned: n.Cordoned}); err != nil {
		e.t.Fatal(err)
	}
}

// An elastic machine is deleted at the end of its lifetime, and a cordoned node is being emptied.
// Both are the emptiest around, which must not make them the choice for new data.
func TestNewDataAvoidsTemporaryAndCordonedNodes(t *testing.T) {
	temporary := func(n *core.Node) { n.Ephemeral, n.MemoryMB = true, 64000 }
	cordoned := func(n *core.Node) { n.Cordoned, n.MemoryMB = true, 64000 }

	for _, tt := range []struct {
		members int
		want    []string
	}{{1, []string{"node1"}}, {2, []string{"node1", "node4"}}} {
		e := newTestEnv(t, 4)
		e.editNode("node2", temporary)
		e.editNode("node3", cordoned)
		if tt.members == 1 {
			e.editNode("node4", func(n *core.Node) { n.MemoryMB = 1000 })
		}
		pgCluster(e, "svc_pg", tt.members)
		e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
		var got []string
		for _, m := range e.members("svc_pg") {
			got = append(got, m.NodeID)
		}
		slices.Sort(got)
		if !slices.Equal(got, tt.want) {
			t.Errorf("%d members on %v, want %v", tt.members, got, tt.want)
		}
	}

	t.Run("a node taken offline", func(t *testing.T) {
		e := newTestEnv(t, 3)
		s := e.service("svc_data", statefulVol)
		e.editNode("node1", func(n *core.Node) { n.MemoryMB = 32000 })
		e.wait(e.queue(s.ID, nil).ID, core.DeployLive)
		e.settle()
		e.editNode("node2", temporary)
		e.editNode("node3", func(n *core.Node) { n.Ingress = true })
		e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return nil }))
		if err := e.o.TakeNodeOffline(context.Background(), "node1"); err != nil {
			t.Fatal(err)
		}
		if r := waitOffline(t, e.o, "node1"); r.State != core.NodeOfflineDone {
			t.Fatalf("report %+v", r)
		}
		if pin, _ := e.st.Org(e.org).VolumeNode(context.Background(), s.ID, e.env); pin != "node3" {
			t.Fatalf("the volume moved to %q, want node3", pin)
		}
	})

	t.Run("a destination chosen by hand", func(t *testing.T) {
		e := newTestEnv(t, 2)
		e.editNode("node2", temporary)
		data, plain := e.service("svc_data", statefulVol), e.service("svc_web", nil)
		e.service("svc_port", nil)
		directPort, err := e.st.Org(e.org).Service(context.Background(), "svc_port")
		if err != nil {
			t.Fatal(err)
		}
		ports := []core.ServicePublicPort{{
			ID: "pp_tcp", ServiceID: directPort.ID, Protocol: core.PublicPortTCP,
			Mode: core.PublicPortDirect, ContainerPort: 25565, RequestedPort: 25565, HostPort: 25565,
		}}
		if err := e.st.Org(e.org).SetServicePublicPorts(context.Background(), directPort.ID, ports); err != nil {
			t.Fatal(err)
		}
		if err := e.o.migrationTargetReady(context.Background(), data, e.env, "node2"); !errors.Is(err, core.ErrConflict) {
			t.Errorf("data to a temporary machine: %v", err)
		}
		if err := e.o.migrationTargetReady(context.Background(), directPort, e.env, "node2"); !errors.Is(err, core.ErrConflict) {
			t.Errorf("direct public ports to a temporary machine: %v", err)
		}
		n2, err := e.st.System().Node(context.Background(), "node2")
		if err != nil {
			t.Fatal(err)
		}
		if ok, _, err := e.o.publicPortNodeCanHost(context.Background(), *n2, directPort.ID, ports); err != nil || ok {
			t.Errorf("publicPortNodeCanHost allowed ephemeral node: ok=%v err=%v", ok, err)
		}
		if err := e.o.migrationTargetReady(context.Background(), plain, e.env, "node2"); err != nil {
			t.Errorf("a service without data or direct public ports: %v", err)
		}
	})
}
