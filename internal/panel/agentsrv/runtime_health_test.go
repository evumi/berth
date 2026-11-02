package agentsrv

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func TestRuntimeHealthRecoveryRefusesLegacyAgent(t *testing.T) {
	r, conns, streams := newExecRegistry(t, "n")
	conns["n"].caps.ContainerRecovery = true
	_, err := r.Send(context.Background(), "n", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RecoverContainer{RecoverContainer: &agentpb.RecoverContainer{
		InstanceId: "instance", ContainerId: "container", Health: &agentpb.CheckHealth{Path: "/ready"},
	}}})
	if !errors.Is(err, ErrRecoveryUnsupported) || len(streams["n"].msgs()) != 0 {
		t.Fatalf("health recovery reached old agent: %v", err)
	}
}
