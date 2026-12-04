package agentsrv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

type sbxConnStream struct {
	grpc.ServerStream
	mu   sync.Mutex
	sent []*agentpb.PanelMessage
	err  error
}

func (f *sbxConnStream) Send(m *agentpb.PanelMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, m)
	return nil
}

func (f *sbxConnStream) Recv() (*agentpb.AgentMessage, error) { return nil, io.EOF }

func (f *sbxConnStream) msgs() []*agentpb.PanelMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*agentpb.PanelMessage(nil), f.sent...)
}

func (f *sbxConnStream) waitMsgs(t *testing.T, n int) []*agentpb.PanelMessage {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ms := f.msgs()
		if len(ms) >= n {
			return ms
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d messages; got %d", n, len(f.msgs()))
	return nil
}

func newSandboxTestRegistry(t *testing.T, nodes map[string]Capabilities) (*Registry, map[string]*conn, map[string]*sbxConnStream) {
	t.Helper()
	r := newRegistry(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), 0)
	conns := map[string]*conn{}
	streams := map[string]*sbxConnStream{}
	for id, caps := range nodes {
		fs := &sbxConnStream{}
		c := &conn{
			nodeID: id,
			stream: fs,
			done:   make(chan struct{}),
			cancel: func() {},
			caps:   caps,
		}
		r.register(c)
		conns[id], streams[id] = c, fs
	}
	return r, conns, streams
}

func drainSandboxExec(t *testing.T, s core.SandboxExecStream) ([]core.SandboxExecEvent, *core.SandboxExecEnd) {
	t.Helper()
	var chunks []core.SandboxExecEvent
	var end *core.SandboxExecEnd
	timeout := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				return chunks, end
			}
			if ev.End != nil {
				end = ev.End
			} else {
				chunks = append(chunks, ev)
			}
		case <-timeout:
			t.Fatal("sandbox exec stream did not end")
		}
	}
}

func TestSandboxCapabilitiesAndHeartbeatRefresh(t *testing.T) {
	r, conns, _ := newSandboxTestRegistry(t, map[string]Capabilities{
		"node_sbx": {Sandboxes: true, SandboxEgressIsolation: true},
		"node_old": {Sandboxes: false, SandboxEgressIsolation: true},
	})

	if !r.Sandboxes("node_sbx") || !r.SandboxEgressIsolation("node_sbx") {
		t.Fatal("expected node_sbx to report Sandboxes and SandboxEgressIsolation")
	}
	if r.Sandboxes("node_old") || r.SandboxEgressIsolation("node_old") {
		t.Fatal("node without Sandboxes must not report sandbox capabilities")
	}
	if r.Sandboxes("node_missing") || r.SandboxEgressIsolation("node_missing") {
		t.Fatal("disconnected node must not report sandbox capabilities")
	}

	// Heartbeat refreshes SandboxEgressIsolation when Sandboxes is true.
	r.recordHeartbeat(conns["node_sbx"], &agentpb.Heartbeat{SandboxEgressIsolation: false})
	if r.SandboxEgressIsolation("node_sbx") {
		t.Fatal("expected heartbeat to clear SandboxEgressIsolation")
	}
	r.recordHeartbeat(conns["node_sbx"], &agentpb.Heartbeat{SandboxEgressIsolation: true})
	if !r.SandboxEgressIsolation("node_sbx") {
		t.Fatal("expected heartbeat to re-enable SandboxEgressIsolation")
	}
	// Heartbeat on node_old must not flip Sandboxes or SandboxEgressIsolation.
	r.recordHeartbeat(conns["node_old"], &agentpb.Heartbeat{SandboxEgressIsolation: true})
	if r.Sandboxes("node_old") || r.SandboxEgressIsolation("node_old") {
		t.Fatal("old node must remain unsupported after heartbeat")
	}

	// Heartbeat SandboxStats are stored per node and cleared when empty.
	r.recordHeartbeat(conns["node_sbx"], &agentpb.Heartbeat{
		AtUnix:                 1700000000,
		SandboxEgressIsolation: true,
		SandboxStats: []*agentpb.SandboxStats{
			{SandboxId: "sbx_1", CpuMilli: 25, MemoryMb: 64, NetRxBytes: 100, NetTxBytes: 200},
		},
	})
	u, ok := r.SandboxUsage("node_sbx", "sbx_1")
	if !ok || u.CPUMilli != 25 || u.MemoryMB != 64 || u.NetRxBytes != 100 || u.NetTxBytes != 200 {
		t.Fatalf("SandboxUsage = (%+v, %v)", u, ok)
	}
	if _, ok := r.SandboxUsage("node_old", "sbx_1"); ok {
		t.Fatal("sandbox stats leaked across nodes")
	}
	r.recordHeartbeat(conns["node_sbx"], &agentpb.Heartbeat{SandboxEgressIsolation: true})
	if _, ok := r.SandboxUsage("node_sbx", "sbx_1"); ok {
		t.Fatal("empty heartbeat must clear stale sandbox stats")
	}
}

