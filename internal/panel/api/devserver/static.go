//go:build devserver

package main

import (
	"context"
	"errors"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/api"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/edgecache"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/staticstore"
)

// The browser exercises the real upload, SQLite, local store, deployment
// transitions, SSE, rollback and search. Only the ingress is simulated.
func startStaticFixtures(deps *api.Deps, dir string, box *secrets.Box) (func(), error) {
	edge := fixtureEdge{}
	storage := staticstore.New(staticstore.Config{DataDir: dir}, deps.Store, box, nil)
	o, err := deploy.New(deploy.Config{DataDir: dir}, deploy.Deps{
		Store: deps.Store, Agents: edge, StaticIngress: edge, Router: edge, Secrets: box,
		StaticStore: storage, Placer: scheduler.New(deps.Store.System(), nil),
	})
	if err != nil {
		return nil, err
	}
	deps.Deploys, deps.Pauser, deps.Routes, deps.StaticStore = o, o, o, storage
	deps.EdgeCache = edgecache.New(edgecache.Config{Store: deps.Store, Routes: edge})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = o.Run(ctx) }()
	return func() { cancel(); <-done }, nil
}

type fixtureEdge struct{}

func (fixtureEdge) Connected(string) bool                               { return true }
func (fixtureEdge) Subscribe(string) (<-chan *agentpb.LogChunk, func()) { return nil, func() {} }
func (fixtureEdge) RefreshNode(context.Context, string) error           { return nil }
func (fixtureEdge) Converge(context.Context) error                      { return nil }
func (fixtureEdge) RefreshRoutes(context.Context) error                 { return nil }
func (fixtureEdge) SupportsStaticEdge(string) bool                      { return true }
func (fixtureEdge) IngressNodes(context.Context) ([]core.Node, error) {
	return []core.Node{{ID: "nod_dev_edge", Name: "dev-edge", Ingress: true, Status: core.NodeOnline}}, nil
}
func (fixtureEdge) Send(ctx context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	switch cmd.Cmd.(type) {
	case *agentpb.PanelMessage_StageStaticBundle:
		// Leave enough time for a browser to connect to the event stream.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	case *agentpb.PanelMessage_PruneStaticBundles:
	default:
		return nil, errors.New("static fixture only supports staging and pruning")
	}
	return &agentpb.CommandResult{RequestId: cmd.RequestId, Ok: true}, nil
}
