package agentsrv

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

func TestHandleOtelBatchRepliesWithAckWithoutBlocking(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	reg := newRegistry(st, slog.New(slog.DiscardHandler), 0)
	srv := &Server{st: st, reg: reg, log: slog.New(slog.DiscardHandler), now: time.Now}

	stream := &fakeConnStream{}
	c := &conn{
		nodeID:  "nod_otel",
		stream:  stream,
		done:    make(chan struct{}),
		cancel:  func() {},
		otelSem: make(chan struct{}, 1),
	}
	reg.register(c)

	started := make(chan struct{})
	release := make(chan struct{})
	hooks := Hooks{
		OnOtelBatch: func(_ context.Context, nodeID string, b *agentpb.OtelTelemetryBatch) *agentpb.OtelBatchAck {
			if b.GetBatchId() == "nod_otel:slow" {
				close(started)
				<-release
			}
			return &agentpb.OtelBatchAck{
				BatchId:    b.GetBatchId(),
				Accepted:   true,
				ThrottleMs: 123,
			}
		},
	}

	// Send a slow batch: handle() must return immediately (never blocking heartbeats).
	doneHandle := make(chan struct{})
	go func() {
		srv.handle(ctx, c, &agentpb.AgentMessage{
			Msg: &agentpb.AgentMessage_OtelBatch{OtelBatch: &agentpb.OtelTelemetryBatch{BatchId: "nod_otel:slow"}},
		}, hooks, &meshSeen{})
		close(doneHandle)
	}()
	select {
	case <-doneHandle:
	case <-time.After(time.Second):
		t.Fatal("handle blocked on slow OnOtelBatch")
	}
	<-started

	// While the single semaphore slot is occupied, a second batch gets immediate backpressure ack.
	srv.handle(ctx, c, &agentpb.AgentMessage{
		Msg: &agentpb.AgentMessage_OtelBatch{OtelBatch: &agentpb.OtelTelemetryBatch{BatchId: "nod_otel:overflow"}},
	}, hooks, &meshSeen{})

	waitFor(t, "overflow ack", func() bool {
		for _, m := range stream.msgs() {
			if ack := m.GetOtelBatchAck(); ack != nil && ack.GetBatchId() == "nod_otel:overflow" {
				return !ack.GetAccepted() && ack.GetThrottleMs() >= 5000
			}
		}
		return false
	})

	// Release slow batch and verify its accepted ack arrives.
	close(release)
	waitFor(t, "slow batch ack", func() bool {
		for _, m := range stream.msgs() {
			if ack := m.GetOtelBatchAck(); ack != nil && ack.GetBatchId() == "nod_otel:slow" {
				return ack.GetAccepted() && ack.GetThrottleMs() == 123
			}
		}
		return false
	})
}
