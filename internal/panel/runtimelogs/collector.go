// Package runtimelogs keeps a searchable history of container output (ARCHITECTURE §7
// "Runtime log history") and feeds it to log drains.
//
// The panel follows every live instance with the same StreamLogs command the live tail uses,
// so the agent redacts each line before it leaves the node (AGENTS.md rule 5) and nothing new
// crosses the agent protocol. Lines are batched into SQLite through the org-scoped store and
// handed to a Sink (the OTLP exporter) after the same redaction.
package runtimelogs

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Defaults: a week of history, 64 MiB per service and 512 MiB per org; each service may feed
// 256 KiB/s (4 MiB bursts) into history and drains before lines are dropped, and the whole
// panel takes at most 4 MiB/s (16 MiB bursts). At most 64 MiB of lines wait for the writer.
const (
	DefaultDays             = 7
	DefaultServiceMaxBytes  = 64 << 20
	DefaultOrgMaxBytes      = 512 << 20
	DefaultRateBytes        = 256 << 10
	DefaultBurstBytes       = 4 << 20
	DefaultGlobalRateBytes  = 4 << 20
	DefaultGlobalBurstBytes = 16 << 20
	DefaultQueueBytes       = 64 << 20
	queueSize               = 20000
	flushLines              = 2000
	// firstLookback is how far back a stream without a checkpoint starts: a new instance's
	// first lines, but not a container's whole history after an upgrade or with history off.
	firstLookback = time.Minute
)

// Sink receives every collected (already redacted) line. It must not block.
type Sink interface {
	PublishRuntime(core.RuntimeLogLine)
}

// Config tunes the Collector. Zero values take the defaults; Days < 0 turns persistence off
// while lines still reach the Sink (and collection checkpoints are still kept).
type Config struct {
	Days             int
	ServiceMaxBytes  int64
	OrgMaxBytes      int64
	RateBytes        int64
	BurstBytes       int64
	GlobalRateBytes  int64
	GlobalBurstBytes int64
	QueueBytes       int64
	Scan             time.Duration // live instance rescan (default 5 s)
	Flush            time.Duration // batch write interval (default 1 s)
	Prune            time.Duration // retention sweep (default 1 min)
	Now              func() time.Time
	Log              *slog.Logger
}

