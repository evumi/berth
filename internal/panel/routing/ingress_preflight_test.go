package routing

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

func TestIngressPreflightRequiresRemotePanelBackend(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		opts    Options
		control bool
		invalid bool
	}{
		{"remote loopback", Options{PanelBackend: "http://127.0.0.1:7000"}, false, true},
		{"remote IPv6 loopback", Options{PanelBackend: "http://[::1]:7000"}, false, true},
		{"control loopback", Options{PanelBackend: "http://127.0.0.1:7000"}, true, false},
		{"explicit mesh", Options{PanelBackend: "http://127.0.0.1:7000", RemotePanelBackend: "http://100.64.0.1:7000"}, false, false},
		{"discovered mesh", Options{PanelBackend: "http://127.0.0.1:7000", RemotePanelPort: 7000}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := memstore.New()
			if err := st.System().UpsertNode(ctx, &core.Node{ID: "control", BackendIP: "100.64.0.1"}); err != nil {
				t.Fatal(err)
			}
			r := &Refresher{store: st, opts: tc.opts, isControl: func(n core.Node) bool { return n.ID == "control" || tc.control }}
			err := r.CheckIngressBackend(ctx, core.Node{ID: "worker"})
			if errors.Is(err, core.ErrInvalid) != tc.invalid {
				t.Fatalf("preflight: %v", err)
			}
		})
	}
}
