// Package pitr is the agent side of PostgreSQL point-in-time recovery: a WAL archiver that
// follows a database primary over the replication protocol and uploads its segments to object
// storage, physical base backups, and restoring a base backup plus WAL into a new volume.
//
// Nothing here runs in the tenant container and no storage credential ever enters it: the
// archiver speaks the replication protocol to the container's backend port binding (the
// address the agent finds on the managed container itself), exactly like the database browser
// does for queries. The one thing that runs inside the container is pg_basebackup, as an argv
// slice through the engine's exec API, with the database password in its environment.
package pitr

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
)

// SlotName is the physical replication slot the archiver holds on the primary.
const SlotName = "berth_pitr"

// pgEpoch is the zero of PostgreSQL's replication timestamps.
var pgEpoch = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// Archiver states.
const (
	StateStarting  = "starting"
	StateStreaming = "streaming"
	StateRetrying  = "retrying"
	StateStopped   = "stopped"
)

// ArchiverConfig is what one archiver needs; the secrets stay in memory.
type ArchiverConfig struct {
	// Addr resolves the primary's host:port. It is called for every session, so a restarted
	// container with a new port binding is found again.
	Addr     func(ctx context.Context) (string, error)
	User     string
	Password string
	Database string // the database heartbeats connect to ("" = postgres)
	Objects  Objects
	Prefix   string // ends with "/"; WAL goes to Prefix + "wal/<timeline>/"
	// Resume is where the panel last saw the archive end (zero: none).
	ResumeTLI uint32
	ResumeLSN LSN

	PartialEvery   time.Duration // the unfinished segment is uploaded this often (default 60 s)
	HeartbeatEvery time.Duration // default 30 s
	// Dial replaces the network dialer (tests).
	Dial pgconn.DialFunc
	// Scrub removes secrets from an error before it is kept or logged.
	Scrub func(string) string
	Log   *slog.Logger
	Now   func() time.Time
	// Encryption, when non-nil, encrypts uploaded WAL segments and timeline history files.
	Encryption *EncConfig
}

// Gap is a stretch of WAL the archive does not have.
type Gap struct {
	Timeline int32
	From, To LSN
	FromAt   time.Time
	ToAt     time.Time
	Reason   string // slot_lost | wal_removed
}

// Status is a snapshot of an archiver.
type Status struct {
	State            string
	Timeline         uint32
	Archived         LSN
	Server           LSN
	RecoverableUntil time.Time
	Gaps             []Gap
	LastError        string
	SlotWALStatus    string
	UploadedBytes    int64
	MaxSlotKeepMB    int
}

type beat struct {
	lsn LSN
	at  time.Time
}

// Archiver follows one primary. Start it once; Stop ends it.
type Archiver struct {
	cfg ArchiverConfig

	mu     sync.Mutex
	st     Status
	cancel context.CancelFunc
	done   chan struct{}

	// last is where this process archived to; it wins over the panel's hint.
	lastTLI  uint32
	lastLSN  LSN
	lastAt   time.Time
	beats    []beat
	segSize  uint64
	pending  *Gap // set when the primary no longer has the WAL after the archive's end
	lostSlot bool // the primary invalidated the slot (kept until the gap is recorded)
	seq      int  // counts archived positions, to tell a session that moved from one that did not
}

// NewArchiver builds an archiver that is not running yet.
func NewArchiver(cfg ArchiverConfig) *Archiver {
	if cfg.PartialEvery <= 0 {
		cfg.PartialEvery = time.Minute
	}
	if cfg.HeartbeatEvery <= 0 {
		cfg.HeartbeatEvery = 30 * time.Second
	}
	if cfg.Scrub == nil {
		cfg.Scrub = func(s string) string { return s }
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	a := &Archiver{cfg: cfg}
	a.st.State = StateStopped
	return a
}

// Start runs the archiver until Stop or ctx ends.
func (a *Archiver) Start(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	a.cancel, a.done = cancel, make(chan struct{})
	a.st.State = StateStarting
	done := a.done
	a.mu.Unlock()
	go func() {
		defer close(done)
		a.run(ctx)
	}()
}

// Stop ends the archiver and waits for it.
func (a *Archiver) Stop() {
	a.mu.Lock()
	cancel, done := a.cancel, a.done
	a.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
	a.cfg.Encryption.Clear()
	a.mu.Lock()
	a.st.State = StateStopped
	a.mu.Unlock()
}

// Snapshot is the current status.
func (a *Archiver) Snapshot() Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.st
	st.Gaps = append([]Gap(nil), a.st.Gaps...)
	return st
}