func TestSandboxSendCapabilityChecks(t *testing.T) {
	ctx := context.Background()
	r, _, streams := newSandboxTestRegistry(t, map[string]Capabilities{
		"node_old":      {Sandboxes: false, SandboxEgressIsolation: false},
		"node_iso_only": {Sandboxes: true, SandboxEgressIsolation: false},
		"node_full":     {Sandboxes: true, SandboxEgressIsolation: true},
	})

	cmds := []struct {
		name string
		msg  *agentpb.PanelMessage
	}{
		{"create", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_CreateSandbox{CreateSandbox: &agentpb.CreateSandbox{SandboxId: "sbx_1", NetworkMode: "isolated"}}}},
		{"destroy", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DestroySandbox{DestroySandbox: &agentpb.DestroySandbox{SandboxId: "sbx_1"}}}},
		{"file_op", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_SandboxFileOp{SandboxFileOp: &agentpb.SandboxFileOp{SandboxId: "sbx_1", Op: "read"}}}},
		{"expose_port", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_SandboxExposePort{SandboxExposePort: &agentpb.SandboxExposePort{SandboxId: "sbx_1", Op: "expose", ContainerPort: 3000}}}},
		{"snapshot", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_SandboxSnapshotOp{SandboxSnapshotOp: &agentpb.SandboxSnapshotOp{SandboxId: "sbx_1"}}}},
		{"pool_sync", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_SandboxPoolSync{SandboxPoolSync: &agentpb.SandboxPoolSync{}}}},
	}
	for _, tc := range cmds {
		t.Run("old_"+tc.name, func(t *testing.T) {
			if _, err := r.Send(ctx, "node_old", tc.msg); !errors.Is(err, ErrSandboxesUnsupported) {
				t.Fatalf("got err %v, want ErrSandboxesUnsupported", err)
			}
		})
	}

	for _, mode := range []string{"internet", "allowlist"} {
		t.Run("egress_"+mode, func(t *testing.T) {
			msg := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_CreateSandbox{
				CreateSandbox: &agentpb.CreateSandbox{SandboxId: "sbx_1", NetworkMode: mode},
			}}
			if _, err := r.Send(ctx, "node_iso_only", msg); !errors.Is(err, ErrSandboxEgressUnsupported) {
				t.Fatalf("mode %s: got err %v, want ErrSandboxEgressUnsupported", mode, err)
			}
		})
	}

	// Positive cases: isolated allowed on node_iso_only; internet allowed on node_full.
	t.Run("isolated_allowed_without_egress", func(t *testing.T) {
		go func() {
			ms := streams["node_iso_only"].waitMsgs(t, 1)
			r.deliverResult(&agentpb.CommandResult{RequestId: ms[0].GetRequestId(), Ok: true})
		}()
		res, err := r.Send(ctx, "node_iso_only", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_CreateSandbox{
			CreateSandbox: &agentpb.CreateSandbox{SandboxId: "sbx_iso", NetworkMode: "isolated"},
		}})
		if err != nil || !res.GetOk() {
			t.Fatalf("isolated create = (%v, %v)", res, err)
		}
	})
	t.Run("internet_allowed_with_egress", func(t *testing.T) {
		go func() {
			ms := streams["node_full"].waitMsgs(t, 1)
			r.deliverResult(&agentpb.CommandResult{RequestId: ms[0].GetRequestId(), Ok: true})
		}()
		res, err := r.Send(ctx, "node_full", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_CreateSandbox{
			CreateSandbox: &agentpb.CreateSandbox{SandboxId: "sbx_net", NetworkMode: "internet"},
		}})
		if err != nil || !res.GetOk() {
			t.Fatalf("internet create = (%v, %v)", res, err)
		}
	})
}

