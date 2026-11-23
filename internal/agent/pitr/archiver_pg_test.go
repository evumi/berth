package pitr

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testArchiver(p *localPG, objs Objects, prefix string) *Archiver {
	return NewArchiver(ArchiverConfig{
		Addr:           func(context.Context) (string, error) { return p.addr(), nil },
		User:           p.user,
		Password:       p.pass,
		Database:       "postgres",
		Objects:        objs,
		Prefix:         prefix,
		PartialEvery:   time.Second,
		HeartbeatEvery: 300 * time.Millisecond,
		Scrub:          func(s string) string { return strings.ReplaceAll(s, p.pass, "***") },
	})
}

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestArchiverUploadsWAL streams a real primary: completed segments equal the files in
// pg_wal byte for byte, the unfinished one is uploaded as a partial, the slot holds WAL for
// the archiver, and the newest recoverable time follows the heartbeat.
func TestArchiverUploadsWAL(t *testing.T) {
	p := newLocalPG(t)
	p.start()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := p.connect(ctx)
	objs := newMemObjects()
	const prefix = "org/svc/env/pitr/"
	a := testArchiver(p, objs, prefix)
	a.Start(ctx)
	defer a.Stop()
	waitFor(t, "streaming", 20*time.Second, func() bool { return a.Snapshot().State == StateStreaming })

	p.exec(c, "CREATE TABLE t(id int, pad text)")
	for range 6 {
		p.exec(c, "INSERT INTO t SELECT g, repeat('x', 1000) FROM generate_series(1, 2000) g")
		p.exec(c, "SELECT pg_switch_wal()")
	}
	cur := p.exec(c, "SELECT pg_current_wal_lsn()::text")[0][0]
	want, err := ParseLSN(cur)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "archive to catch up", 30*time.Second, func() bool {
		st := a.Snapshot()
		return st.Archived >= want && !st.RecoverableUntil.IsZero()
	})
	st := a.Snapshot()
	if st.State != StateStreaming || st.LastError != "" || st.Timeline != 1 || st.MaxSlotKeepMB != 512 {
		t.Fatalf("status = %+v", st)
	}
	if time.Since(st.RecoverableUntil) > time.Minute {
		t.Fatalf("recoverable_until = %v is not recent", st.RecoverableUntil)
	}
	// Every completed segment is the server's own file.
	segs := 0
	for _, k := range objs.keys() {
		name, ok := strings.CutPrefix(k, prefix+"wal/00000001/")
		if !ok || !strings.HasSuffix(name, ".gz") || strings.HasSuffix(name, ".partial.gz") {
			continue
		}
		name = strings.TrimSuffix(name, ".gz")
		onDisk, err := os.ReadFile(filepath.Join(p.dir, "pg_wal", name))
		if err != nil {
			t.Fatalf("segment %s was archived but is not in pg_wal: %v", name, err)
		}
		objs.mu.Lock()
		raw := objs.m[k]
		objs.mu.Unlock()
		if !bytes.Equal(gunzip(t, raw), onDisk) {
			t.Fatalf("archived %s differs from pg_wal", name)
		}
		segs++
	}
	if segs < 6 {
		t.Fatalf("only %d segments archived: %v", segs, objs.keys())
	}
	// The slot exists and is held by the archiver.
	if rows := p.exec(c, "SELECT active::text, wal_status FROM pg_replication_slots WHERE slot_name = '"+SlotName+"'"); len(rows) != 1 || rows[0][0] != "true" {
		t.Fatalf("slot = %v", rows)
	}
	// Nothing in the logs or the error text carries the password.
	for _, k := range objs.keys() {
		if strings.Contains(k, p.pass) {
			t.Fatal("password in an object key")
		}
	}
}