// Alive reports whether the run loop is still going.
func (a *Archiver) Alive() bool {
	a.mu.Lock()
	done := a.done
	a.mu.Unlock()
	if done == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

func (a *Archiver) update(f func(*Status)) {
	a.mu.Lock()
	f(&a.st)
	a.mu.Unlock()
}

func (a *Archiver) fail(err error) {
	msg := a.cfg.Scrub(err.Error())
	if len(msg) > 500 {
		msg = msg[:500] + "..."
	}
	a.update(func(s *Status) { s.State, s.LastError = StateRetrying, msg })
}

// run reconnects with a growing pause until ctx ends.
func (a *Archiver) run(ctx context.Context) {
	pause := 2 * time.Second
	for ctx.Err() == nil {
		started := a.cfg.Now()
		err := a.session(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			a.fail(err)
			a.cfg.Log.Warn("WAL archiver session ended", "err", a.cfg.Scrub(err.Error()))
		}
		// A session that streamed for a while starts the backoff over.
		if a.cfg.Now().Sub(started) > time.Minute {
			pause = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		pause = min(pause*2, time.Minute)
	}
}

func (a *Archiver) connect(ctx context.Context, replication bool) (*pgconn.PgConn, error) {
	addr, err := a.cfg.Addr(ctx)
	if err != nil {
		return nil, err
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return nil, err
	}
	cfg, err := pgconn.ParseConfig("")
	if err != nil {
		return nil, err
	}
	cfg.Host, cfg.Port = host, uint16(n)
	cfg.User, cfg.Password = a.cfg.User, a.cfg.Password
	cfg.Database = "postgres"
	if !replication && a.cfg.Database != "" {
		cfg.Database = a.cfg.Database
	}
	// The agent's own PG* environment must not change how a managed connection behaves
	// (the same neutralisation as the database browser's).
	cfg.TLSConfig, cfg.Fallbacks = nil, nil
	cfg.ValidateConnect, cfg.AfterConnect = nil, nil
	cfg.KerberosSrvName, cfg.KerberosSpn = "", ""
	cfg.ChannelBinding = "disable"
	cfg.MinProtocolVersion, cfg.MaxProtocolVersion = "3.0", "3.0"
	cfg.RequireAuth = ""
	cfg.SSLCertMode = "disable"
	cfg.SSLNegotiation = ""
	cfg.ConnectTimeout = 10 * time.Second
	cfg.RuntimeParams = map[string]string{"application_name": "berth-pitr"}
	if replication {
		cfg.RuntimeParams["replication"] = "true"
	} else {
		cfg.RuntimeParams["statement_timeout"] = "30000"
	}
	if a.cfg.Dial != nil {
		cfg.DialFunc = a.cfg.Dial
	} else {
		cfg.DialFunc = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	return pgconn.ConnectConfig(ctx, cfg)
}

func closeConn(c *pgconn.PgConn) {
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = c.Conn().Close()
	_ = c.Close(ctx)
}

// query runs one simple-protocol statement and returns its rows as text ("" for NULL).
func query(ctx context.Context, c *pgconn.PgConn, sql string) ([][]string, error) {
	res, err := c.Exec(ctx, sql).ReadAll()
	if err != nil {
		return nil, err
	}
	var out [][]string
	for _, r := range res {
		if r.Err != nil {
			return nil, r.Err
		}
		for _, row := range r.Rows {
			cols := make([]string, len(row))
			for i, v := range row {
				cols[i] = string(v)
			}
			out = append(out, cols)
		}
	}
	return out, nil
}

// parseSize reads a PostgreSQL size setting in MB: "4GB", "4096MB", "-1".
func parseSizeMB(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "-1" {
		return -1, nil
	}
	units := []struct {
		suffix string
		mb     float64
	}{{"TB", 1 << 20}, {"GB", 1 << 10}, {"MB", 1}, {"kB", 1.0 / 1024}, {"B", 1.0 / (1 << 20)}}
	for _, u := range units {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
			if err != nil {
				return 0, fmt.Errorf("invalid size %q", s)
			}
			return int(v * u.mb), nil
		}
	}
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		return int(v), nil // a bare number is in the setting's own unit, MB
	}
	return 0, fmt.Errorf("invalid size %q", s)
}

func parseSegSize(s string) (uint64, error) {
	mb, err := parseSizeMB(s)
	if err != nil || mb <= 0 || mb > 1024 {
		return 0, fmt.Errorf("unexpected wal_segment_size %q", s)
	}
	return uint64(mb) << 20, nil
}

// session is one connection to the primary: set up the slot, pick where to start, stream.
func (a *Archiver) session(ctx context.Context) error {
	a.update(func(s *Status) { s.State = StateStarting })
	rc, err := a.connect(ctx, true)
	if err != nil {
		return fmt.Errorf("connect to the database: %w", err)
	}
	defer closeConn(rc)
	cc, err := a.connect(ctx, false)
	if err != nil {
		return fmt.Errorf("connect to the database: %w", err)
	}
	defer closeConn(cc)

	rows, err := query(ctx, rc, "IDENTIFY_SYSTEM")
	if err != nil || len(rows) != 1 || len(rows[0]) < 3 {
		return fmt.Errorf("IDENTIFY_SYSTEM: %w", orUnexpected(err))
	}
	tli64, err := strconv.ParseUint(rows[0][1], 10, 32)
	if err != nil {
		return fmt.Errorf("IDENTIFY_SYSTEM timeline: %w", err)
	}
	serverTLI := uint32(tli64)
	serverPos, err := ParseLSN(rows[0][2])
	if err != nil {
		return err
	}
	if rows, err = query(ctx, rc, "SHOW wal_segment_size"); err != nil || len(rows) != 1 {
		return fmt.Errorf("SHOW wal_segment_size: %w", orUnexpected(err))
	}
	segSize, err := parseSegSize(rows[0][0])
	if err != nil {
		return err
	}
	a.segSize = segSize
	if rows, err = query(ctx, rc, "SHOW max_slot_wal_keep_size"); err != nil || len(rows) != 1 {
		return fmt.Errorf("SHOW max_slot_wal_keep_size: %w", orUnexpected(err))
	}
	keepMB, err := parseSizeMB(rows[0][0])
	if err != nil {
		return err
	}
	a.update(func(s *Status) { s.MaxSlotKeepMB = keepMB; s.Timeline = serverTLI; s.Server = serverPos })

	// A replication slot with no limit would let a stalled archive fill the primary's disk.
	slot, err := a.slotState(ctx, cc)
	if err != nil {
		return err
	}
	if keepMB == -1 {
		return errors.New("the database runs with max_slot_wal_keep_size = -1 (unlimited), so a stalled archive could fill its disk: deploy the database again so the setting applies")
	}

	if slot.exists && slot.walStatus == "lost" {
		if _, err := query(ctx, rc, "DROP_REPLICATION_SLOT "+SlotName+" WAIT"); err != nil {
			return fmt.Errorf("drop the lost replication slot: %w", err)
		}
		slot = slotInfo{}
		a.mu.Lock()
		a.lostSlot = true
		a.mu.Unlock()
	}
	// The last session found the primary no longer has the WAL after the archive's end (a
	// failover onto a server that never had it, an invalidated slot): start over from a new
	// slot and keep the stretch in between as a gap.
	pending := a.takePending()
	if pending != nil && slot.exists {
		if _, err := query(ctx, rc, "DROP_REPLICATION_SLOT "+SlotName+" WAIT"); err != nil && !slot.dropped(err) {
			return fmt.Errorf("drop the replication slot: %w", err)
		}
		slot = slotInfo{}
	}
	var slotPoint LSN // where a slot made now reserves WAL
	if !slot.exists {
		if slotPoint, err = a.createSlot(ctx, rc, cc, serverPos); err != nil {
			return err
		}
	} else {
		slotPoint = slot.restart
		if slotPoint == 0 {
			slotPoint = serverPos
		}
	}
	a.update(func(s *Status) { s.SlotWALStatus = slot.walStatus })

	tli, start, resumed := serverTLI, slotPoint.SegmentStart(segSize), false
	if pending != nil {
		a.recordGap(Gap{Timeline: pending.Timeline, From: pending.From, To: start, FromAt: pending.FromAt, ToAt: a.cfg.Now(), Reason: pending.Reason})
		a.mu.Lock()
		a.lastLSN, a.lastTLI, a.cfg.ResumeLSN, a.cfg.ResumeTLI, a.beats = 0, 0, 0, 0, nil
		a.mu.Unlock()
	} else if t, l := a.resumePoint(); l != 0 {
		// The stored position can be older than the slot's: the slot only advances on what was
		// uploaded (the standby status carries lastLSN, set after the upload), so everything
		// before restart_lsn is in the bucket and the primary may already have recycled it.
		// Starting at the stale position would then fail as "already removed" and record a
		// gap that is not one. Only on the server's own timeline: restart_lsn says nothing
		// about an earlier one.
		if slot.exists && t == serverTLI && slot.restart > l {
			l = slot.restart
		}
		tli, start, resumed = t, l.SegmentStart(segSize), true
		// After a failover the server is on a later timeline. If the archive ran past the point
		// where the new timeline forked off (WAL the new primary never had), follow the new
		// timeline from its fork instead.
		if t != serverTLI {
			nt, nl, err := a.followTimeline(ctx, rc, serverTLI, t, l, segSize)
			if err != nil {
				return err
			}
			tli, start = nt, nl
		}
	}
	seq := a.progressSeq()
	// The history file first: once streaming starts the connection only speaks WAL.
	err = a.uploadHistory(ctx, rc, serverTLI)
	if err == nil {
		tli, start, err = a.startFollowing(ctx, rc, tli, start, segSize)
	}
	if err == nil {
		a.update(func(s *Status) { s.State, s.LastError = StateStreaming, "" })
		err = a.stream(ctx, rc, cc, tli, start)
	}
	if err != nil && resumed && isWALGone(err) && a.progressSeq() == seq {
		reason := "wal_removed"
		a.mu.Lock()
		if a.lostSlot || slot.walStatus == "lost" {
			reason = "slot_lost"
		}
		a.lostSlot = false
		a.pending = &Gap{Timeline: int32(tli), From: start, FromAt: a.lastAt, Reason: reason}
		a.mu.Unlock()
	}
	return err
}

// timelineSwitch is one line of a history file: timeline parent ended at lsn.
type timelineSwitch struct {
	parent uint32
	lsn    LSN
}

// parseHistory reads a timeline history file ("<parent tli>\t<switch LSN>\t<reason>" lines).
func parseHistory(s string) ([]timelineSwitch, error) {
	var out []timelineSwitch
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			return nil, fmt.Errorf("malformed timeline history line %q", line)
		}
		p, err := strconv.ParseUint(f[0], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("malformed timeline history line %q", line)
		}
		l, err := ParseLSN(f[1])
		if err != nil {
			return nil, err
		}
		out = append(out, timelineSwitch{parent: uint32(p), lsn: l})
	}
	return out, nil
}

