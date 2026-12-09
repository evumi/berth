package agentsrv

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

type diagFakeStream struct {
	agentpb.AgentService_ConnectServer
	onSend func(*agentpb.PanelMessage)
}

func (s *diagFakeStream) Send(m *agentpb.PanelMessage) error {
	if s.onSend != nil {
		s.onSend(m)
	}
	return nil
}

func TestDiagnoseInstanceUnsupportedFastFailAndFallback(t *testing.T) {
	st := memstore.New()
	reg := newRegistry(st, slog.New(slog.DiscardHandler), time.Second)

	// Pre-rc.1 agent (neither InstanceDiagnostics nor ServiceConfig) fails fast without sending.
	sent := false
	reg.register(&conn{
		nodeID: "node_old",
		caps:   Capabilities{},
		done:   make(chan struct{}),
		stream: &diagFakeStream{onSend: func(*agentpb.PanelMessage) { sent = true }},
	})
	if _, err := reg.DiagnoseInstance(context.Background(), "node_old", "ins_1", "ctr1"); !errors.Is(err, core.ErrDiagnosticsUnsupported) {
		t.Fatalf("pre-rc.1 err = %v, want ErrDiagnosticsUnsupported", err)
	}
	if sent {
		t.Fatal("pre-rc.1 agent received DiagnoseInstance command instead of failing fast")
	}

	// rc.1-rc.8 agent (ServiceConfig=true, InstanceDiagnostics=false) still probes and maps
	// "not available on this node" to ErrDiagnosticsUnsupported.
	reg.register(&conn{
		nodeID: "node_rc",
		caps:   Capabilities{ServiceConfig: true},
		done:   make(chan struct{}),
		stream: &diagFakeStream{onSend: func(m *agentpb.PanelMessage) {
			go reg.deliverResult(&agentpb.CommandResult{
				RequestId: m.GetRequestId(),
				Ok:        false,
				Error:     "instance diagnostics are not available on this node",
			})
		}},
	})
	if _, err := reg.DiagnoseInstance(context.Background(), "node_rc", "ins_1", "ctr1"); !errors.Is(err, core.ErrDiagnosticsUnsupported) {
		t.Fatalf("rc agent err = %v, want ErrDiagnosticsUnsupported", err)
	}
}

func TestDiagnosticsFromProtoRunningAndCommandOmitted(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).Unix()
	running := diagnosticsFromProto("ins_1", &agentpb.DiagnoseInstanceResult{
		CollectedAtUnix: now,
		State:           "running",
		StartedAtUnix:   now,
		FinishedAtUnix:  now - 60, // stale previous exit from an older agent
		ExitCode:        137,
		OomKilled:       true,
		CommandOmitted:  true,
	})
	if running.FinishedAt != nil || running.ExitCode != nil || running.ExitMessage != "" {
		t.Fatalf("running container kept stale exit fields: finished=%v exit=%v msg=%q", running.FinishedAt, running.ExitCode, running.ExitMessage)
	}
	if !running.CommandOmitted {
		t.Fatal("CommandOmitted not plumbed into core.InstanceDiagnostics")
	}

	exited := diagnosticsFromProto("ins_1", &agentpb.DiagnoseInstanceResult{
		CollectedAtUnix:  now,
		State:            "exited",
		StartedAtUnix:    now - 10,
		FinishedAtUnix:   now - 5,
		ExitCode:         137,
		OomKilled:        true,
		MemoryLimitBytes: 512 << 20,
	})
	if exited.FinishedAt == nil || exited.ExitCode == nil || *exited.ExitCode != 137 || exited.ExitMessage == "" {
		t.Fatalf("exited container missing exit fields: %+v", exited)
	}
}