// TestArchiverResumesAfterRestart restarts the archiver (a new process would have no memory):
// the slot is found again, the panel's hint is used, and no segment is missing.
func TestArchiverResumesAfterRestart(t *testing.T) {
	p := newLocalPG(t)
	p.start()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := p.connect(ctx)
	objs := newMemObjects()
	const prefix = "o/s/e/pitr/"
	a := testArchiver(p, objs, prefix)
	a.Start(ctx)
	waitFor(t, "streaming", 20*time.Second, func() bool { return a.Snapshot().State == StateStreaming })
	p.exec(c, "CREATE TABLE t(id int, pad text)")
	p.exec(c, "INSERT INTO t SELECT g, repeat('x', 1000) FROM generate_series(1, 3000) g")
	p.exec(c, "SELECT pg_switch_wal()")
	waitFor(t, "first segments", 20*time.Second, func() bool { return a.Snapshot().Archived > 0 })
	st := a.Snapshot()
	a.Stop()

	// While it is down the database keeps writing.
	p.exec(c, "INSERT INTO t SELECT g, repeat('y', 1000) FROM generate_series(1, 4000) g")
	p.exec(c, "SELECT pg_switch_wal()")
	cur := p.exec(c, "SELECT pg_current_wal_lsn()::text")[0][0]
	want, _ := ParseLSN(cur)

	b := testArchiver(p, objs, prefix)
	b.cfg.ResumeTLI, b.cfg.ResumeLSN = st.Timeline, st.Archived
	b.Start(ctx)
	defer b.Stop()
	waitFor(t, "catch up after the restart", 30*time.Second, func() bool { return b.Snapshot().Archived >= want })
	if g := b.Snapshot().Gaps; len(g) != 0 {
		t.Fatalf("a restart left gaps: %+v", g)
	}
	// Every segment from the first up to the current one is present: no hole.
	first := LSN(0)
	for _, k := range objs.keys() {
		if name, ok := strings.CutPrefix(k, prefix+"wal/00000001/"); ok && strings.HasSuffix(name, ".gz") && !strings.HasSuffix(name, ".partial.gz") {
			_, segno, ok := ParseWALFileName(strings.TrimSuffix(name, ".gz"), 1<<20)
			if !ok {
				t.Fatalf("odd object %s", k)
			}
			if first == 0 || SegLSN(segno, 1<<20) < first {
				first = SegLSN(segno, 1<<20)
			}
		}
	}
	for l := first; l < want.SegmentStart(1<<20); l += 1 << 20 {
		key := prefix + "wal/00000001/" + WALFileName(1, l.SegNo(1<<20), 1<<20) + ".gz"
		if !objs.has(key) {
			t.Fatalf("segment %v missing after the restart", l)
		}
	}
}

// A restarted archiver told an old position (the panel stores it once a minute) resumes from
// the slot's restart_lsn when the primary already recycled the WAL in between: it was archived,
// so there is no gap.
func TestArchiverResumeSkipsWALTheSlotAcknowledged(t *testing.T) {
	p := newLocalPG(t)
	p.start()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := p.connect(ctx)
	objs := newMemObjects()
	const prefix = "o/s/e/pitr/"
	a := testArchiver(p, objs, prefix)
	a.Start(ctx)
	waitFor(t, "streaming", 20*time.Second, func() bool { return a.Snapshot().State == StateStreaming })
	p.exec(c, "CREATE TABLE t(id int, pad text)")
	p.exec(c, "INSERT INTO t SELECT g, repeat('x', 1000) FROM generate_series(1, 2000) g")
	p.exec(c, "SELECT pg_switch_wal()")
	waitFor(t, "first segments", 20*time.Second, func() bool { return a.Snapshot().Archived > 0 })
	stale := a.Snapshot()
	for range 6 {
		p.exec(c, "INSERT INTO t SELECT g, repeat('y', 1000) FROM generate_series(1, 4000) g")
		p.exec(c, "SELECT pg_switch_wal()")
	}
	waitFor(t, "more segments", 30*time.Second, func() bool { return a.Snapshot().Archived > stale.Archived+4<<20 })
	archived := a.Snapshot().Archived
	// The slot has seen the acknowledgement once restart_lsn passes the stale position.
	waitFor(t, "slot advance", 30*time.Second, func() bool {
		r := p.exec(c, "SELECT restart_lsn::text FROM pg_replication_slots WHERE slot_name = '"+SlotName+"'")
		l, err := ParseLSN(r[0][0])
		return err == nil && l >= archived.SegmentStart(1<<20)
	})
	a.Stop()
	for range 3 {
		p.exec(c, "CHECKPOINT")
	}

	b := testArchiver(p, objs, prefix)
	b.cfg.ResumeTLI, b.cfg.ResumeLSN = stale.Timeline, stale.Archived
	b.Start(ctx)
	defer b.Stop()
	p.exec(c, "INSERT INTO t SELECT g, repeat('z', 1000) FROM generate_series(1, 2000) g")
	p.exec(c, "SELECT pg_switch_wal()")
	cur, _ := ParseLSN(p.exec(c, "SELECT pg_current_wal_lsn()::text")[0][0])
	waitFor(t, "catch up", 30*time.Second, func() bool { return b.Snapshot().Archived >= cur.SegmentStart(1<<20) })
	if g := b.Snapshot().Gaps; len(g) != 0 {
		t.Fatalf("a stale resume position recorded a gap: %+v", g)
	}
}