// followTimeline finds where to stream from when the archive's end (tli, lsn) is on an earlier
// timeline than the server's. Streaming the old timeline up to its switch point works on the
// new primary and the stream hands over by itself; but an archive that ran past the switch
// point holds WAL the new timeline does not have, and streaming that position is refused. Then
// the archive continues on the child timeline from the start of the segment the switch is in.
func (a *Archiver) followTimeline(ctx context.Context, rc *pgconn.PgConn, serverTLI, tli uint32, lsn LSN, segSize uint64) (uint32, LSN, error) {
	rows, err := query(ctx, rc, fmt.Sprintf("TIMELINE_HISTORY %d", serverTLI))
	if err != nil || len(rows) != 1 || len(rows[0]) < 2 {
		return 0, 0, fmt.Errorf("TIMELINE_HISTORY: %w", orUnexpected(err))
	}
	hist, err := parseHistory(rows[0][1])
	if err != nil {
		return 0, 0, err
	}
	start := lsn.SegmentStart(segSize)
	for tli != serverTLI {
		i := slices.IndexFunc(hist, func(h timelineSwitch) bool { return h.parent == tli })
		if i < 0 {
			// The server's history does not contain the archive's timeline: another lineage.
			// The ordinary start fails and is recorded as a gap.
			return tli, start, nil
		}
		if lsn <= hist[i].lsn {
			return tli, start, nil
		}
		child := serverTLI
		if i+1 < len(hist) {
			child = hist[i+1].parent
		}
		tli, lsn = child, hist[i].lsn
		start = lsn.SegmentStart(segSize)
	}
	return tli, start, nil
}

