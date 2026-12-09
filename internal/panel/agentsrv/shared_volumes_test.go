package agentsrv

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// An agent that predates shared volumes would mount another service's volume without checking
// that the panel shared it with this service: it never gets such a start ("upgrade this node
// agent"); a capable one does, and a run without a shared mount goes to either.
func TestSharedVolumeSendRequiresCapableAgent(t *testing.T) {
	run := func(from string) *agentpb.PanelMessage {
		return &agentpb.PanelMessage{RequestId: "x", Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{
			Volumes: []*agentpb.VolumeMount{{Name: "berth-org_a-svc_web-env_prod-uploads", MountPath: "/srv/uploads", FromService: from}},
		}}}
	}
	for _, tc := range []struct {
		capable bool
		from    string
		refused bool
	}{
		{false, "svc_web", true},
		{true, "svc_web", false},
		{false, "", false},
	} {
		r, conns, streams := newExecRegistry(t, "n")
		conns["n"].caps.SharedVolumes = tc.capable
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		done := make(chan error, 1)
		go func() {
			_, err := r.Send(ctx, "n", run(tc.from))
			done <- err
		}()
		if !tc.refused {
			waitFor(t, "run send", func() bool { return len(streams["n"].msgs()) == 1 })
			r.mu.Lock()
			ch := r.pending["x"]
			r.mu.Unlock()
			ch <- &agentpb.CommandResult{RequestId: "x", Ok: true}
		}
		err := <-done
		cancel()
		if tc.refused {
			if !errors.Is(err, ErrSharedVolumesUnsupported) || err.Error() != "shared volume refused: upgrade this node agent to mount a volume another service shares" {
				t.Fatalf("older agent: %v", err)
			}
			if len(streams["n"].msgs()) != 0 {
				t.Fatal("shared volume delivered to an older agent")
			}
		} else if err != nil {
			t.Fatalf("capable %v, from %q: %v", tc.capable, tc.from, err)
		}
	}
}
