package deploy

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// OnEvent finds its instance by id: events naming an unknown or no longer live instance do
// nothing, and arming a recovery drops the recoveries of instances that stopped being live.
func TestOnEventLooksUpLiveInstanceByID(t *testing.T) {
	e := newTestEnv(t, 1)
	ra, d, inst := liveOne(t, e, "svc_ev", nil)
	cancelled := false
	e.o.recoverMu.Lock()
	e.o.recoveries["ins_gone"] = &recovery{node: inst.NodeID, cancel: func() { cancelled = true }}
	e.o.recoveries[inst.ID] = &recovery{node: inst.NodeID}
	e.o.recoverMu.Unlock()

	e.o.OnEvent(inst.NodeID, &agentpb.ContainerEvent{InstanceId: "ins_unknown", ContainerId: inst.ContainerID, Action: "die", ExitCode: 1})
	if ev := e.events(d.ID); strings.Contains(ev, "exited with code") {
		t.Fatalf("unknown instance reached the timeline:\n%s", ev)
	}

	die(e, inst.NodeID, inst, 1)
	waitRecovers(t, e, ra, 1)
	if ev := e.events(d.ID); !strings.Contains(ev, "Instance "+inst.ID+" exited with code 1") {
		t.Fatalf("timeline:\n%s", ev)
	}
	e.o.recoverMu.Lock()
	_, gone := e.o.recoveries["ins_gone"]
	_, kept := e.o.recoveries[inst.ID]
	e.o.recoverMu.Unlock()
	if gone || !kept || !cancelled {
		t.Fatalf("stale recovery kept %v, own recovery kept %v, cancelled %v", gone, kept, cancelled)
	}

	stopped := inst
	stopped.State = core.InstanceStopped
	if err := e.st.Org(e.org).UpdateInstance(t.Context(), &stopped); err != nil {
		t.Fatal(err)
	}
	before := e.events(d.ID)
	die(e, inst.NodeID, inst, 2)
	if ev := e.events(d.ID); ev != before {
		t.Fatalf("a stopped instance's event reached the timeline:\n%s", ev)
	}
}