func (a *Archiver) takePending() *Gap {
	a.mu.Lock()
	defer a.mu.Unlock()
	g := a.pending
	a.pending = nil
	return g
}

func (a *Archiver) progressSeq() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.seq
}

func orUnexpected(err error) error {
	if err != nil {
		return err
	}
	return errors.New("unexpected answer")
}

// isWALGone recognises the walsender refusing a start position whose segment was recycled.
func isWALGone(err error) bool {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		if pe.Code == "58P01" || strings.Contains(pe.Message, "has already been removed") || strings.Contains(pe.Message, "can no longer get") ||
			strings.Contains(pe.Message, "invalidated") {
			return true
		}
	}
	return false
}

type slotInfo struct {
	exists    bool
	walStatus string
	restart   LSN
}

// dropped reports an error that only says the slot is already gone.
func (slotInfo) dropped(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "42704"
}

func (a *Archiver) slotState(ctx context.Context, cc *pgconn.PgConn) (slotInfo, error) {
	rows, err := query(ctx, cc, "SELECT wal_status, restart_lsn::text FROM pg_replication_slots WHERE slot_name = '"+SlotName+"'")
	if err != nil {
		return slotInfo{}, fmt.Errorf("read the replication slot: %w", err)
	}
	if len(rows) == 0 {
		return slotInfo{}, nil
	}
	si := slotInfo{exists: true, walStatus: rows[0][0]}
	if rows[0][1] != "" {
		if si.restart, err = ParseLSN(rows[0][1]); err != nil {
			return slotInfo{}, err
		}
	}
	return si, nil
}

// createSlot makes the slot and returns where it reserves WAL from: its restart_lsn, which
// is the position the archive must start at (the command's own answer is 0/0 for a physical
// slot).
func (a *Archiver) createSlot(ctx context.Context, rc, cc *pgconn.PgConn, fallback LSN) (LSN, error) {
	if _, err := query(ctx, rc, "CREATE_REPLICATION_SLOT "+SlotName+" PHYSICAL (RESERVE_WAL)"); err != nil {
		return 0, fmt.Errorf("create the replication slot: %w", err)
	}
	si, err := a.slotState(ctx, cc)
	if err != nil {
		return 0, err
	}
	if si.restart == 0 {
		return fallback, nil
	}
	return si.restart, nil
}

func (a *Archiver) resumePoint() (uint32, LSN) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lastLSN != 0 {
		return a.lastTLI, a.lastLSN
	}
	if a.cfg.ResumeLSN != 0 && a.cfg.ResumeTLI != 0 {
		return a.cfg.ResumeTLI, a.cfg.ResumeLSN
	}
	return 0, 0
}

