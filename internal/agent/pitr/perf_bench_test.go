package pitr

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type discardObjects struct{}

func (discardObjects) Put(_ context.Context, _ string, body io.Reader, _ int64) error {
	_, err := io.Copy(io.Discard, body)
	return err
}

func (discardObjects) Get(_ context.Context, _ string) (io.ReadCloser, error) {
	return io.NopCloser(nil), nil
}

func (discardObjects) Remove(_ context.Context, _ string) error { return nil }

// makeRealisticWALPayload builds a 16 MiB WAL-like payload with repeating page headers,
// structured JSON/SQL tuples, and semi-random IDs (similar compressibility to PostgreSQL WAL).
func makeRealisticWALPayload(size int) []byte {
	buf := make([]byte, size)
	const page = 8192
	pattern := []byte("INSERT INTO events (id, org_id, kind, payload, created_at) VALUES ('evt_01JXYZ', 'org_01ABC', 'deploy.finished', '{\"status\":\"ok\",\"duration_ms\":142}', '2026-12-15T02:00:00Z');\x00\x00\x00\x00")
	var x uint32 = 0x12345678
	for off := 0; off < size; off += page {
		end := min(off+page, size)
		// Page header + structured records + small pseudo-random tail per 8 KiB page.
		for pos := off; pos < end; {
			if pos+len(pattern) <= end-256 {
				copy(buf[pos:], pattern)
				// Vary a few bytes per record so LZ77 finds realistic matches rather than trivial RLE.
				x = x*1664525 + 1013904223
				buf[pos+72] = byte('a' + (x & 15))
				buf[pos+73] = byte('0' + ((x >> 4) % 10))
				buf[pos+74] = byte('a' + ((x >> 8) & 15))
				pos += len(pattern)
			} else {
				x = x*1664525 + 1013904223
				buf[pos] = byte(x >> 24)
				pos++
			}
		}
	}
	return buf
}

func BenchmarkGzipCompress16MiB(b *testing.B) {
	const walSize = 16 << 20
	wal := makeRealisticWALPayload(walSize)
	ctx := context.Background()
	var objs discardObjects

	b.SetBytes(walSize)
	b.ReportAllocs()
	b.ResetTimer()
	var totalOut int64
	for range b.N {
		n, err := putGzip(ctx, objs, "wal/00000001/000000010000000000000001.gz", wal)
		if err != nil {
			b.Fatal(err)
		}
		totalOut += n
	}
	b.StopTimer()
	b.ReportMetric(float64(totalOut)/float64(b.N), "gz-B/op")
}

type parallelWALObjects struct {
	mu          sync.Mutex
	data        map[string][]byte
	delay       time.Duration
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func (p *parallelWALObjects) Put(_ context.Context, key string, body io.Reader, _ int64) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.data[key] = b
	p.mu.Unlock()
	return nil
}