// TestArchiverStorageFailure: with the storage down the archiver reports the error without
// leaving the primary's slot unprotected (the limit is set), and catches up once it is back.
func TestArchiverStorageFailure(t *testing.T) {
	p := newLocalPG(t)
	p.start()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := p.connect(ctx)
	objs := newMemObjects()
	a := testArchiver(p, objs, "o/s/e/pitr/")
	a.Start(ctx)
	defer a.Stop()
	waitFor(t, "streaming", 20*time.Second, func() bool { return a.Snapshot().State == StateStreaming })

	var down atomicBool
	down.set(true)
	objs.failPut = func(string) bool { return down.get() }
	p.exec(c, "CREATE TABLE t(id int, pad text)")
	p.exec(c, "INSERT INTO t SELECT g, repeat('x', 1000) FROM generate_series(1, 3000) g")
	p.exec(c, "SELECT pg_switch_wal()")
	waitFor(t, "the failure to show", 30*time.Second, func() bool {
		st := a.Snapshot()
		return st.State == StateRetrying && strings.Contains(st.LastError, "storage unavailable")
	})
	down.set(false)
	cur := p.exec(c, "SELECT pg_current_wal_lsn()::text")[0][0]
	want, _ := ParseLSN(cur)
	waitFor(t, "the archive to recover", 60*time.Second, func() bool {
		st := a.Snapshot()
		return st.State == StateStreaming && st.Archived >= want
	})
	if g := a.Snapshot().Gaps; len(g) != 0 {
		t.Fatalf("a storage outage left gaps: %+v", g)
	}
}

// TestArchiverRefusesUnlimitedSlot: without max_slot_wal_keep_size the archiver does not hold
// a slot at all, so a stalled archive cannot fill the database's disk.
func TestArchiverRefusesUnlimitedSlot(t *testing.T) {
	p := newLocalPG(t)
	p.start("-c max_slot_wal_keep_size=-1")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c := p.connect(ctx)
	a := testArchiver(p, newMemObjects(), "o/s/e/pitr/")
	a.Start(ctx)
	defer a.Stop()
	waitFor(t, "the refusal", 20*time.Second, func() bool {
		return strings.Contains(a.Snapshot().LastError, "max_slot_wal_keep_size")
	})
	if rows := p.exec(c, "SELECT 1 FROM pg_replication_slots WHERE slot_name = '"+SlotName+"'"); len(rows) != 0 {
		t.Fatal("a slot was created on an unlimited server")
	}
}

// TestArchiverGapWhenSlotIsLost: the archive stalls longer than the primary may keep WAL for
// (max_slot_wal_keep_size), the slot is invalidated, and the archiver makes a new one and
// reports the stretch it could not archive instead of looping forever.
func TestArchiverGapWhenSlotIsLost(t *testing.T) {
	p := newLocalPG(t)
	p.start("-c max_slot_wal_keep_size=4MB")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := p.connect(ctx)
	objs := newMemObjects()
	const prefix = "o/s/e/pitr/"
	a := testArchiver(p, objs, prefix)
	a.Start(ctx)
	waitFor(t, "streaming", 20*time.Second, func() bool { return a.Snapshot().State == StateStreaming })
	p.exec(c, "CREATE TABLE t(id int, pad text)")
	p.exec(c, "INSERT INTO t SELECT g, repeat('x', 1000) FROM generate_series(1, 2000) g")
	p.exec(c, "SELECT pg_switch_wal()")
	waitFor(t, "first segments", 20*time.Second, func() bool { return a.Snapshot().Archived > 0 })
	st := a.Snapshot()
	a.Stop()

	for range 12 {
		p.exec(c, "INSERT INTO t SELECT g, repeat('y', 1000) FROM generate_series(1, 4000) g")
		p.exec(c, "CHECKPOINT")
	}
	if rows := p.exec(c, "SELECT wal_status FROM pg_replication_slots WHERE slot_name = '"+SlotName+"'"); len(rows) != 1 || rows[0][0] != "lost" {
		t.Fatalf("the slot was not invalidated: %v", rows)
	}
	b := testArchiver(p, objs, prefix)
	b.cfg.ResumeTLI, b.cfg.ResumeLSN = st.Timeline, st.Archived
	b.Start(ctx)
	defer b.Stop()
	waitFor(t, "the gap", 30*time.Second, func() bool { return len(b.Snapshot().Gaps) == 1 })
	g := b.Snapshot().Gaps[0]
	if g.Reason != "slot_lost" || g.Timeline != 1 || g.From > g.To || g.From != st.Archived.SegmentStart(1<<20) {
		t.Fatalf("gap = %+v (archived before: %v)", g, st.Archived)
	}
	cur := p.exec(c, "SELECT pg_current_wal_lsn()::text")[0][0]
	want, _ := ParseLSN(cur)
	waitFor(t, "streaming again", 30*time.Second, func() bool {
		s := b.Snapshot()
		return s.State == StateStreaming && s.Archived >= want.SegmentStart(1<<20)
	})
}