func TestOpenSandboxExecRejections(t *testing.T) {
	ctx := context.Background()
	r, _, _ := newSandboxTestRegistry(t, map[string]Capabilities{
		"node_old": {Sandboxes: false},
	})
	if _, err := r.OpenSandboxExec(ctx, "node_missing", &agentpb.SandboxExecStart{SandboxId: "sbx_1"}); !errors.Is(err, ErrNodeOffline) {
		t.Fatalf("offline err = %v, want ErrNodeOffline", err)
	}
	if _, err := r.OpenSandboxExec(ctx, "node_old", &agentpb.SandboxExecStart{SandboxId: "sbx_1"}); !errors.Is(err, ErrSandboxesUnsupported) {
		t.Fatalf("old err = %v, want ErrSandboxesUnsupported", err)
	}
}

func TestSandboxExecStreamingDelivery(t *testing.T) {
	r, conns, streams := newSandboxTestRegistry(t, map[string]Capabilities{
		"node_a": {Sandboxes: true},
		"node_b": {Sandboxes: true},
	})
	srv := &Server{reg: r, log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	st, err := r.OpenSandboxExec(context.Background(), "node_a", &agentpb.SandboxExecStart{
		SandboxId: "sbx_1",
		OrgId:     "org_1",
		Argv:      []string{"echo", "hi"},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := st.(*SandboxExecStream)

	sent := streams["node_a"].msgs()
	if len(sent) != 1 || sent[0].GetRequestId() != s.ID() || sent[0].GetSandboxExecStart().GetSandboxId() != "sbx_1" {
		t.Fatalf("unexpected start message: %v", sent)
	}

	dispatch := func(nodeID string, o *agentpb.SandboxExecOutput) {
		srv.handle(context.Background(), conns[nodeID], &agentpb.AgentMessage{
			Msg: &agentpb.AgentMessage_SandboxExecOutput{SandboxExecOutput: o},
		}, Hooks{}, &meshSeen{})
	}

	// Forged output from another node must be dropped.
	dispatch("node_b", &agentpb.SandboxExecOutput{StreamId: s.ID(), Stream: "stdout", Data: []byte("forged"), Eof: true, ExitCode: 99})
	dispatch("node_a", &agentpb.SandboxExecOutput{StreamId: s.ID(), Stream: "stdout", Data: []byte("hello\n")})
	dispatch("node_a", &agentpb.SandboxExecOutput{StreamId: s.ID(), Stream: "stderr", Data: []byte("warn\n")})
	dispatch("node_a", &agentpb.SandboxExecOutput{StreamId: s.ID(), Stream: "stdout", Data: []byte("done\n"), Eof: true, ExitCode: 7, Truncated: true})

	chunks, end := drainSandboxExec(t, st)
	if len(chunks) != 3 {
		t.Fatalf("got %d chunks, want 3: %+v", len(chunks), chunks)
	}
	if chunks[0].Stream != "stdout" || string(chunks[0].Data) != "hello\n" ||
		chunks[1].Stream != "stderr" || string(chunks[1].Data) != "warn\n" ||
		chunks[2].Stream != "stdout" || string(chunks[2].Data) != "done\n" {
		t.Fatalf("unexpected chunks: %+v", chunks)
	}
	if end == nil || end.ExitCode != 7 || !end.Truncated {
		t.Fatalf("unexpected end: %+v", end)
	}
	if r.sandboxExecs.get(s.ID()) != nil {
		t.Fatal("stream still registered after EOF")
	}
	// Close after EOF should not emit SandboxExecCancel.
	st.Close()
	if n := len(streams["node_a"].msgs()); n != 1 {
		t.Fatalf("expected 1 sent message after Close on finished stream, got %d", n)
	}
}

func TestSandboxExecCancelAndDisconnect(t *testing.T) {
	r, conns, streams := newSandboxTestRegistry(t, map[string]Capabilities{
		"node_a": {Sandboxes: true},
	})

	st, err := r.OpenSandboxExec(context.Background(), "node_a", &agentpb.SandboxExecStart{SandboxId: "sbx_1"})
	if err != nil {
		t.Fatal(err)
	}
	id := st.(*SandboxExecStream).ID()
	st.Cancel()

	msgs := streams["node_a"].waitMsgs(t, 2)
	if msgs[1].GetSandboxExecCancel().GetStreamId() != id {
		t.Fatalf("expected SandboxExecCancel for %s, got %+v", id, msgs[1])
	}

	// Simulate node disconnect before agent answers EOF.
	close(conns["node_a"].done)
	_, end := drainSandboxExec(t, st)
	if end == nil || end.ErrorCode != "node_offline" || end.ExitCode != -1 {
		t.Fatalf("unexpected disconnect end: %+v", end)
	}
}

func TestSandboxExecOverflowDoesNotStall(t *testing.T) {
	r, _, streams := newSandboxTestRegistry(t, map[string]Capabilities{
		"node_a": {Sandboxes: true},
	})
	st, err := r.OpenSandboxExec(context.Background(), "node_a", &agentpb.SandboxExecStart{SandboxId: "sbx_1"})
	if err != nil {
		t.Fatal(err)
	}
	id := st.(*SandboxExecStream).ID()
	for range sandboxExecBuffer + 1 {
		r.deliverSandboxExec("node_a", &agentpb.SandboxExecOutput{StreamId: id, Stream: "stdout", Data: []byte("x")})
	}
	chunks, end := drainSandboxExec(t, st)
	if len(chunks) != sandboxExecBuffer {
		t.Fatalf("got %d chunks, want %d", len(chunks), sandboxExecBuffer)
	}
	if end == nil || end.ErrorCode != "output_overflow" || !end.Truncated {
		t.Fatalf("unexpected overflow end: %+v", end)
	}
	msgs := streams["node_a"].waitMsgs(t, 2)
	if msgs[1].GetSandboxExecCancel().GetStreamId() != id {
		t.Fatalf("expected SandboxExecCancel on overflow, got %+v", msgs[1])
	}
}

func TestSandboxExecCloseWaitsAndFinishes(t *testing.T) {
	old := sandboxExecCloseWait
	sandboxExecCloseWait = 40 * time.Millisecond
	defer func() { sandboxExecCloseWait = old }()

	r, _, streams := newSandboxTestRegistry(t, map[string]Capabilities{
		"node_a": {Sandboxes: true},
	})
	st, err := r.OpenSandboxExec(context.Background(), "node_a", &agentpb.SandboxExecStart{SandboxId: "sbx_1"})
	if err != nil {
		t.Fatal(err)
	}
	id := st.(*SandboxExecStream).ID()
	st.Close()
	st.Close() // idempotent

	msgs := streams["node_a"].waitMsgs(t, 2)
	if msgs[1].GetSandboxExecCancel().GetStreamId() != id {
		t.Fatalf("expected cancel on Close, got %+v", msgs[1])
	}
	_, end := drainSandboxExec(t, st)
	if end == nil || end.ErrorCode != "cancelled" {
		t.Fatalf("unexpected close end: %+v", end)
	}
}

func TestSandboxUnregisterClearsCapabilities(t *testing.T) {
	r, conns, _ := newSandboxTestRegistry(t, map[string]Capabilities{
		"node_a": {Sandboxes: true, SandboxEgressIsolation: true, Runsc: true},
	})
	if !r.Capabilities("node_a").Sandboxes || !r.Capabilities("node_a").SandboxEgressIsolation || !r.HasRunsc("node_a") {
		t.Fatalf("unexpected caps: %+v", r.Capabilities("node_a"))
	}
	r.unregister(conns["node_a"])
	if r.Capabilities("node_a").Sandboxes || r.HasRunsc("node_a") {
		t.Fatal("unregistered node retained Sandboxes/Runsc capability")
	}
}

func TestSandboxExecConcurrentCloseAndDelivery(t *testing.T) {
	old := sandboxExecCloseWait
	sandboxExecCloseWait = 30 * time.Millisecond
	defer func() { sandboxExecCloseWait = old }()

	r, _, _ := newSandboxTestRegistry(t, map[string]Capabilities{
		"node_a": {Sandboxes: true},
	})
	st, err := r.OpenSandboxExec(context.Background(), "node_a", &agentpb.SandboxExecStart{SandboxId: "sbx_race"})
	if err != nil {
		t.Fatal(err)
	}
	s := st.(*SandboxExecStream)
	id := s.ID()

	var wg sync.WaitGroup
	// Flood frames concurrently with multiple Close/Cancel calls without draining Events().
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 300 {
			r.deliverSandboxExec("node_a", &agentpb.SandboxExecOutput{
				StreamId: id,
				Stream:   "stdout",
				Data:     []byte("chunk"),
				Eof:      i == 299,
			})
		}
	}()
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st.Cancel()
			st.Close()
		}()
	}
	wg.Wait()
	s.cancelWG.Wait()

	if r.sandboxExecs.get(id) != nil {
		t.Fatal("stream leaked in sandboxExecs table after concurrent Close")
	}
	select {
	case <-s.done:
	default:
		t.Fatal("stream done channel not closed after Close")
	}
}

