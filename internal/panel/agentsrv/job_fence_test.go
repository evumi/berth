package agentsrv

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

func TestJobDispatchRefusesOfflineNode(t *testing.T) {
	for _, state := range []core.NodeOfflineState{core.NodeOfflineMoving, core.NodeOfflineDone, core.NodeOfflineFailed} {
		t.Run(string(state), func(t *testing.T) {
			r, _, streams := newExecRegistry(t, "n")
			st := memstore.New()
			r.st = st
			ctx := context.Background()
			if err := st.System().UpsertNode(ctx, &core.Node{ID: "n", Status: core.NodeOnline, OfflineState: state}); err != nil {
				t.Fatal(err)
			}
			_, err := r.Send(ctx, "n", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RunJob{RunJob: &agentpb.RunJob{RunId: "run_fenced"}}})
			if err == nil || !strings.Contains(err.Error(), "job start refused") {
				t.Fatalf("dispatch result: %v", err)
			}
			if len(streams["n"].msgs()) != 0 {
				t.Fatal("job delivered to an offline node")
			}
		})
	}
}

// Cordon stops new placement, not work the scheduler pins there: a predeploy beside a
// deployment pinned to a cordoned node must still be delivered.
func TestJobDispatchReachesCordonedNode(t *testing.T) {
	r, _, streams := newExecRegistry(t, "n")
	st := memstore.New()
	r.st = st
	ctx := context.Background()
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "n", Status: core.NodeOnline, OfflineState: core.NodeInService}); err != nil {
		t.Fatal(err)
	}
	if err := st.System().SetNodeScheduling(ctx, "n", store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	_, err := r.Send(wait, "n", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RunJob{RunJob: &agentpb.RunJob{RunId: "run_pinned"}}})
	if err != nil && strings.Contains(err.Error(), "job start refused") {
		t.Fatalf("cordoned node refused a pinned job: %v", err)
	}
	if len(streams["n"].msgs()) != 1 {
		t.Fatalf("job not delivered to the cordoned node: %d messages", len(streams["n"].msgs()))
	}
}