func (a *Archiver) recordGap(g Gap) {
	a.update(func(s *Status) { s.Gaps = append(s.Gaps, g) })
	a.cfg.Log.Warn("WAL archive gap", "timeline", g.Timeline, "from", g.From.String(), "to", g.To.String(), "reason", g.Reason)
}

// timelineEnd is the server saying the timeline requested ended at (or before) the position
// asked for: streaming it has nothing to send, and the next timeline starts at lsn.
type timelineEnd struct {
	tli uint32
	lsn LSN
}

// startFollowing is START_REPLICATION that hops over timelines that ended already: an archive
// that ends exactly at a promotion point gets an answer with the next timeline and no stream.
// It returns the timeline and start the stream really runs from.
func (a *Archiver) startFollowing(ctx context.Context, rc *pgconn.PgConn, tli uint32, start LSN, segSize uint64) (uint32, LSN, error) {
	for range 32 {
		end, err := a.startReplication(ctx, rc, tli, start)
		if err != nil {
			return tli, start, err
		}
		if end == nil {
			return tli, start, nil
		}
		// Continue on the next timeline from the start of the segment the switch is in (the new
		// timeline's copy of that segment has the WAL before the switch too).
		tli, start = end.tli, end.lsn.SegmentStart(segSize)
		if err := a.uploadHistory(ctx, rc, tli); err != nil {
			return tli, start, err
		}
	}
	return tli, start, errors.New("too many timeline switches")
}

func (a *Archiver) startReplication(ctx context.Context, rc *pgconn.PgConn, tli uint32, start LSN) (*timelineEnd, error) {
	sql := fmt.Sprintf("START_REPLICATION SLOT %s PHYSICAL %s TIMELINE %d", SlotName, start, tli)
	rc.Frontend().SendQuery(&pgproto3.Query{String: sql})
	if err := rc.Frontend().Flush(); err != nil {
		return nil, err
	}
	var row []string
	ended := false
	for {
		msg, err := rc.ReceiveMessage(ctx)
		if err != nil {
			return nil, err
		}
		switch m := msg.(type) {
		case *pgproto3.NoticeResponse, *pgproto3.ParameterStatus:
		case *pgproto3.RowDescription, *pgproto3.CommandComplete:
			ended = true
		case *pgproto3.DataRow:
			ended = true
			row = nil
			for _, v := range m.Values {
				row = append(row, string(v))
			}
		case *pgproto3.ReadyForQuery:
			if !ended || len(row) < 2 {
				return nil, errors.New("unexpected end of START_REPLICATION")
			}
			t, err := strconv.ParseUint(row[0], 10, 32)
			if err != nil {
				return nil, err
			}
			l, err := ParseLSN(row[1])
			if err != nil {
				return nil, err
			}
			return &timelineEnd{tli: uint32(t), lsn: l}, nil
		case *pgproto3.ErrorResponse:
			// Drain to ReadyForQuery so the connection stays usable for a retry.
			err := pgconn.ErrorResponseToPgError(m)
			for {
				next, rerr := rc.ReceiveMessage(ctx)
				if rerr != nil {
					return nil, err
				}
				if _, ok := next.(*pgproto3.ReadyForQuery); ok {
					return nil, err
				}
			}
		case *pgproto3.CopyBothResponse:
			return nil, nil
		default:
			return nil, fmt.Errorf("unexpected %T after START_REPLICATION", msg)
		}
	}
}

// uploadHistory stores the history file of a timeline above 1 (restores need it to follow a
// promotion).
func (a *Archiver) uploadHistory(ctx context.Context, rc *pgconn.PgConn, tli uint32) error {
	if tli <= 1 {
		return nil
	}
	rows, err := query(ctx, rc, fmt.Sprintf("TIMELINE_HISTORY %d", tli))
	if err != nil || len(rows) != 1 || len(rows[0]) < 2 {
		return fmt.Errorf("TIMELINE_HISTORY: %w", orUnexpected(err))
	}
	key := a.cfg.Prefix + "wal/" + fmt.Sprintf("%08X", tli) + "/" + HistoryFileName(tli)
	if a.cfg.Encryption != nil {
		key += ".enc"
	}
	uctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return putRawEnc(uctx, a.cfg.Objects, key, a.cfg.Encryption, []byte(rows[0][1]))
}

func (a *Archiver) segKey(tli uint32, segno uint64, partial bool) string {
	name := WALFileName(tli, segno, a.segSize)
	suffix := ".gz"
	if partial {
		suffix = ".partial.gz"
	}
	if a.cfg.Encryption != nil {
		suffix += ".enc"
	}
	return a.cfg.Prefix + "wal/" + fmt.Sprintf("%08X", tli) + "/" + name + suffix
}

