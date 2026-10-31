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
		{"137 alone is SIGKILL, not proof of OOM", &agentpb.ContainerEvent{InstanceId: "i", Action: "die", ExitCode: 137}, limit, []string{"code 137", "SIGKILL", "does not by itself mean"}, []string{"hit its", "was killed (out of memory)"}},
		{"ordinary exit", &agentpb.ContainerEvent{InstanceId: "i", Action: "die", ExitCode: 1}, limit, []string{"exited with code 1."}, []string{"memory"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := exitMessage(tt.ev, tt.res)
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
