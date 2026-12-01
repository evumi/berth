package agent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/staticbundle"
)

type fakeStaticFetchStream struct {
	grpc.ClientStream
	chunks []*agentpb.StaticBundleChunk
	idx    int
}

func (f *fakeStaticFetchStream) Recv() (*agentpb.StaticBundleChunk, error) {
	if f.idx >= len(f.chunks) {
		return nil, io.EOF
	}
	ch := f.chunks[f.idx]
	f.idx++
	return ch, nil
}

type fakeStaticAgentClient struct {
	agentpb.AgentServiceClient
	fetchChunks []*agentpb.StaticBundleChunk
	fetchCount  int
}

func (f *fakeStaticAgentClient) FetchStaticBundle(_ context.Context, _ *agentpb.FetchStaticBundleRequest, _ ...grpc.CallOption) (agentpb.AgentService_FetchStaticBundleClient, error) {
	f.fetchCount++
	return &fakeStaticFetchStream{chunks: f.fetchChunks}, nil
}

type fakeEvictorEdge struct {
	evicted []string
}

func (f *fakeEvictorEdge) Apply(*agentpb.ApplyEdge) error { return nil }
func (f *fakeEvictorEdge) EvictStaticBundle(id string)    { f.evicted = append(f.evicted, id) }

func TestStageAndPruneStaticBundles(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "index.html"), []byte("<h1>hello</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	bundleSrc := filepath.Join(t.TempDir(), "b1.site")
	packRes, err := staticbundle.PackDir(srcDir, bundleSrc, staticbundle.PackOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(bundleSrc)
	if err != nil {
		t.Fatal(err)
	}

	fakeCli := &fakeStaticAgentClient{
		fetchChunks: []*agentpb.StaticBundleChunk{
			{Data: raw[:len(raw)/2]},
			{Data: raw[len(raw)/2:], Eof: true, Sha256: packRes.SHA256},
		},
	}
	evictor := &fakeEvictorEdge{}
	d := &dispatcher{
		dataDir: t.TempDir(),
		edge:    evictor,
		staticClient: func() (agentpb.AgentServiceClient, error) {
			return fakeCli, nil
		},
	}

	// 1. First stage downloads from panel, verifies SHA-256, and writes <dataDir>/edge/sites/dep_1.site.
	res := d.stageStaticBundle(context.Background(), &agentpb.StageStaticBundle{
		BundleId:   "dep_1",
		Sha256:     packRes.SHA256,
		TransferId: "stf_1",
		Token:      "tok_1",
	})
	if !res.GetOk() || res.GetStageStaticBundle().GetCached() || res.GetStageStaticBundle().GetSha256() != packRes.SHA256 {
		t.Fatalf("unexpected first stage result: %+v", res)
	}
	if fakeCli.fetchCount != 1 {
		t.Fatalf("fetchCount = %d, want 1", fakeCli.fetchCount)
	}

	// 2. Second stage hits local cache (cached=true, no extra fetch).
	res2 := d.stageStaticBundle(context.Background(), &agentpb.StageStaticBundle{
		BundleId:   "dep_1",
		Sha256:     packRes.SHA256,
		TransferId: "stf_2",
		Token:      "tok_2",
	})
	if !res2.GetOk() || !res2.GetStageStaticBundle().GetCached() {
		t.Fatalf("expected cached=true on second stage: %+v", res2)
	}
	if fakeCli.fetchCount != 1 {
		t.Fatalf("expected no second fetch, got %d", fakeCli.fetchCount)
	}

	// 3. Mismatched SHA-256 fails and does not overwrite/create the destination.
	bad := d.stageStaticBundle(context.Background(), &agentpb.StageStaticBundle{
		BundleId:   "dep_bad",
		Sha256:     "0000000000000000000000000000000000000000000000000000000000000000",
		TransferId: "stf_3",
		Token:      "tok_3",
	})
	if bad.GetOk() {
		t.Fatalf("expected sha mismatch failure, got ok")
	}

	// 4. Prune evicts handle from edge and removes file on disk.
	pr := d.pruneStaticBundles(&agentpb.PruneStaticBundles{RemoveBundleIds: []string{"dep_1"}})
	if !pr.GetOk() || pr.GetPruneStaticBundles().GetRemoved() != 1 || pr.GetPruneStaticBundles().GetFreedBytes() != int64(len(raw)) {
		t.Fatalf("unexpected prune result: %+v", pr)
	}
	if len(evictor.evicted) != 1 || evictor.evicted[0] != "dep_1" {
		t.Fatalf("edge evictor not called: %v", evictor.evicted)
	}
	if _, err := os.Stat(filepath.Join(d.staticSitesDir(), "dep_1.site")); !os.IsNotExist(err) {
		t.Fatalf("expected file removed after prune, err=%v", err)
	}
}