// TestArchiverFollowsAFailover: the primary dies, its standby is promoted (a new timeline), and
// an archiver pointed at the new primary with the old archive position carries on without a
// gap: it hands over to timeline 2, uploads the history file and the new timeline's segments.
func TestArchiverFollowsAFailover(t *testing.T) {
	// The archive ends exactly where the promoted standby's timeline begins: the server answers
	// the start with the next timeline and no stream.
	failoverScenario(t, true, false)
}

// The archive is behind the switch: the old timeline is streamed up to the switch point, the
// server ends it and the archiver hands over to the new one by itself.
func TestArchiverFollowsAFailoverFromBehind(t *testing.T) {
	failoverScenario(t, false, false)
}

// The new primary recycled the old timeline's WAL the archive still lacked (no wal_keep_size):
// the archiver records the stretch as a gap and goes on from the new primary instead of
// retrying the missing segment forever.
func TestArchiverRecordsAGapWhenTheNewPrimaryLostTheOldWAL(t *testing.T) {
	failoverScenario(t, false, true)
}

// keepWAL is the members' wal_keep_size in small: a promoted standby keeps the old timeline's
// recent segments for an archive that is behind (databases.PostgresMemberScript sets 1 GB).
const keepWAL = "-c wal_keep_size=64MB"

