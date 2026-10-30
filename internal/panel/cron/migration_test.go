package cron

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/store"
)

func TestMigrationColdStartKeepsHTTPRunQueued(t *testing.T) {
	w := newWorld(t)
	srv, err := agentsrv.NewServer(agentsrv.Config{DataDir: t.TempDir(), ReconnectGrace: time.Millisecond}, w.st)
	must(t, err)
	// Match production: the outer injection wrapper exposes only Send/Subscribe.
	w.m.Agents = struct{ Agents }{AgentsWrapper{Inner: srv.Registry()}}
	w.m.Connected = srv.Registry().Connected
	j := w.job(t, "migration-probe", "*/5 * * * *", Target{Kind: "http", Path: "/recover"})
	_, err = w.m.RunNow(context.Background(), w.org, w.project, j.ID, "", "usr_a")
	must(t, err)
	for range 3 {
		w.m.Dispatch(context.Background())
		w.m.wg.Wait()
	}
	r := w.runs(t, j.ID)[0]
	if r.Status != store.RunQueued || !r.StartedAt.IsZero() || r.NodeID != "" {
		t.Fatalf("no agent ever connected; run must remain unstarted: %+v", r)
	}
	// A new manager models another restart while the agents remain disconnected.
	w.m = &Manager{Store: w.st, Agents: w.m.Agents, Connected: srv.Registry().Connected, Box: fakeBox{}}
	w.m.Dispatch(context.Background())
	w.m.wg.Wait()
	if r := w.runs(t, j.ID)[0]; r.Status != store.RunQueued {
		t.Fatalf("restart lost queued run: %+v", r)
	}
}

type migrationAgents struct {
	*fakeAgents
	online       map[string]bool
	nodes        []string
	lostResponse bool
}

func (a *migrationAgents) Connected(node string) bool { return a.online[node] }

func (a *migrationAgents) Send(ctx context.Context, node string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if cmd.GetInvokeHttp() != nil {
		a.nodes = append(a.nodes, node)
		if !a.online[node] {
			return nil, errors.New("offline")
		}
		if a.lostResponse {
			return nil, errors.New("response lost after dispatch")
		}
	}
	return a.fakeAgents.Send(ctx, node, cmd)
}

func TestMigrationHTTPReconnectAndCancellation(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(map[bool]string{false: "reconnect", true: "cancel while offline"}[cancel], func(t *testing.T) {
			w := newWorld(t)
			a := &migrationAgents{fakeAgents: w.agents, online: map[string]bool{}}
			w.m.Agents = AgentsWrapper{Inner: a}
			j := w.job(t, "probe", "*/5 * * * *", Target{Kind: "http", Path: "/recover"})
			_, err := w.m.RunNow(context.Background(), w.org, w.project, j.ID, "", "usr_a")
			must(t, err)
			w.m.Dispatch(context.Background())
			w.m.wg.Wait()
			r := w.runs(t, j.ID)[0]
			if r.Status != store.RunQueued || len(a.nodes) != 0 {
				t.Fatalf("dispatched offline: %+v nodes=%v", r, a.nodes)
			}
			if cancel {
				_, err = w.m.CancelRun(context.Background(), w.org, w.project, r.ID)
				must(t, err)
			}
			a.online["nod_1"] = true
			for range 2 {
				w.m.Dispatch(context.Background())
				w.m.wg.Wait()
			}
			r = w.runs(t, j.ID)[0]
			want, sends := store.RunSucceeded, 1
			if cancel {
				want, sends = store.RunCancelled, 0
			}
			if r.Status != want || len(a.nodes) != sends {
				t.Fatalf("result=%s sends=%v", r.Status, a.nodes)
			}
		})
	}
}

func TestMigrationHTTPUsesConnectedReplica(t *testing.T) {
	w := newWorld(t)
	a := &migrationAgents{fakeAgents: w.agents, online: map[string]bool{"nod_2": true}}
	w.m.Agents = a
	must(t, w.os.CreateInstance(context.Background(), &core.Instance{ID: "ins_2", DeploymentID: "dep_1", ServiceID: w.svc.ID, EnvironmentID: w.prod, NodeID: "nod_2", State: core.InstanceHealthy, BackendAddr: "127.0.0.1:30002", Weight: 100}))
	j := w.job(t, "probe", "*/5 * * * *", Target{Kind: "http", Path: "/recover"})
	_, err := w.m.RunNow(context.Background(), w.org, w.project, j.ID, "", "usr_a")
	must(t, err)
	w.m.Dispatch(context.Background())
	w.m.wg.Wait()
	r := w.runs(t, j.ID)[0]
	if r.Status != store.RunSucceeded || len(a.nodes) != 1 || a.nodes[0] != "nod_2" {
		t.Fatalf("result=%s nodes=%v", r.Status, a.nodes)
	}
}

func TestMigrationHTTPUncertainResponseIsNotRetried(t *testing.T) {
	w := newWorld(t)
	a := &migrationAgents{fakeAgents: w.agents, online: map[string]bool{"nod_1": true}, lostResponse: true}
	w.m.Agents = a
	j := w.job(t, "probe", "*/5 * * * *", Target{Kind: "http", Path: "/recover"})
	_, err := w.m.RunNow(context.Background(), w.org, w.project, j.ID, "", "usr_a")
	must(t, err)
	for range 2 {
		w.m.Dispatch(context.Background())
		w.m.wg.Wait()
	}
	if r := w.runs(t, j.ID)[0]; r.Status != store.RunResultUnknown || len(a.nodes) != 1 {
		t.Fatalf("uncertain request retried: result=%s nodes=%v", r.Status, a.nodes)
	}
}