// stream follows the WAL from start, across a timeline switch if the server ends the
// timeline, until the connection or an upload fails.
func (a *Archiver) stream(ctx context.Context, rc, cc *pgconn.PgConn, tli uint32, start LSN) error {
	for {
		next, nextStart, err := a.leg(ctx, rc, cc, tli, start)
		if err != nil {
			return err
		}
		// The timeline ended: archive its last, shorter segment, then follow the next one from
		// the start of the segment the switch is in (the new timeline's copy of that segment
		// holds the WAL before the switch too, which a restore reads).
		tli, start = next, nextStart.SegmentStart(a.segSize)
		if err := a.uploadHistory(ctx, rc, tli); err != nil {
			return err
		}
		if tli, start, err = a.startFollowing(ctx, rc, tli, start, a.segSize); err != nil {
			return fmt.Errorf("START_REPLICATION on timeline %d: %w", tli, err)
		}
		a.update(func(s *Status) { s.Timeline = tli })
	}
}

// walUploadWorkers bounds concurrent 16 MiB WAL segment compress+encrypt+upload jobs so
// receiving WAL from PostgreSQL never stalls behind S3 upload latency.
const walUploadWorkers = 4

// leg streams one timeline. It returns the next timeline and its start when the server ends
// this one; any other end is an error.
func (a *Archiver) leg(ctx context.Context, rc, cc *pgconn.PgConn, tli uint32, start LSN) (uint32, LSN, error) {
	seg, err := newSegmenter(tli, start, a.segSize)
	if err != nil {
		return 0, 0, err
	}
	a.mu.Lock()
	if a.lastLSN == 0 || a.lastTLI != tli || a.lastLSN < start {
		a.lastTLI, a.lastLSN = tli, start
	}
	a.mu.Unlock()

	legCtx, legCancel := context.WithCancel(ctx)
	defer legCancel()

	type segJob struct {
		segno         uint64
		data          []byte
		removePartial bool
		firstSeg      bool
	}
	jobs := make(chan segJob, walUploadWorkers)
	advancedCh := make(chan struct{}, 1)
	var (
		orderMu    sync.Mutex
		nextSegno  = start.SegNo(a.segSize)
		doneSegs   = make(map[uint64]int64)
		uploadErr  error
		inflight   int
		inflightCv = sync.NewCond(&orderMu)
		wg         sync.WaitGroup
	)
	getUploadErr := func() error {
		orderMu.Lock()
		err := uploadErr
		orderMu.Unlock()
		return err
	}
	recordUploadErr := func(err error) {
		orderMu.Lock()
		if uploadErr == nil {
			uploadErr = err
			legCancel()
		}
		orderMu.Unlock()
	}
	for range walUploadWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				uctx, cancel := context.WithTimeout(legCtx, 5*time.Minute)
				n, err := putGzipEnc(uctx, a.cfg.Objects, a.segKey(tli, j.segno, false), a.cfg.Encryption, j.data)
				if err == nil && j.removePartial {
					// The unfinished copy is superseded; a failed delete only leaves a small object.
					// If encryption was enabled mid-segment (across archiver restart), also clear any
					// unencrypted partial copy on the first segment.
					partialKey := a.segKey(tli, j.segno, true)
					_ = a.cfg.Objects.Remove(uctx, partialKey)
					if j.firstSeg {
						if plainPartial, hadEnc := strings.CutSuffix(partialKey, ".enc"); hadEnc {
							_ = a.cfg.Objects.Remove(uctx, plainPartial)
						}
					}
				}
				cancel()
				if err != nil {
					recordUploadErr(fmt.Errorf("upload WAL segment: %w", err))
				} else {
					orderMu.Lock()
					doneSegs[j.segno] = n
					advanced := false
					for {
						sz, ok := doneSegs[nextSegno]
						if !ok {
							break
						}
						delete(doneSegs, nextSegno)
						a.archived(tli, SegLSN(nextSegno+1, a.segSize), sz)
						nextSegno++
						advanced = true
					}
					orderMu.Unlock()
					if advanced {
						select {
						case advancedCh <- struct{}{}:
						default:
						}
					}
				}
				orderMu.Lock()
				inflight--
				if inflight == 0 {
					inflightCv.Broadcast()
				}
				orderMu.Unlock()
			}
		}()
	}
	defer func() {
		legCancel()
		close(jobs)
		wg.Wait()
	}()

	waitInflight := func() error {
		orderMu.Lock()
		for inflight > 0 {
			inflightCv.Wait()
		}
		err := uploadErr
		orderMu.Unlock()
		return err
	}

	var (
		lastStatus = a.cfg.Now()
		lastPart   = a.cfg.Now()
		lastBeat   time.Time
		// Track whether a .partial.gz was actually uploaded for the current segment so
		// complete() skips blocking S3 DELETE calls when none was written. Always check
		// the very first segment of a leg in case a prior run crashed after uploading a partial.
		firstSeg   = true
		hasPartial bool
		partialSeg uint64
	)
	complete := func(segno uint64, data []byte) error {
		if err := getUploadErr(); err != nil {
			return err
		}
		// segmenter reuses its backing slice after complete returns; copy for async upload.
		buf := make([]byte, len(data))
		copy(buf, data)
		rmPartial := firstSeg || (hasPartial && partialSeg == segno)
		isFirst := firstSeg
		firstSeg = false
		if hasPartial && partialSeg == segno {
			hasPartial = false
		}
		orderMu.Lock()
		inflight++
		orderMu.Unlock()
		select {
		case jobs <- segJob{segno: segno, data: buf, removePartial: rmPartial, firstSeg: isFirst}:
			return getUploadErr()
		case <-legCtx.Done():
			orderMu.Lock()
			inflight--
			if inflight == 0 {
				inflightCv.Broadcast()
			}
			err := uploadErr
			orderMu.Unlock()
			if err != nil {
				return err
			}
			return legCtx.Err()
		}
	}
	sendStatus := func(reply bool) error {
		a.mu.Lock()
		flush := a.lastLSN
		a.mu.Unlock()
		write := max(seg.Pos(), flush)
		buf := make([]byte, 0, 34)
		buf = append(buf, 'r')
		buf = binary.BigEndian.AppendUint64(buf, uint64(write))
		buf = binary.BigEndian.AppendUint64(buf, uint64(flush))
		buf = binary.BigEndian.AppendUint64(buf, uint64(flush))
		buf = binary.BigEndian.AppendUint64(buf, uint64(a.cfg.Now().Sub(pgEpoch).Microseconds()))
		if reply {
			buf = append(buf, 1)
		} else {
			buf = append(buf, 0)
		}
		rc.Frontend().Send(&pgproto3.CopyData{Data: buf})
		return rc.Frontend().Flush()
	}
	maybeNotifyAdvanced := func() error {
		select {
		case <-advancedCh:
			if err := sendStatus(false); err != nil {
				return err
			}
			lastStatus = a.cfg.Now()
		default:
		}
		return nil
	}
	tick := func() error {
		if err := getUploadErr(); err != nil {
			return err
		}
		if err := maybeNotifyAdvanced(); err != nil {
			return err
		}
		now := a.cfg.Now()
		if now.Sub(lastPart) >= a.cfg.PartialEvery {
			lastPart = now
			if segno, data, ok := seg.Partial(); ok && seg.Dirty() {
				// Ensure all prior completed segments are durable before advancing lastLSN
				// to this partial segment's position.
				if err := waitInflight(); err != nil {
					return err
				}
				uctx, cancel := context.WithTimeout(legCtx, 2*time.Minute)
				n, err := putGzipEnc(uctx, a.cfg.Objects, a.segKey(tli, segno, true), a.cfg.Encryption, data)
				cancel()
				if err != nil {
					return fmt.Errorf("upload partial WAL segment: %w", err)
				}
				hasPartial = true
				partialSeg = segno
				seg.markClean()
				a.archived(tli, seg.Pos(), n)
			}
		}
		if now.Sub(lastBeat) >= a.cfg.HeartbeatEvery {
			lastBeat = now
			if err := a.heartbeat(legCtx, cc); err != nil {
				return err
			}
		}
		if now.Sub(lastStatus) >= 10*time.Second {
			lastStatus = now
			return sendStatus(false)
		}
		return nil
	}
	for {
		if err := getUploadErr(); err != nil {
			return 0, 0, err
		}
		rctx, cancel := context.WithTimeout(legCtx, time.Second)
		msg, err := rc.ReceiveMessage(rctx)
		cancel()
		if err != nil {
			if uerr := getUploadErr(); uerr != nil {
				return 0, 0, uerr
			}
			if ctx.Err() != nil {
				return 0, 0, ctx.Err()
			}
			if pgconn.Timeout(err) {
				if err := tick(); err != nil {
					return 0, 0, err
				}
				continue
			}
			return 0, 0, fmt.Errorf("read WAL stream: %w", err)
		}
		switch m := msg.(type) {
		case *pgproto3.CopyData:
			if len(m.Data) == 0 {
				continue
			}
			switch m.Data[0] {
			case 'w':
				if len(m.Data) < 25 {
					return 0, 0, errors.New("short WAL message")
				}
				startLSN := LSN(binary.BigEndian.Uint64(m.Data[1:9]))
				end := LSN(binary.BigEndian.Uint64(m.Data[9:17]))
				if err := seg.Write(startLSN, m.Data[25:], complete); err != nil {
					return 0, 0, err
				}
				a.update(func(s *Status) { s.Server = max(end, seg.Pos()) })
				if err := maybeNotifyAdvanced(); err != nil {
					return 0, 0, err
				}
			case 'k':
				if len(m.Data) < 18 {
					return 0, 0, errors.New("short keepalive")
				}
				end := LSN(binary.BigEndian.Uint64(m.Data[1:9]))
				a.update(func(s *Status) { s.Server = max(end, s.Server) })
				if m.Data[17] == 1 {
					if err := sendStatus(false); err != nil {
						return 0, 0, err
					}
					lastStatus = a.cfg.Now()
				}
			}
			if err := tick(); err != nil {
				return 0, 0, err
			}
		case *pgproto3.CopyDone:
			// Wait for all in-flight completed segments before archiving the final partial
			// segment and advancing to the next timeline.
			if err := waitInflight(); err != nil {
				return 0, 0, err
			}
			if segno, data, ok := seg.Partial(); ok && seg.Dirty() {
				uctx, cancel := context.WithTimeout(legCtx, 2*time.Minute)
				n, err := putGzipEnc(uctx, a.cfg.Objects, a.segKey(tli, segno, true), a.cfg.Encryption, data)
				cancel()
				if err != nil {
					return 0, 0, fmt.Errorf("upload partial WAL segment: %w", err)
				}
				a.archived(tli, seg.Pos(), n)
			}
			rc.Frontend().Send(&pgproto3.CopyDone{})
			if err := rc.Frontend().Flush(); err != nil {
				return 0, 0, err
			}
			return a.readNextTimeline(ctx, rc)
		case *pgproto3.ErrorResponse:
			return 0, 0, pgconn.ErrorResponseToPgError(m)
		case *pgproto3.NoticeResponse, *pgproto3.ParameterStatus:
		default:
			return 0, 0, fmt.Errorf("unexpected %T in the WAL stream", msg)
		}
	}
}

