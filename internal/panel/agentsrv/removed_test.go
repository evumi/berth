package agentsrv

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

// racyStore runs before() right before a node write, like a RemoveNode that lands while an
// authenticated Renew or Connect is in flight.
type racyStore struct {
	*memstore.Store
	sys *racySys
}

func (r racyStore) System() store.SystemStore { return r.sys }

type racySys struct {
	store.SystemStore
	mu     sync.Mutex
	before func()
}

func (r *racySys) hook() {
	r.mu.Lock()
	f := r.before
	r.before = nil
	r.mu.Unlock()
	if f != nil {
		f()
	}
}

func (r *racySys) UpsertNode(ctx context.Context, n *core.Node) error {
	r.hook()
	return r.SystemStore.UpsertNode(ctx, n)
}

func (r *racySys) UpdateNodeIfSerial(ctx context.Context, n *core.Node, serial string) error {
	r.hook()
	return r.SystemStore.UpdateNodeIfSerial(ctx, n, serial)
}

func TestRemovedNodeNotResurrected(t *testing.T) {
	for _, call := range []string{"renew", "connect"} {
		t.Run(call, func(t *testing.T) {
			mem := memstore.New()
			rs := racyStore{Store: mem, sys: &racySys{SystemStore: mem.System()}}
			cfg := Config{DataDir: t.TempDir(), PanelURL: "https://panel.example.com"}
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			cfg.AdvertiseAddr = lis.Addr().String()
			srv, err := NewServer(cfg, rs)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { _ = srv.Serve(ctx, lis); close(done) }()
			t.Cleanup(func() { cancel(); <-done })
			h := &harness{t: t, srv: srv, st: mem, addr: lis.Addr().String()}

			token, _, _, _ := srv.CreateJoinToken(ctx, false, "u")
			e, err := h.enroll(token)
			if err != nil {
				t.Fatal(err)
			}
			// The node is removed (row deleted) after the call authenticated, before it writes.
			rs.sys.mu.Lock()
			rs.sys.before = func() { _ = mem.System().DeleteNode(context.Background(), e.id) }
			rs.sys.mu.Unlock()
			switch call {
			case "renew":
				_, der := csr(t)
				if _, err := agentpb.NewAgentServiceClient(h.dial(h.mtls(e.cert))).Renew(ctx, &agentpb.RenewRequest{CsrDer: der}); err == nil {
					t.Fatal("renewal of a removed node succeeded")
				}
			case "connect":
				a, err := h.connect(e, nil)
				if err == nil {
					err = a.await()
				}
				if err == nil {
					t.Fatal("removed node connected")
				}
			}
			if _, err := mem.System().Node(ctx, e.id); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("removed node came back: %v", err)
			}
		})
	}
}