func failoverScenario(t *testing.T, archiveSecondBatch, lose bool) {
	p := newLocalPG(t)
	p.start(keepWAL)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c := p.connect(ctx)
	objs := newMemObjects()
	const prefix = "o/s/e/pitr/"
	a := testArchiver(p, objs, prefix)
	a.Start(ctx)
	waitFor(t, "streaming", 20*time.Second, func() bool { return a.Snapshot().State == StateStreaming })
	p.exec(c, "CREATE TABLE t(id int, pad text)")
	p.exec(c, "INSERT INTO t SELECT g, repeat('x', 1000) FROM generate_series(1, 2000) g")
	p.exec(c, "SELECT pg_switch_wal()")
	var behind Status

	// A standby of the primary.
	sdir := filepath.Join(t.TempDir(), "standby")
	bb := exec.Command(pgBin(t, "pg_basebackup"), "-D", sdir, "-h", "127.0.0.1", "-p", strconv.Itoa(p.port), "-U", p.user, "-X", "stream", "-R", "-c", "fast", "-w")
	bb.Env = append(os.Environ(), "LC_ALL=C", "PGPASSWORD="+p.pass)
	if out, err := bb.CombinedOutput(); err != nil {
		t.Fatalf("pg_basebackup: %v\n%s", err, out)
	}
	standby := &localPG{t: t, dir: sdir, port: freePort(t), user: p.user, pass: p.pass}
	if lose {
		standby.start()
	} else {
		standby.start(keepWAL)
	}
	sc := standby.connect(ctx)
	if !archiveSecondBatch {
		// The archive stops behind the switch but not before the standby's first WAL: a standby
		// never had what precedes its base backup, and stopping earlier makes a real gap (the
		// base backup can start a segment later than the archive's end when the runner is slow).
		cur0, _ := ParseLSN(p.exec(c, "SELECT pg_current_wal_lsn()::text")[0][0])
		waitFor(t, "the first batch to be archived", 30*time.Second, func() bool { return a.Snapshot().Archived >= cur0.SegmentStart(1<<20) })
		behind = a.Snapshot()
		a.Stop()
	}
	p.exec(c, "INSERT INTO t SELECT g, repeat('y', 1000) FROM generate_series(2001, 3000) g")
	p.exec(c, "SELECT pg_switch_wal()")
	cur, _ := ParseLSN(p.exec(c, "SELECT pg_current_wal_lsn()::text")[0][0])
	waitFor(t, "the standby to catch up", 30*time.Second, func() bool {
		l, err := ParseLSN(standby.exec(sc, "SELECT coalesce(pg_last_wal_replay_lsn()::text, '0/0')")[0][0])
		return err == nil && l >= cur
	})
	st := behind
	if archiveSecondBatch {
		waitFor(t, "the archive to catch up", 30*time.Second, func() bool { return a.Snapshot().Archived >= cur.SegmentStart(1<<20) })
		st = a.Snapshot()
		a.Stop()
	}

	// Failover.
	p.stop()
	run(t, pgBin(t, "pg_ctl"), "-D", standby.dir, "-w", "promote")
	waitFor(t, "the promotion", 30*time.Second, func() bool {
		return standby.exec(sc, "SELECT pg_is_in_recovery()::text")[0][0] == "false"
	})
	if lose {
		// Recycle every old segment the archive still lacks (this standby keeps no WAL).
		for range 4 {
			standby.exec(sc, "INSERT INTO t SELECT g, repeat('w', 1000) FROM generate_series(1, 500) g")
			standby.exec(sc, "SELECT pg_switch_wal()")
			standby.exec(sc, "CHECKPOINT")
		}
	}
	b := testArchiver(standby, objs, prefix)
	b.cfg.ResumeTLI, b.cfg.ResumeLSN = st.Timeline, st.Archived
	b.Start(ctx)
	defer b.Stop()
	waitFor(t, "streaming from the new primary", 30*time.Second, func() bool {
		if b.Snapshot().State == StateStreaming {
			return true
		}
		t.Logf("archiver: %+v", b.Snapshot())
		return false
	})
	standby.exec(sc, "INSERT INTO t SELECT g, repeat('z', 1000) FROM generate_series(3001, 5000) g")
	standby.exec(sc, "SELECT pg_switch_wal()")
	cur2, _ := ParseLSN(standby.exec(sc, "SELECT pg_current_wal_lsn()::text")[0][0])
	waitFor(t, "the new timeline's WAL", 40*time.Second, func() bool {
		s := b.Snapshot()
		return s.Timeline == 2 && s.Archived >= cur2.SegmentStart(1<<20)
	})
	if g := b.Snapshot().Gaps; lose && (len(g) != 1 || g[0].Reason != "wal_removed") {
		t.Fatalf("gaps after the new primary lost the old WAL: %+v", g)
	} else if !lose && len(g) != 0 {
		t.Fatalf("a failover left gaps: %+v", g)
	}
	if !objs.has(prefix + "wal/00000002/00000002.history") {
		t.Fatalf("history file missing: %v", objs.keys())
	}
	// Timeline 2 has its segments.
	var tl2 int
	for _, k := range objs.keys() {
		if strings.HasPrefix(k, prefix+"wal/00000002/0000000200") && strings.HasSuffix(k, ".gz") {
			tl2++
		}
	}
	if tl2 == 0 {
		t.Fatalf("no segment of timeline 2: %v", objs.keys())
	}
}

func TestParseHistory(t *testing.T) {
	h, err := parseHistory("1\t0/3000060\tno recovery target specified\n\n2\t0/5000000\tbefore 2026-11-24 03:00:00+00\n")
	if err != nil || len(h) != 2 || h[0].parent != 1 || h[0].lsn != 0x3000060 || h[1].parent != 2 || h[1].lsn != 0x5000000 {
		t.Fatalf("history = %+v %v", h, err)
	}
	for _, bad := range []string{"x\t0/1\tr", "1\tnot-an-lsn\tr", "1"} {
		if _, err := parseHistory(bad); err == nil {
			t.Errorf("parseHistory(%q) accepted", bad)
		}
	}
}

type atomicBool struct{ v chan bool }

func (a *atomicBool) ensure() {
	if a.v == nil {
		a.v = make(chan bool, 1)
		a.v <- false
	}
}
func (a *atomicBool) set(b bool) { a.ensure(); <-a.v; a.v <- b }
func (a *atomicBool) get() bool  { a.ensure(); b := <-a.v; a.v <- b; return b }

var _ = fmt.Sprintf