// readNextTimeline reads the result set a finished timeline ends with.
func (a *Archiver) readNextTimeline(ctx context.Context, rc *pgconn.PgConn) (uint32, LSN, error) {
	var row []string
	for {
		msg, err := rc.ReceiveMessage(ctx)
		if err != nil {
			return 0, 0, fmt.Errorf("read the next timeline: %w", err)
		}
		switch m := msg.(type) {
		case *pgproto3.DataRow:
			row = nil
			for _, v := range m.Values {
				row = append(row, string(v))
			}
		case *pgproto3.ErrorResponse:
			return 0, 0, pgconn.ErrorResponseToPgError(m)
		case *pgproto3.ReadyForQuery:
			if len(row) < 2 {
				return 0, 0, errors.New("the WAL stream ended without a next timeline")
			}
			t, err := strconv.ParseUint(row[0], 10, 32)
			if err != nil {
				return 0, 0, err
			}
			l, err := ParseLSN(row[1])
			return uint32(t), l, err
		}
	}
}

// archived records that every byte below lsn on tli is in storage.
func (a *Archiver) archived(tli uint32, lsn LSN, bytes int64) {
	now := a.cfg.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastTLI, a.lastLSN, a.lastAt = tli, lsn, now
	a.seq++
	a.st.Archived, a.st.Timeline = lsn, tli
	a.st.UploadedBytes += bytes
	// The newest heartbeat whose commit is archived bounds what a restore can reach; one
	// second before it, because its commit time is not earlier than the time it started at.
	kept := a.beats[:0]
	for _, b := range a.beats {
		if b.lsn <= lsn {
			if t := b.at.Add(-time.Second); t.After(a.st.RecoverableUntil) {
				a.st.RecoverableUntil = t
			}
			continue
		}
		kept = append(kept, b)
	}
	a.beats = kept
}

