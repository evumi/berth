package tcpstat

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"time"

	"google.golang.org/grpc/credentials"
)

const maxPerKey = 4

// Options configures a Tracker.
type Options struct {
	Every  time.Duration                // sampling period, default 1 s
	Retain time.Duration                // how long a closed connection's last sample stays, default 2 min
	Read   func(net.Conn) (Info, error) // nil: Read
	Now    func() time.Time             // nil: time.Now
}

// Tracker samples the connections handed to its credentials wrapper and logs transitions of
// their send direction. A nil *Tracker does nothing.
type Tracker struct {
	log *slog.Logger
	o   Options

	mu      sync.Mutex
	entries map[string][]*entry // per key, newest last
}

type entry struct {
	key           string
	conn          net.Conn
	local, remote string

	closed   bool
	closedAt time.Time

	hasInfo bool
	info    Info
	at      time.Time

	// candidate is the first sample that showed a retransmission, the estimated start of a stall.
	candidate  time.Time
	stalled    bool
	stallStart time.Time
	stallDur   time.Duration // length of the last stall once it ended or the connection closed
	wasStalled bool
	peerSpoke  bool   // data from the peer arrived after the stall began
	endState   string // the state the connection left "established" for, while stalled or after
	hint       string
}

// NewTracker returns a Tracker that logs to log.
func NewTracker(log *slog.Logger, o Options) *Tracker {
	if o.Every <= 0 {
		o.Every = time.Second
	}
	if o.Retain <= 0 {
		o.Retain = 2 * time.Minute
	}
	if o.Read == nil {
		o.Read = Read
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if log == nil {
		log = slog.Default()
	}
	return &Tracker{log: log, o: o, entries: map[string][]*entry{}}
}

func (t *Tracker) track(key string, c net.Conn) {
	e := &entry{key: key, conn: c}
	if a := c.LocalAddr(); a != nil {
		e.local = a.String()
	}
	if a := c.RemoteAddr(); a != nil {
		e.remote = a.String()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	es := append(t.entries[key], e)
	if len(es) > maxPerKey {
		es = es[len(es)-maxPerKey:]
	}
	t.entries[key] = es
}

// Run samples every tracked connection each Every until ctx ends.
func (t *Tracker) Run(ctx context.Context) {
	if t == nil {
		return
	}
	tick := time.NewTicker(t.o.Every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			t.sample()
		}
	}
}

type result struct {
	e    *entry
	info Info
	err  error
	at   time.Time
}

// sample reads every open connection without the lock (a syscall each), then applies.
func (t *Tracker) sample() {
	t.mu.Lock()
	var open []*entry
	for _, es := range t.entries {
		for _, e := range es {
			if !e.closed {
				open = append(open, e)
			}
		}
	}
	t.mu.Unlock()

	res := make([]result, 0, len(open))
	for _, e := range open {
		info, err := t.o.Read(e.conn)
		res = append(res, result{e: e, info: info, err: err, at: t.o.Now()})
	}

	var logs []func()
	t.mu.Lock()
	for _, r := range res {
		if l := t.apply(r); l != nil {
			logs = append(logs, l)
		}
	}
	t.prune(t.o.Now())
	t.mu.Unlock()
	for _, l := range logs {
		l()
	}
}

// apply folds one sample into its entry and returns the log call it calls for, to be made
// outside the lock. The caller holds t.mu.
func (t *Tracker) apply(r result) func() {
	e := r.e
	if r.err != nil {
		e.closed, e.closedAt = true, r.at
		e.conn = nil
		if !e.stalled {
			return nil
		}
		e.stalled = false
		e.stallDur = r.at.Sub(e.stallStart)
		args := t.fields(e, r.at, e.stallDur)
		return func() {
			t.log.Warn("tcp: connection closed while its data was unacknowledged", args...)
		}
	}
	i := r.info
	if i.State != "established" && e.hasInfo && e.info.State == "established" {
		// The kernel gave up on the connection (TCP_USER_TIMEOUT) or it is closing: it
		// empties the send queue then, so this sample would hide what the last one showed.
		// Keep that one and note how it ended.
		e.endState = i.State
		if !e.stalled {
			return nil
		}
		e.stalled = false
		e.stallDur = r.at.Sub(e.stallStart)
		args := t.fields(e, r.at, e.stallDur)
		return func() {
			t.log.Warn("tcp: connection ended while its data was unacknowledged", args...)
		}
	}
	if e.endState != "" {
		return nil
	}
	e.info, e.at, e.hasInfo = i, r.at, true
	if e.stalled && i.LastDataRecv < r.at.Sub(e.stallStart) {
		e.peerSpoke = true
		e.hint = hintFor(true)
	}
	if i.Unacked == 0 || i.Retransmits == 0 {
		e.candidate = time.Time{}
	} else if e.candidate.IsZero() {
		e.candidate = r.at
	}
	switch {
	case !e.stalled && i.State == "established" && i.Unacked > 0 && i.Retransmits >= 2:
		e.stalled, e.wasStalled = true, true
		e.stallStart = e.candidate
		if e.stallStart.IsZero() {
			e.stallStart = r.at
		}
		e.peerSpoke = i.LastDataRecv < r.at.Sub(e.stallStart)
		e.hint = hintFor(e.peerSpoke)
		args := t.fields(e, r.at, -1)
		return func() { t.log.Warn("tcp: sent data not acknowledged", args...) }
	case e.stalled && (i.Retransmits == 0 || i.Unacked == 0):
		e.stalled = false
		e.stallDur = r.at.Sub(e.stallStart)
		args := t.fields(e, r.at, e.stallDur)
		return func() { t.log.Info("tcp: acknowledgements resumed", args...) }
	}
	return nil
}

// hintFor reads the stall from this end alone. The peer's segments carry its acknowledgement
// number: when they arrive without covering our data, our data did not reach it. When nothing
// arrives, either direction may be at fault (or the peer only had nothing to send): the other
// end's log decides.
func hintFor(peerSpoke bool) string {
	if peerSpoke {
		return "peer data still arrives but does not acknowledge ours: our packets toward the peer are lost"
	}
	return "nothing has arrived from the peer since the stall began"
}

// fields is the argument list of a transition log line. stalledFor < 0 omits the field.
func (t *Tracker) fields(e *entry, now time.Time, stalledFor time.Duration) []any {
	args := []any{"key", e.key, "local", e.local, "remote", e.remote}
	g := t.group(e, now)
	if stalledFor >= 0 {
		g = append(g, "stalled_for", ms(stalledFor), "hint", e.hint)
		args = append(args, slog.Group("tcp", g...))
		return args
	}
	if e.wasStalled {
		g = append(g, "hint", e.hint)
	}
	return append(args, slog.Group("tcp", g...))
}

func ms(d time.Duration) time.Duration { return d.Round(time.Millisecond) }

// group is the sample's attributes, without the stall fields.
func (t *Tracker) group(e *entry, now time.Time) []any {
	i := e.info
	g := []any{
		"state", i.State, "rtt", ms(i.RTT), "rto", ms(i.RTO),
		"unacked", i.Unacked, "lost", i.Lost, "retrans", i.Retransmits, "backoff", i.Backoff,
		"total_retrans", i.TotalRetrans,
		"last_data_sent", ms(i.LastDataSent), "last_data_recv", ms(i.LastDataRecv), "last_ack_recv", ms(i.LastAckRecv),
		"sampled", ms(now.Sub(e.at)), "closed", e.closed,
	}
	if e.endState != "" {
		g = append(g, "end_state", e.endState)
	}
	return g
}

func (t *Tracker) prune(now time.Time) {
	for k, es := range t.entries {
		kept := es[:0]
		for _, e := range es {
			if !e.closed || now.Sub(e.closedAt) <= t.o.Retain {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			delete(t.entries, k)
		} else {
			t.entries[k] = kept
		}
	}
}

// Attrs is a slog.Group("tcp", ...) in a slice ready to append to a log call: the newest
// connection tracked under key, as of its latest sample. Empty when nothing is known.
func (t *Tracker) Attrs(key string) []any {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	es := t.entries[key]
	if len(es) == 0 || !es[len(es)-1].hasInfo {
		return nil
	}
	e := es[len(es)-1]
	now := t.o.Now()
	g := t.group(e, now)
	switch {
	case e.stalled:
		g = append(g, "stalled_for", ms(now.Sub(e.stallStart)), "hint", e.hint)
	case e.wasStalled:
		g = append(g, "stalled_for", ms(e.stallDur), "hint", e.hint)
	}
	return []any{slog.Group("tcp", g...)}
}

// Credentials wraps c so that the raw connection of every successful handshake is tracked
// under key(raw). The AuthInfo and the returned connection pass through unchanged.
func (t *Tracker) Credentials(c credentials.TransportCredentials, key func(raw net.Conn) string) credentials.TransportCredentials {
	if t == nil {
		return c
	}
	return &trackedCreds{TransportCredentials: c, t: t, key: key}
}

type trackedCreds struct {
	credentials.TransportCredentials
	t   *Tracker
	key func(net.Conn) string
}

func (c *trackedCreds) ClientHandshake(ctx context.Context, authority string, raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	conn, ai, err := c.TransportCredentials.ClientHandshake(ctx, authority, raw)
	if err == nil {
		c.t.track(c.key(raw), raw)
	}
	return conn, ai, err
}

func (c *trackedCreds) ServerHandshake(raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	conn, ai, err := c.TransportCredentials.ServerHandshake(raw)
	if err == nil {
		c.t.track(c.key(raw), raw)
	}
	return conn, ai, err
}

func (c *trackedCreds) Clone() credentials.TransportCredentials {
	return &trackedCreds{TransportCredentials: c.TransportCredentials.Clone(), t: c.t, key: c.key}
}
