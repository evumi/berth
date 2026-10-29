package agent

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

type cleanRuntime struct {
	*fakeRuntime
	mu        sync.Mutex
	got       *agentpb.NodeCleanup
	protected []string
	block     chan struct{}
	removed   []string
	deadline  time.Time
}

func (c *cleanRuntime) Cleanup(ctx context.Context, req *agentpb.NodeCleanup, protected []string) *agentpb.NodeCleanupResult {
	if c.block != nil {
		<-c.block
	}
	c.mu.Lock()
	c.got, c.protected = req, protected
	c.deadline, _ = ctx.Deadline()
	c.mu.Unlock()
	return &agentpb.NodeCleanupResult{ImagesRemoved: 2, ImageBytes: 100,
		OrphanVolumes: []*agentpb.OrphanVolume{{Name: "berth-org_a-svc_b-env_c-data", SizeBytes: 5}}}
}

func (c *cleanRuntime) RemoveOrphanVolume(_ context.Context, name string) error {
	c.mu.Lock()
	c.removed = append(c.removed, name)
	c.mu.Unlock()
	return nil
}

type cleanBuilder struct {
	fakeBuilder
	keep   int64
	maxAge time.Duration
}

func (b *cleanBuilder) PruneCache(_ context.Context, keep int64) (int64, error) {
	b.keep = keep
	return 7, nil
}

func (b *cleanBuilder) PruneTempDirs(maxAge time.Duration) (int, int64, error) {
	b.maxAge = maxAge
	return 1, 3, nil
}

func TestNodeCleanup(t *testing.T) {
	rt := &cleanRuntime{fakeRuntime: &fakeRuntime{}}
	s := newSink()
	d := newTestDispatcher(t, rt.fakeRuntime, s)
	d.rt = rt
	b := &cleanBuilder{}
	d.builder = b
	ctx := context.Background()
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "c1", Cmd: &agentpb.PanelMessage_NodeCleanup{NodeCleanup: &agentpb.NodeCleanup{
		KeepImages: []string{"berth/svc_a:dep_1"}, PruneImages: true, PruneBuildCache: true, BuildCacheKeepBytes: 1 << 30,
		TempDirMaxAgeSeconds: 60, ReportOrphanVolumes: true}}})
	r := s.nextResult(t, "c1").GetNodeCleanup()
	if r.GetImagesRemoved() != 2 || r.GetBuildCacheBytes() != 7 || r.GetTempDirsRemoved() != 1 || len(r.GetOrphanVolumes()) != 1 {
		t.Fatalf("result %+v", r)
	}
	if b.keep != 1<<30 || b.maxAge != minTempDirAge {
		t.Fatalf("builder keep %d, max age %s (want the floor)", b.keep, b.maxAge)
	}
	if !slices.Equal(rt.got.GetKeepImages(), []string{"berth/svc_a:dep_1"}) || !slices.Contains(rt.protected, platformImages[0]) {
		t.Fatalf("keep %v protected %v", rt.got.GetKeepImages(), rt.protected)
	}

	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "v1", Cmd: &agentpb.PanelMessage_RemoveOrphanVolume{
		RemoveOrphanVolume: &agentpb.RemoveOrphanVolume{Name: "berth-org_a-svc_b-env_c-data"}}})
	if res := s.nextResult(t, "v1"); !res.GetOk() || len(rt.removed) != 1 {
		t.Fatalf("remove %+v %v", res, rt.removed)
	}
}

// A cleanup holds no command slot, and a second one is refused while the first runs.
func TestNodeCleanupSerializedWithoutSlot(t *testing.T) {
	rt := &cleanRuntime{fakeRuntime: &fakeRuntime{}, block: make(chan struct{})}
	s := newSink()
	d := newTestDispatcher(t, rt.fakeRuntime, s)
	d.rt = rt
	d.cmdSem = make(chan struct{}, 1)
	ctx := context.Background()
	msg := func(id string) *agentpb.PanelMessage {
		return &agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_NodeCleanup{NodeCleanup: &agentpb.NodeCleanup{PruneImages: true}}}
	}
	d.handle(ctx, ctx, msg("a"))
	deadline := time.Now().Add(5 * time.Second)
	for d.cleanupMu.TryLock() {
		d.cleanupMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("cleanup did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	d.handle(ctx, ctx, msg("b"))
	if r := s.nextResult(t, "b"); r.GetOk() || r.GetError() != "a node cleanup is already running" {
		t.Fatalf("second cleanup %+v", r)
	}
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "p", Cmd: &agentpb.PanelMessage_Ping{Ping: &agentpb.Ping{}}})
	d.handle(ctx, ctx, runMsg("run", "i1"))
	if r := s.nextResult(t, "run"); !r.GetOk() {
		t.Fatalf("run while cleaning %+v", r)
	}
	close(rt.block)
	if r := s.nextResult(t, "a"); !r.GetOk() {
		t.Fatalf("cleanup %+v", r)
	}
}

func TestNodeCleanupDeadlineAndMissingCacheCapability(t *testing.T) {
	rt := &cleanRuntime{fakeRuntime: &fakeRuntime{}}
	d := newTestDispatcher(t, rt.fakeRuntime, newSink())
	d.rt = rt
	d.builder = &fakeBuilder{}
	before := time.Now()
	r := d.nodeCleanup(context.Background(), &agentpb.NodeCleanup{PruneBuildCache: true, TempDirMaxAgeSeconds: 86400})
	if !r.Ok || len(r.GetNodeCleanup().Warnings) != 1 {
		t.Fatalf("missing capability not reported: %+v", r)
	}
	if rt.deadline.Before(before) || rt.deadline.After(time.Now().Add(10*time.Minute)) {
		t.Fatalf("cleanup deadline %s", rt.deadline)
	}
}