// heartbeat commits a tiny transaction. A restore stops at a commit that is later than its
// target; without one after the target in the archive, PostgreSQL refuses to finish. The
// heartbeat is also what keeps the newest recoverable time moving on an idle database.
func (a *Archiver) heartbeat(ctx context.Context, cc *pgconn.PgConn) error {
	rows, err := query(ctx, cc, "SELECT extract(epoch FROM now())::text, pg_current_xact_id()::text")
	if err != nil || len(rows) != 1 {
		return fmt.Errorf("heartbeat: %w", orUnexpected(err))
	}
	secs, err := strconv.ParseFloat(rows[0][0], 64)
	if err != nil {
		return fmt.Errorf("heartbeat time: %w", err)
	}
	at := time.Unix(0, int64(secs*1e9)).UTC()
	rows, err = query(ctx, cc, "SELECT pg_current_wal_insert_lsn()::text")
	if err != nil || len(rows) != 1 {
		return fmt.Errorf("heartbeat position: %w", orUnexpected(err))
	}
	lsn, err := ParseLSN(rows[0][0])
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.beats = append(a.beats, beat{lsn: lsn, at: at})
	if len(a.beats) > 4096 {
		a.beats = a.beats[len(a.beats)-4096:]
	}
	a.mu.Unlock()
	return nil
}

// DropSlot removes the replication slot (the archiver must be stopped), so the primary stops
// holding WAL for it.
func DropSlot(ctx context.Context, a *Archiver) error {
	rc, err := a.connect(ctx, true)
	if err != nil {
		return err
	}
	defer closeConn(rc)
	_, err = query(ctx, rc, "DROP_REPLICATION_SLOT "+SlotName+" WAIT")
	if (slotInfo{}).dropped(err) {
		return nil
	}
	return err
}
