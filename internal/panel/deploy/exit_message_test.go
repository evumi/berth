package deploy

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestExitMessageSeparatesOOMFromSIGKILL(t *testing.T) {
	limit := &core.Resources{MemoryMB: 512}
	for _, tt := range []struct {
		name      string
		ev        *agentpb.ContainerEvent
		res       *core.Resources
		want, not []string
	}{
		{"oom event names the container limit", &agentpb.ContainerEvent{InstanceId: "i", Action: "oom"}, limit, []string{"container memory limit (512 MB)", "out of memory"}, []string{"node"}},
		{"oom without a snapshot", &agentpb.ContainerEvent{InstanceId: "i", Action: "oom"}, nil, []string{"container memory limit", "out of memory"}, []string{"MB)"}},
		{"137 with a memory limit is usually OOM (gVisor sends no oom event)", &agentpb.ContainerEvent{InstanceId: "i", Action: "die", ExitCode: 137}, limit, []string{"code 137", "usually out of memory", "512 MB"}, []string{"hit its"}},
		{"137 without a limit is only SIGKILL", &agentpb.ContainerEvent{InstanceId: "i", Action: "die", ExitCode: 137}, nil, []string{"code 137", "SIGKILL", "does not by itself mean"}, []string{"hit its", "was killed (out of memory)"}},
		{"ordinary exit", &agentpb.ContainerEvent{InstanceId: "i", Action: "die", ExitCode: 1}, limit, []string{"exited with code 1."}, []string{"memory"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := exitMessage(tt.ev, tt.res, core.InstanceHealthy)
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Fatalf("%q lacks %q", got, w)
				}
			}
			for _, n := range tt.not {
				if strings.Contains(got, n) {
					t.Fatalf("%q contains %q", got, n)
				}
			}
		})
	}
}

// An instance Berth is draining or starting that ignores SIGTERM exits with 137 after the stop
// grace: that is not reported as a memory problem.
func TestExitMessageOfAnInstanceBerthStops(t *testing.T) {
	limit := &core.Resources{MemoryMB: 512}
	ev := &agentpb.ContainerEvent{InstanceId: "i", Action: "die", ExitCode: 137}
	for _, st := range []core.InstanceState{core.InstanceDraining, core.InstanceStarting} {
		got := exitMessage(ev, limit, st)
		if strings.Contains(got, "out of memory") && !strings.Contains(got, "does not by itself") || strings.Contains(got, "512 MB") {
			t.Fatalf("%s: %q", st, got)
		}
	}
	if got := exitMessage(ev, limit, core.InstanceHealthy); !strings.Contains(got, "usually out of memory") {
		t.Fatal(got)
	}
}
