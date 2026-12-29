package objectstorage

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type statCountingClient struct {
	*fakeClient
	stats        atomic.Int32
	batchDeletes atomic.Int32
}

func (s *statCountingClient) Stat(ctx context.Context, b, k string) (Object, error) {
	s.stats.Add(1)
	return s.fakeClient.Stat(ctx, b, k)
}

func (s *statCountingClient) DeleteBatch(ctx context.Context, b string, keys []string) error {
	s.batchDeletes.Add(1)
	for _, k := range keys {
		if err := s.fakeClient.Delete(ctx, b, k); err != nil {
			return err
		}
	}
	return nil
}

func TestMergeJoinSkipsStatStormOnUnchangedObjects(t *testing.T) {
	m := &Manager{}
	src := &statCountingClient{fakeClient: newFake()}
	tgt := &statCountingClient{fakeClient: newFake()}
	ctx := context.Background()
	must(t, src.CreateBucket(ctx, "b"))
	must(t, tgt.CreateBucket(ctx, "b"))

	now := time.Now().UTC().Truncate(time.Second)
	for _, k := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt"} {
		obj := Object{Key: k, Size: 4, ETag: "etag-" + k, LastModified: now}
		must(t, src.Write(ctx, "b", obj, strings.NewReader("data")))
	}

	// First copy copies all 5 objects.
	copied, _, err := m.copyObjects(ctx, src, tgt, "b", "b", "")
	must(t, err)
	if copied != 5 {
		t.Fatalf("first copy = %d, want 5", copied)
	}

	// Reset counters and run again: unchanged objects must skip Stat() HEAD completely.
	src.stats.Store(0)
	tgt.stats.Store(0)
	copied, _, err = m.copyObjects(ctx, src, tgt, "b", "b", "")
	must(t, err)
	if copied != 0 {
		t.Fatalf("second copy = %d, want 0", copied)
	}
	if src.stats.Load() != 0 || tgt.stats.Load() != 0 {
		t.Fatalf("unchanged copyObjects issued Stat HEADs: src=%d tgt=%d, want 0/0", src.stats.Load(), tgt.stats.Load())
	}

	// Same check for mirrorBucket across mirrorDiffer and mirrorMissing.
	var st passStats
	must(t, m.mirrorBucket(ctx, src, tgt, "b", mirrorDiffer, time.Time{}, &st))
	if st.scanned.Load() != 5 || st.copied.Load() != 0 || src.stats.Load() != 0 || tgt.stats.Load() != 0 {
		t.Fatalf("mirrorDiffer stats: scanned=%d copied=%d srcStat=%d tgtStat=%d",
			st.scanned.Load(), st.copied.Load(), src.stats.Load(), tgt.stats.Load())
	}
}

func TestBackgroundTransferSemaphoreIsolatedFromInteractive(t *testing.T) {
	m := &Manager{}
	ctx := context.Background()
	var releases []func()
	for range maxBgTransfers {
		rel, err := m.bgTransferSlot(ctx)
		must(t, err)
		releases = append(releases, rel)
	}
	defer func() {
		for _, r := range releases {
			r()
		}
	}()

	// Interactive user upload slots remain completely available even when bg slots are saturated.
	rel, err := m.clientSlot(ctx, "org1")
	must(t, err)
	rel()
}

func TestPooledS3ClientAndTransportReuse(t *testing.T) {
	m := &Manager{}
	ctx := context.Background()
	tr1 := m.pooledLocalTransport("127.0.0.1:9000")
	tr2 := m.pooledLocalTransport("127.0.0.1:9000")
	if tr1 != tr2 {
		t.Fatal("expected local transport reuse for identical address")
	}
	c1, err := m.newClient(ctx, Connection{Endpoint: "http://127.0.0.1:9000", Region: Region, AccessKey: "ak", SecretKey: "sk", Transport: tr1})
	must(t, err)
	c2, err := m.newClient(ctx, Connection{Endpoint: "http://127.0.0.1:9000", Region: Region, AccessKey: "ak", SecretKey: "sk", Transport: tr2})
	must(t, err)
	if c1 != c2 {
		t.Fatal("expected pooled s3Client reuse for identical endpoint+credentials")
	}
	c3, err := m.newClient(ctx, Connection{Endpoint: "http://127.0.0.1:9000", Region: Region, AccessKey: "ak", SecretKey: "sk2", Transport: tr2})
	must(t, err)
	if c1 == c3 {
		t.Fatal("expected distinct s3Client for different secret key")
	}
}

func TestDeleteObjectsUsesBatchDeleter(t *testing.T) {
	f := setup(t)
	bc := &statCountingClient{fakeClient: f.c}
	f.m.Client = func(context.Context, Connection) (Client, error) { return bc, nil }
	f.live(t)
	ctx := context.Background()
	b, err := f.m.CreateBucket(ctx, "org1", "project", "", BucketInput{Name: "batch-del"}, "user")
	must(t, err)
	for _, k := range []string{"k1", "k2", "k3"} {
		must(t, bc.Write(ctx, b.Name, Object{Key: k, Size: 1}, strings.NewReader("x")))
	}
	must(t, f.m.DeleteObjects(ctx, "org1", "project", "", b.ID, []string{"k1", "k2", "k3"}))
	if bc.batchDeletes.Load() != 1 {
		t.Fatalf("batchDeletes = %d, want 1", bc.batchDeletes.Load())
	}
	page, err := f.m.ListObjects(ctx, "org1", "project", "", b.ID, "", "", 10)
	must(t, err)
	if len(page.Items) != 0 {
		t.Fatalf("remaining objects = %d, want 0", len(page.Items))
	}
}