func (c *Config) defaults() {
	if c.Days == 0 {
		c.Days = DefaultDays
	}
	if c.ServiceMaxBytes == 0 {
		c.ServiceMaxBytes = DefaultServiceMaxBytes
	}
	if c.OrgMaxBytes == 0 {
		c.OrgMaxBytes = DefaultOrgMaxBytes
	}
	if c.RateBytes == 0 {
		c.RateBytes = DefaultRateBytes
	}
	if c.BurstBytes == 0 {
		c.BurstBytes = DefaultBurstBytes
	}
	if c.GlobalRateBytes == 0 {
		c.GlobalRateBytes = DefaultGlobalRateBytes
	}
	if c.GlobalBurstBytes == 0 {
		c.GlobalBurstBytes = max(DefaultGlobalBurstBytes, c.GlobalRateBytes)
	}
	if c.QueueBytes == 0 {
		c.QueueBytes = DefaultQueueBytes
	}
	if c.Scan == 0 {
		c.Scan = 5 * time.Second
	}
	if c.Flush == 0 {
		c.Flush = time.Second
	}
	if c.Prune == 0 {
		c.Prune = time.Minute
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
}

type stream struct {
	cancel context.CancelFunc
	// leftAt is when the instance stopped being live while its stream still ran; zero while it
	// is live. A container that exited ends its own follow stream once its last lines are
	// read, so the stream is cancelled only after drainGrace.
	leftAt time.Time
}

// drainGrace is how long the stream of an instance that is no longer live may keep reading
// the lines the container wrote before it exited (its panic).
const drainGrace = 15 * time.Second

// drops counts lines lost for one reason; last is the newest lost line (identity and time
// of the notice).
type drops struct {
	n    int64
	last core.RuntimeLogLine
}

func (d *drops) add(l core.RuntimeLogLine) {
	d.n++
	if d.n == 1 || !l.At.Before(d.last.At) {
		d.last = l
	}
}

type bucket struct {
	tokens float64
	last   time.Time
	rate   drops // over the per-service rate limit
	full   drops // over the panel-wide budget or the writer queue
}

type orgCursor struct {
	org string
	at  time.Time
}

// Collector follows live instances and stores their output.
type Collector struct {
	cfg   Config
	store store.Store
	src   core.LogSource
	sink  Sink
	// in holds pointers: an empty queue of queueSize slots costs 160 KiB, not the 3 MiB a
	// channel of ~160-byte lines preallocates on every panel, busy or idle.
	in chan *core.RuntimeLogLine

	mu       sync.Mutex
	streams  map[string]*stream
	cursors  map[string]time.Time
	retryAt  map[string]time.Time
	failures map[string]int
	buckets  map[string]*bucket // by service|environment
	global   struct {
		tokens float64
		last   time.Time
	}
	queued   int64                // bytes waiting in in
	skipped  map[string]orgCursor // checkpoints of dropped lines, written with the next flush
	overflow int64
	wg       sync.WaitGroup
}

// New returns a collector; sink may be nil.
func New(st store.Store, src core.LogSource, sink Sink, cfg Config) *Collector {
	cfg.defaults()
	c := &Collector{cfg: cfg, store: st, src: src, sink: sink, in: make(chan *core.RuntimeLogLine, queueSize),
		streams: map[string]*stream{}, cursors: map[string]time.Time{}, retryAt: map[string]time.Time{},
		failures: map[string]int{}, buckets: map[string]*bucket{}, skipped: map[string]orgCursor{}}
	c.global.tokens, c.global.last = float64(cfg.GlobalBurstBytes), cfg.Now()
	return c
}

// Persist reports whether lines are stored (history search is available).
func (c *Collector) Persist() bool { return c.cfg.Days > 0 }

// Retention is the stored-history policy shown to users.
func (c *Collector) Retention() (days int, serviceMaxBytes, orgMaxBytes int64) {
	return max(c.cfg.Days, 0), c.cfg.ServiceMaxBytes, c.cfg.OrgMaxBytes
}

// ReceivedSince is the oldest receipt time still inside the retention window.
func (c *Collector) ReceivedSince() time.Time {
	return c.cfg.Now().Add(-time.Duration(max(c.cfg.Days, 0)) * 24 * time.Hour)
}

// Run collects until ctx ends, then waits for its streams and writes what it has.
func (c *Collector) Run(ctx context.Context) {
	if cur, err := c.store.System().RuntimeLogCursors(ctx); err == nil {
		c.mu.Lock()
		c.cursors = cur
		c.mu.Unlock()
	} else if ctx.Err() == nil {
		c.cfg.Log.Warn("load runtime log cursors", "err", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.write(ctx)
	}()
	scan := time.NewTicker(c.cfg.Scan)
	defer scan.Stop()
	prune := time.NewTicker(c.cfg.Prune)
	defer prune.Stop()
	c.scan(ctx)
	c.prune(ctx)
	for {
		select {
		case <-ctx.Done():
			c.mu.Lock()
			for _, s := range c.streams {
				s.cancel()
			}
			c.mu.Unlock()
			c.wg.Wait()
			<-done
			return
		case <-scan.C:
			c.scan(ctx)
		case <-prune.C:
			c.prune(ctx)
		}
	}
}

// prune runs the retention sweep. With history off it still runs: it removes lines left from
// when history was on and checkpoints of instances that are gone.
func (c *Collector) prune(ctx context.Context) {
	_, err := c.store.System().PruneRuntimeLogs(ctx, store.RuntimeLogRetention{ReceivedBefore: c.ReceivedSince(),
		ServiceMaxBytes: c.cfg.ServiceMaxBytes, OrgMaxBytes: c.cfg.OrgMaxBytes})
	if err != nil && ctx.Err() == nil {
		c.cfg.Log.Warn("prune runtime logs", "err", err)
	}
}

// scan starts a follow stream for every live instance that has none and stops streams of
// instances that are no longer live.
func (c *Collector) scan(ctx context.Context) {
	insts, err := c.store.System().AllLiveInstances(ctx)
	if err != nil {
		if ctx.Err() == nil {
			c.cfg.Log.Warn("list live instances for log collection", "err", err)
		}
		return
	}
	now := c.cfg.Now()
	live := map[string]bool{}
	known := map[string]bool{}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, inst := range insts {
		known[inst.ID] = true
		if inst.ContainerID == "" {
			continue
		}
		live[inst.ID] = true
		if _, ok := c.streams[inst.ID]; ok || now.Before(c.retryAt[inst.ID]) {
			continue
		}
		sctx, cancel := context.WithCancel(ctx)
		c.streams[inst.ID] = &stream{cancel: cancel}
		c.wg.Add(1)
		go c.follow(sctx, inst, c.startAt(inst, now))
	}
	for id, s := range c.streams {
		switch {
		case live[id]:
			s.leftAt = time.Time{}
		case s.leftAt.IsZero():
			s.leftAt = now
		case now.Sub(s.leftAt) >= drainGrace:
			s.cancel()
		}
	}
	for id := range c.retryAt {
		if !live[id] {
			delete(c.retryAt, id)
			delete(c.failures, id)
		}
	}
	// The store keeps checkpoints of gone instances until the sweep; memory does not.
	for id := range c.cursors {
		if _, streaming := c.streams[id]; !known[id] && !streaming {
			delete(c.cursors, id)
		}
	}
}

// startAt is where an instance's stream begins: its checkpoint, or for an instance never
// collected, at most firstLookback ago (never before the instance was created).
func (c *Collector) startAt(inst core.Instance, now time.Time) time.Time {
	if at, ok := c.cursors[inst.ID]; ok {
		return at
	}
	since := now.Add(-firstLookback)
	if inst.CreatedAt.After(since) {
		since = inst.CreatedAt
	}
	return since
}

func (c *Collector) follow(ctx context.Context, inst core.Instance, since time.Time) {
	defer c.wg.Done()
	got := 0
	defer func() {
		c.mu.Lock()
		delete(c.streams, inst.ID)
		// A stream that ends without output (agent offline, container gone) backs off up to a
		// minute; one that delivered lines reconnects on the next scan.
		if got == 0 {
			c.failures[inst.ID]++
		} else {
			c.failures[inst.ID] = 0
		}
		wait := c.cfg.Scan << min(c.failures[inst.ID], 4)
		c.retryAt[inst.ID] = c.cfg.Now().Add(min(wait, time.Minute))
		c.mu.Unlock()
	}()
	lines, err := c.src.ServiceLogs(ctx, inst.OrgID, inst.ServiceID, inst.EnvironmentID, core.LogOptions{
		InstanceID: inst.ID, Follow: true, Since: since,
	})
	if err != nil {
		if ctx.Err() == nil {
			c.cfg.Log.Debug("follow instance logs", "instance", inst.ID, "err", err)
		}
		return
	}
	for l := range lines {
		// Nodes apply since with whole-second precision; drop what was already collected.
		// Only that replay is filtered: within one stream lines may share a timestamp (one
		// write of several lines, stdout and stderr interleaved), and a panic's lines must
		// not be dropped for it.
		if !l.At.After(since) {
			continue
		}
		got++
		c.offer(core.RuntimeLogLine{OrgID: inst.OrgID, ServiceID: inst.ServiceID, EnvironmentID: inst.EnvironmentID,
			DeploymentID: inst.DeploymentID, InstanceID: inst.ID, NodeID: inst.NodeID, At: l.At, Stderr: l.Stderr, Line: l.Line})
	}
}

func lineCost(l core.RuntimeLogLine) int64 { return int64(len(l.Line) + store.RuntimeLogOverhead) }

// offer applies the per-service and panel-wide rate limits and the queue's byte bound, and
// queues the line without blocking. Container output may be cut mid-character or not be
// UTF-8 at all; it is cleaned here so every consumer gets valid text.
func (c *Collector) offer(l core.RuntimeLogLine) {
	l.Line = core.CleanRuntimeLogLine(l.Line, 0)
	l.System = false
	now := c.cfg.Now()
	cost := lineCost(l)
	c.mu.Lock()
	if l.At.After(c.cursors[l.InstanceID]) {
		c.cursors[l.InstanceID] = l.At
	}
	key := l.ServiceID + "|" + l.EnvironmentID
	b := c.buckets[key]
	if b == nil {
		b = &bucket{tokens: float64(c.cfg.BurstBytes), last: now}
		c.buckets[key] = b
	}
	b.tokens = min(float64(c.cfg.BurstBytes), b.tokens+now.Sub(b.last).Seconds()*float64(c.cfg.RateBytes))
	b.last = now
	g := &c.global
	g.tokens = min(float64(c.cfg.GlobalBurstBytes), g.tokens+now.Sub(g.last).Seconds()*float64(c.cfg.GlobalRateBytes))
	g.last = now
	switch {
	case b.tokens < float64(cost):
		b.rate.add(l)
		c.skipLocked(l)
		c.mu.Unlock()
		return
	case g.tokens < float64(cost) || c.queued+cost > c.cfg.QueueBytes:
		b.full.add(l)
		c.skipLocked(l)
		c.overflow++
		c.mu.Unlock()
		return
	}
	b.tokens -= float64(cost)
	g.tokens -= float64(cost)
	c.queued += cost
	c.mu.Unlock()
	queued := new(core.RuntimeLogLine)
	*queued = l
	select {
	case c.in <- queued:
	default:
		c.mu.Lock()
		c.queued -= cost
		b.full.add(l)
		c.skipLocked(l)
		c.overflow++
		c.mu.Unlock()
	}
}

// skipLocked keeps a dropped line's time as its instance's next checkpoint, so a restart does
// not fetch it again.
func (c *Collector) skipLocked(l core.RuntimeLogLine) {
	if s := c.skipped[l.InstanceID]; l.At.After(s.at) {
		c.skipped[l.InstanceID] = orgCursor{org: l.OrgID, at: l.At}
	}
}

func notice(d *drops, text string) core.RuntimeLogLine {
	n := d.last
	// The notice belongs to the service and environment, not to the instance the last lost
	// line came from; it carries that line's time so it sorts into the gap.
	n.DeploymentID, n.InstanceID, n.NodeID = "", "", ""
	n.Stderr, n.System = true, true
	n.Line = fmt.Sprintf("[berth] %d log lines were dropped: %s", d.n, text)
	n.ID = 0
	*d = drops{}
	return n
}

// notices turns drops into one stored line per service, environment and reason, so a search
// over the gap shows that lines are missing rather than nothing.
func (c *Collector) notices(now time.Time) []core.RuntimeLogLine {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []core.RuntimeLogLine
	for key, b := range c.buckets {
		if b.rate.n > 0 {
			out = append(out, notice(&b.rate, fmt.Sprintf("this service exceeded the log rate limit of %d KiB/s", c.cfg.RateBytes>>10)))
		}
		if b.full.n > 0 {
			out = append(out, notice(&b.full, "the panel was receiving more logs than it can keep up with"))
		}
		if now.Sub(b.last) > 10*time.Minute {
			delete(c.buckets, key)
		}
	}
	if c.overflow > 0 {
		c.cfg.Log.Warn("runtime log capacity exceeded; lines dropped", "lines", c.overflow)
		c.overflow = 0
	}
	return out
}

func (c *Collector) write(ctx context.Context) {
	tick := time.NewTicker(c.cfg.Flush)
	defer tick.Stop()
	var buf []core.RuntimeLogLine
	take := func(l core.RuntimeLogLine) {
		c.mu.Lock()
		c.queued -= lineCost(l)
		c.mu.Unlock()
		buf = append(buf, l)
	}
	flush := func() {
		buf = append(buf, c.notices(c.cfg.Now())...)
		if len(buf) == 0 {
			return
		}
		c.flush(buf)
		buf = buf[:0]
	}
	for {
		select {
		case <-ctx.Done():
			for drained := false; !drained; {
				select {
				case l := <-c.in:
					take(*l)
				default:
					drained = true
				}
			}
			flush()
			return
		case l := <-c.in:
			take(*l)
			if len(buf) >= flushLines {
				flush()
			}
		case <-tick.C:
			flush()
		}
	}
}

// flush writes every org's lines and checkpoints in one transaction (only checkpoints when
// history is off), then hands the lines to the sink.
func (c *Collector) flush(lines []core.RuntimeLogLine) {
	byOrg := map[string]*store.RuntimeLogWrite{}
	get := func(org string) *store.RuntimeLogWrite {
		w := byOrg[org]
		if w == nil {
			w = &store.RuntimeLogWrite{OrgID: org, Cursors: map[string]time.Time{}}
			byOrg[org] = w
		}
		return w
	}
	persist := c.Persist()
	for _, l := range lines {
		w := get(l.OrgID)
		if persist {
			w.Lines = append(w.Lines, l)
		}
		// Notices never move a checkpoint: they are panel-written, at a lost line's time.
		if !l.System && l.InstanceID != "" && l.At.After(w.Cursors[l.InstanceID]) {
			w.Cursors[l.InstanceID] = l.At
		}
	}
	c.mu.Lock()
	for id, s := range c.skipped {
		if w := get(s.org); s.at.After(w.Cursors[id]) {
			w.Cursors[id] = s.at
		}
	}
	clear(c.skipped)
	c.mu.Unlock()
	writes := make([]store.RuntimeLogWrite, 0, len(byOrg))
	n := 0
	for _, w := range byOrg {
		if len(w.Lines) > 0 || len(w.Cursors) > 0 {
			writes = append(writes, *w)
			n += len(w.Lines)
		}
	}
	if len(writes) > 0 {
		// Writes finish even during shutdown so the last second of output is kept.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := c.store.System().WriteRuntimeLogs(ctx, writes, c.cfg.Now()); err != nil {
			c.cfg.Log.Warn("store runtime logs", "orgs", len(writes), "lines", n, "err", err)
		}
		cancel()
	}
	if c.sink != nil {
		for _, l := range lines {
			c.sink.PublishRuntime(l)
		}
	}
}