func (p *parallelWALObjects) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	cur := p.inFlight.Add(1)
	for {
		prev := p.maxInFlight.Load()
		if cur <= prev || p.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer p.inFlight.Add(-1)
	if p.delay > 0 {
		select {
		case <-time.After(p.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	p.mu.Lock()
	b, ok := p.data[key]
	p.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("missing %s", key)
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (p *parallelWALObjects) Remove(_ context.Context, key string) error {
	p.mu.Lock()
	delete(p.data, key)
	p.mu.Unlock()
	return nil
}

func TestBuildRestoreTarParallelWALPrefetchPreservesOrderAndCancelsOnError(t *testing.T) {
	ctx := context.Background()
	objs := &parallelWALObjects{data: map[string][]byte{}, delay: 10 * time.Millisecond}

	var baseTar bytes.Buffer
	tw := tar.NewWriter(&baseTar)
	_ = tw.WriteHeader(&tar.Header{Name: "PG_VERSION", Typeflag: tar.TypeReg, Mode: 0o600, Size: 3})
	_, _ = tw.Write([]byte("17\n"))
	_ = tw.WriteHeader(&tar.Header{Name: "pg_wal/000000010000000000000001", Typeflag: tar.TypeReg, Mode: 0o600, Size: 64})
	_, _ = tw.Write(bytes.Repeat([]byte("A"), 64))
	_ = tw.Close()

	baseKey := "p/base/base.tar.gz"
	if _, err := putGzip(ctx, objs, baseKey, baseTar.Bytes()); err != nil {
		t.Fatal(err)
	}

	const numWALs = 12
	walKeys := make([]string, 0, numWALs)
	wantNames := make([]string, 0, numWALs)
	for i := 2; i < 2+numWALs; i++ {
		name := fmt.Sprintf("0000000100000000%08X", i)
		key := "p/wal/00000001/" + name + ".gz"
		if _, err := putGzip(ctx, objs, key, bytes.Repeat([]byte{byte(i)}, 64)); err != nil {
			t.Fatal(err)
		}
		walKeys = append(walKeys, key)
		wantNames = append(wantNames, "berth-restore/wal/"+name)
	}

	var out bytes.Buffer
	st, err := BuildRestoreTar(ctx, objs, RestoreSpec{
		BaseKey: baseKey,
		WALKeys: walKeys,
		Target:  "2026-12-01 01:00:00.000000+00",
	}, &out)
	if err != nil {
		t.Fatalf("BuildRestoreTar: %v", err)
	}
	if st.Segments != numWALs {
		t.Fatalf("segments = %d, want %d", st.Segments, numWALs)
	}
	if objs.maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent WAL prefetch, maxInFlight = %d", objs.maxInFlight.Load())
	}

	var gotNames []string
	tr := tar.NewReader(&out)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if len(h.Name) > len("berth-restore/wal/") && h.Name[:len("berth-restore/wal/")] == "berth-restore/wal/" {
			idx := len(gotNames)
			wantByte := byte(idx + 2)
			if !bytes.Equal(body, bytes.Repeat([]byte{wantByte}, 64)) {
				t.Fatalf("entry %d (%s) payload mismatch", idx, h.Name)
			}
			gotNames = append(gotNames, h.Name)
		}
	}
	if len(gotNames) != len(wantNames) {
		t.Fatalf("got %d WAL entries, want %d", len(gotNames), len(wantNames))
	}
	for i := range wantNames {
		if gotNames[i] != wantNames[i] {
			t.Fatalf("entry %d = %s, want %s", i, gotNames[i], wantNames[i])
		}
	}

	// Missing segment mid-stream must fail cleanly without leaking goroutines.
	badKeys := append(append([]string(nil), walKeys[:3]...), "p/wal/00000001/0000000100000000FFFFFFFF.gz")
	badKeys = append(badKeys, walKeys[3:]...)
	out.Reset()
	if _, err := BuildRestoreTar(ctx, objs, RestoreSpec{
		BaseKey: baseKey,
		WALKeys: badKeys,
		Target:  "2026-12-01 01:00:00.000000+00",
	}, &out); err == nil {
		t.Fatal("expected error for missing WAL segment")
	}
}

type blockingWALObjects struct {
	base    []byte
	started chan struct{}
}

func (b *blockingWALObjects) Put(context.Context, string, io.Reader, int64) error { return nil }
func (b *blockingWALObjects) Remove(context.Context, string) error                { return nil }
func (b *blockingWALObjects) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if key == "p/base/base.tar.gz" {
		return io.NopCloser(bytes.NewReader(b.base)), nil
	}
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestBuildRestoreTarCancelMidPrefetchNoDeadlock(t *testing.T) {
	var baseTar bytes.Buffer
	tw := tar.NewWriter(&baseTar)
	_ = tw.WriteHeader(&tar.Header{Name: "PG_VERSION", Typeflag: tar.TypeReg, Mode: 0o600, Size: 3})
	_, _ = tw.Write([]byte("17\n"))
	_ = tw.Close()

	var baseStore parallelWALObjects
	baseStore.data = map[string][]byte{}
	if _, err := putGzip(context.Background(), &baseStore, "p/base/base.tar.gz", baseTar.Bytes()); err != nil {
		t.Fatal(err)
	}

	// Enough WAL keys to saturate both prefetch workers and channel buffers so producer,
	// workers, and consumer are all active when ctx is cancelled.
	const numWALs = 20
	walKeys := make([]string, numWALs)
	for i := range numWALs {
		walKeys[i] = fmt.Sprintf("p/wal/00000001/0000000100000000%08X.gz", i+1)
	}

	objs := &blockingWALObjects{
		base:    baseStore.data["p/base/base.tar.gz"],
		started: make(chan struct{}, numWALs),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		var out bytes.Buffer
		_, err := BuildRestoreTar(ctx, objs, RestoreSpec{
			BaseKey: "p/base/base.tar.gz",
			WALKeys: walKeys,
			Target:  "2026-12-01 01:00:00.000000+00",
		}, &out)
		done <- err
	}()

	// Wait until all 4 prefetch workers are actively blocked on Get, then give the producer
	// a brief beat to fill the channel window before cancelling ctx.
	for range 4 {
		select {
		case <-objs.started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for WAL prefetch workers to start")
		}
	}
	time.Sleep(15 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("BuildRestoreTar deadlocked after ctx cancellation during WAL prefetch")
	}
}

func TestGetGzipDecInvalidHeaderDiscardsPooledReader(t *testing.T) {
	ctx := context.Background()
	objs := &parallelWALObjects{data: map[string][]byte{}}
	if _, err := putGzip(ctx, objs, "good.gz", []byte("hello world")); err != nil {
		t.Fatal(err)
	}
	objs.data["bad.gz"] = []byte("not-a-valid-gzip-stream")

	// Seed pool with a valid gzip.Reader.
	if b, err := getGzipDec(ctx, objs, "good.gz", 1024, "", "", nil); err != nil || string(b) != "hello world" {
		t.Fatalf("first good read: %q %v", b, err)
	}
	// Reset failure must return error cleanly and discard zr without poisoning subsequent reads.
	if _, err := getGzipDec(ctx, objs, "bad.gz", 1024, "", "", nil); err == nil {
		t.Fatal("expected error for corrupt gzip")
	}
	if b, err := getGzipDec(ctx, objs, "good.gz", 1024, "", "", nil); err != nil || string(b) != "hello world" {
		t.Fatalf("post-error good read: %q %v", b, err)
	}
}
