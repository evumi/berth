package capacity

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/scheduler"
)

type diskUsage map[string][2]int

func (diskUsage) Connected(string) bool           { return true }
func (diskUsage) MemoryUsedMB(string) (int, bool) { return 0, false }
func (diskUsage) Isolation(string) (bool, string) { return true, "" }
func (d diskUsage) DiskMB(id string) (int, int, bool) {
	v, ok := d[id]
	return v[0], v[1], ok
}

func TestNodeResourcesCarryHeartbeatDisk(t *testing.T) {
	st := memstore.New()
	putNode(t, st, core.Node{ID: "a", Status: core.NodeOnline, Worker: true, MemoryMB: 4096, CPUMilli: 2000})
	putNode(t, st, core.Node{ID: "old", Status: core.NodeOnline, Worker: true, MemoryMB: 4096, CPUMilli: 2000})
	putNode(t, st, core.Node{ID: "gone", Status: core.NodeOffline, Worker: true, MemoryMB: 4096, CPUMilli: 2000})
	sched := scheduler.New(st.System(), diskUsage{"a": {76800, 135}, "gone": {1000, 500}})
	snap, err := Service{Store: st, Scheduler: sched}.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]Node{}
	for _, n := range snap.Nodes {
		by[n.ID] = n
	}
	if a := by["a"]; a.DiskTotalMB == nil || *a.DiskTotalMB != 76800 || *a.DiskFreeMB != 135 {
		t.Fatalf("a: %+v", a)
	}
	if by["old"].DiskTotalMB != nil || by["gone"].DiskTotalMB != nil {
		t.Fatal("an agent without disk figures, or an offline node, must report null")
	}
	b, _ := json.Marshal(by["old"])
	if !strings.Contains(string(b), `"disk_total_mb":null`) {
		t.Fatalf("json: %s", b)
	}
}