func TestSandboxHeartbeatStatsCapPanelClockAndStaleness(t *testing.T) {
	r, conns, _ := newSandboxTestRegistry(t, map[string]Capabilities{
		"node_sbx": {Sandboxes: true, SandboxEgressIsolation: true},
	})
	panelNow := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return panelNow }

	// 1. Agent reports skewed AtUnix (+2 hours ahead) and > maxHeartbeatSandboxStats entries.
	raw := make([]*agentpb.SandboxStats, maxHeartbeatSandboxStats+150)
	for i := range raw {
		raw[i] = &agentpb.SandboxStats{
			SandboxId: fmt.Sprintf("sbx_%04d", i),
			CpuMilli:  int32(i + 1),
			MemoryMb:  64,
		}
	}
	r.recordHeartbeat(conns["node_sbx"], &agentpb.Heartbeat{
		AtUnix:                 panelNow.Add(2 * time.Hour).Unix(),
		SandboxEgressIsolation: true,
		SandboxStats:           raw,
	})

	// Entry within cap is present and stamped with panel clock (NOT skewed agent clock).
	u0, ok := r.SandboxUsage("node_sbx", "sbx_0000")
	if !ok || u0.CPUMilli != 1 || !u0.SampledAt.Equal(panelNow) {
		t.Fatalf("sbx_0000 = (%+v, %v), want CPUMilli=1 SampledAt=%v", u0, ok, panelNow)
	}
	uLast, ok := r.SandboxUsage("node_sbx", fmt.Sprintf("sbx_%04d", maxHeartbeatSandboxStats-1))
	if !ok || uLast.CPUMilli != maxHeartbeatSandboxStats {
		t.Fatalf("last capped entry = (%+v, %v)", uLast, ok)
	}
	// Entries beyond maxHeartbeatSandboxStats are dropped.
	if _, ok := r.SandboxUsage("node_sbx", fmt.Sprintf("sbx_%04d", maxHeartbeatSandboxStats)); ok {
		t.Fatalf("entry beyond maxHeartbeatSandboxStats (%d) was stored", maxHeartbeatSandboxStats)
	}
	r.mu.Lock()
	storedLen := len(conns["node_sbx"].sandboxStats)
	r.mu.Unlock()
	if storedLen != maxHeartbeatSandboxStats {
		t.Fatalf("stored sandboxStats len = %d, want %d", storedLen, maxHeartbeatSandboxStats)
	}

	// 2. Heartbeat staleness guard: after heartbeatStale (60s), SandboxUsage returns false.
	panelNow = panelNow.Add(heartbeatStale)
	if _, ok := r.SandboxUsage("node_sbx", "sbx_0000"); !ok {
		t.Fatal("SandboxUsage should still be valid at exactly heartbeatStale")
	}
	panelNow = panelNow.Add(time.Second)
	if _, ok := r.SandboxUsage("node_sbx", "sbx_0000"); ok {
		t.Fatal("SandboxUsage must return false once heartbeat is stale (>60s)")
	}

	// 3. Fresh heartbeat restores SandboxUsage with updated panel clock timestamp.
	r.recordHeartbeat(conns["node_sbx"], &agentpb.Heartbeat{
		AtUnix:                 panelNow.Add(-2 * time.Hour).Unix(), // skewed behind
		SandboxEgressIsolation: true,
		SandboxStats: []*agentpb.SandboxStats{
			{SandboxId: "sbx_fresh", CpuMilli: 88, MemoryMb: 128},
		},
	})
	uf, ok := r.SandboxUsage("node_sbx", "sbx_fresh")
	if !ok || uf.CPUMilli != 88 || !uf.SampledAt.Equal(panelNow) {
		t.Fatalf("sbx_fresh = (%+v, %v), want CPUMilli=88 SampledAt=%v", uf, ok, panelNow)
	}
}
