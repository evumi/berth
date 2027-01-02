package agent

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/edge"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

type fakeDetections struct {
	mu       sync.Mutex
	ready    chan struct{}
	queue    []core.WAFDetection
	returned int
}

func (f *fakeDetections) DetectionsReady() <-chan struct{} { return f.ready }
func (f *fakeDetections) DetectionReport() *core.WAFDetectionReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queue) == 0 {
		return nil
	}
	r := &core.WAFDetectionReport{Detections: f.queue}
	f.queue = nil
	return r
}
func (f *fakeDetections) ReturnDetectionReport(r *core.WAFDetectionReport) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queue, f.returned = append(r.Detections, f.queue...), f.returned+1
}

// A new detection goes up at once, and one that could not be sent is kept for the next session.
func TestDetectionReports(t *testing.T) {
	f := &fakeDetections{ready: make(chan struct{}, 1)}
	sent := make(chan core.WAFDetectionReport, 4)
	run := func(ok bool) (stop func()) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runDetections(ctx, func() detectionSource { return f }, func(_ context.Context, m *agentpb.AgentMessage) bool {
				var r core.WAFDetectionReport
				if err := json.Unmarshal(m.GetWafDetectionsJson(), &r); err != nil {
					t.Error(err)
				}
				sent <- r
				return ok
			}, time.Hour)
		}()
		return func() { cancel(); <-done }
	}
	next := func() core.WAFDetectionReport {
		t.Helper()
		select {
		case r := <-sent:
			return r
		case <-time.After(5 * time.Second):
			t.Fatal("no report")
			return core.WAFDetectionReport{}
		}
	}
	f.queue = []core.WAFDetection{{ID: "1"}}
	stop := run(false)
	next()
	stop()
	if f.returned != 1 || len(f.queue) != 1 {
		t.Fatalf("a report that was not sent is gone: %+v", f.queue)
	}
	stop = run(true)
	defer stop()
	if r := next(); r.Detections[0].ID != "1" {
		t.Fatalf("%+v", r)
	}
	f.mu.Lock()
	f.queue = []core.WAFDetection{{ID: "2"}}
	f.mu.Unlock()
	f.ready <- struct{}{}
	if r := next(); r.Detections[0].ID != "2" {
		t.Fatalf("%+v", r)
	}
}

type banEdge struct {
	EdgeApplier
	got *agentpb.SetWAFBans
	err error
}

func (b *banEdge) ApplyBans(m *agentpb.SetWAFBans) (*agentpb.WAFBansResult, error) {
	b.got = m
	return &agentpb.WAFBansResult{Seq: m.Seq, Refused: 3}, b.err
}

type appEventEdge struct {
	EdgeApplier
	got []byte
}

func (e *appEventEdge) ApplyAppEvents(b []byte) error { e.got = b; return nil }

func TestAppEventsCommand(t *testing.T) {
	msg := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_WafAppEventsJson{WafAppEventsJson: []byte("[]")}}
	e := &appEventEdge{}
	if res := (&dispatcher{edge: e}).run(context.Background(), "r1", msg); !res.GetOk() || string(e.got) != "[]" {
		t.Errorf("%+v %q", res, e.got)
	}
	if res := (&dispatcher{}).run(context.Background(), "r1", msg); res.GetOk() {
		t.Error("answered ok without an edge")
	}
}

func TestBanCommand(t *testing.T) {
	msg := &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_WafBans{WafBans: &agentpb.SetWAFBans{Epoch: "e", Seq: 1, Full: true}}}
	for name, c := range map[string]struct {
		edge EdgeApplier
		ok   bool
	}{"applied": {&banEdge{}, true}, "out of step": {&banEdge{err: edge.ErrBansOutOfSync}, false}, "no edge": {nil, false}} {
		d := &dispatcher{edge: c.edge}
		res := d.run(context.Background(), "r1", msg)
		if res.GetOk() != c.ok || !c.ok && res.GetError() == "" || c.edge != nil && res.GetWafBans().GetRefused() != 3 {
			t.Errorf("%s: %+v", name, res)
		}
	}
}
