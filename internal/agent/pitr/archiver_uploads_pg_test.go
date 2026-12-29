package pitr

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// hookObjects runs before ahead of every upload of a complete segment and counts them.
type hookObjects struct {
	*memObjects
	before func(ctx context.Context, key string) error

	hmu    sync.Mutex
	counts map[string]int
	active int
	peak   int
}

func (o *hookObjects) Put(ctx context.Context, key string, body io.Reader, size int64) error {
	if strings.HasSuffix(key, ".gz") && !strings.HasSuffix(key, ".partial.gz") {
		o.hmu.Lock()
		o.counts[key]++
		o.active++
		o.peak = max(o.peak, o.active)
		o.hmu.Unlock()
		defer func() { o.hmu.Lock(); o.active--; o.hmu.Unlock() }()
		if err := o.before(ctx, key); err != nil {
			return err
		}
	}
	return o.memObjects.Put(ctx, key, body, size)
}

func (o *hookObjects) seen() int {
	o.hmu.Lock()
	defer o.hmu.Unlock()
	return len(o.counts)
}

// backlog archives a little, stops, writes about mb segments of WAL and returns an archiver
// that has all of it to catch up on, with the position it must reach.
func backlog(t *testing.T, ctx context.Context, p *localPG, c *pgconn.PgConn, objs Objects, mb string) (*Archiver, LSN) {
	t.Helper()
	first := testArchiver(p, newMemObjects(), "o/s/e/pitr/")
	first.Start(ctx)
	waitFor(t, "streaming", 20*time.Second, func() bool {
		st := first.Snapshot()
		return st.State == StateStreaming && st.Archived > 0
	})
	first.Stop()
	p.exec(c, "CREATE TABLE t(id int, pad text)")
	p.exec(c, "INSERT INTO t SELECT g, repeat('x', 1000) FROM generate_series(1, "+mb+" * 1000) g")
	p.exec(c, "SELECT pg_switch_wal()")
	want, err := ParseLSN(p.exec(c, "SELECT pg_current_wal_lsn()::text")[0][0])
	if err != nil {
		t.Fatal(err)
	}
	st := first.Snapshot()
	a := testArchiver(p, objs, "o/s/e/pitr/")
	a.cfg.ResumeTLI, a.cfg.ResumeLSN = st.Timeline, st.Archived
	return a, want
}

// An upload slower than wal_sender_timeout must not cost the replication session.
func TestArchiverKeepsItsSessionDuringSlowUploads(t *testing.T) {
	p := newLocalPG(t)
	p.start("-c wal_sender_timeout=2s")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := p.connect(ctx)
	objs := &hookObjects{memObjects: newMemObjects(), counts: map[string]int{}, before: func(ctx context.Context, _ string) error {
		select {
		case <-time.After(2500 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	a, want := backlog(t, ctx, p, c, objs, "12")
	a.Start(ctx)
	defer a.Stop()
	waitFor(t, "the archive to catch up", 60*time.Second, func() bool {
		st := a.Snapshot()
		if st.State == StateRetrying {
			t.Fatalf("the session was dropped: %s", st.LastError)
		}
		return st.Archived >= want
	})
	objs.hmu.Lock()
	defer objs.hmu.Unlock()
	if objs.peak > walUploads {
		t.Fatalf("%d segments uploading at once, want at most %d", objs.peak, walUploads)
	}
	for key, n := range objs.counts {
		if n != 1 {
			t.Errorf("%s was uploaded %d times", key, n)
		}
	}
}

// Losing the replication connection must not throw away the uploads that still run, and the
// archive's end must wait for the earliest of them.
func TestArchiverFinishesUploadsWhenTheConnectionDrops(t *testing.T) {
	p := newLocalPG(t)
	p.start()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := p.connect(ctx)
	release := make(chan struct{})
	var first string // the segment the archive resumes in
	objs := &hookObjects{memObjects: newMemObjects(), counts: map[string]int{}}
	objs.before = func(ctx context.Context, key string) error {
		if strings.Contains(key, first) { // hangs, later ones pass it
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	a, want := backlog(t, ctx, p, c, objs, "3")
	from := a.cfg.ResumeLSN
	const segSize = 1 << 20
	first = WALFileName(a.cfg.ResumeTLI, from.SegNo(segSize), segSize)
	a.Start(ctx)
	defer a.Stop()
	waitFor(t, "a later segment to be stored", 20*time.Second, func() bool { return objs.seen() >= 2 && len(objs.keys()) >= 1 })
	if got := a.Snapshot().Archived; got > from {
		t.Fatalf("archived %v past the segment that is still uploading (from %v)", got, from)
	}
	p.exec(c, "SELECT pg_terminate_backend(active_pid) FROM pg_replication_slots WHERE active")
	time.Sleep(3 * time.Second) // the archiver notices
	close(release)
	waitFor(t, "the archive to catch up", 40*time.Second, func() bool { return a.Snapshot().Archived >= want })
	objs.hmu.Lock()
	defer objs.hmu.Unlock()
	for key, n := range objs.counts {
		if n != 1 {
			t.Errorf("%s was uploaded %d times", key, n)
		}
	}
}

// Stop must not wait for a hanging upload.
func TestArchiverStopCancelsUploads(t *testing.T) {
	p := newLocalPG(t)
	p.start()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c := p.connect(ctx)
	objs := &hookObjects{memObjects: newMemObjects(), counts: map[string]int{}, before: func(ctx context.Context, _ string) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	a, _ := backlog(t, ctx, p, c, objs, "3")
	a.Start(ctx)
	waitFor(t, "uploads to hang", 20*time.Second, func() bool { return objs.seen() >= walUploads })
	start := time.Now()
	a.Stop()
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("Stop took %v", d)
	}
}
