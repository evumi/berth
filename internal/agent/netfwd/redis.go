package netfwd

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/valkey"
)

// RedisTracker follows which member of a replicated Redis (or Valkey) is the master. Each
// member has one persistent probe connection that sends ROLE every ProbeInterval, so a new
// client connection only reads the cached answer: nothing is probed or resolved on accept.
//
// A member is the master after a ROLE reply of "master"; it stops being one at once on any
// other reply, and after ProbeFall consecutive failed probes. Lost is called (outside any
// lock) every time a member stops being the master, so its sessions can be closed. Until any
// probe has answered (start-up, credentials not known yet), the panel's recorded primary
// stands in.
type RedisTracker struct {
	t    Timing
	log  *slog.Logger
	dial func(ctx context.Context, addr netip.AddrPort) (net.Conn, error)
	// Lost is called with a member that stopped being the master.
	lost func(netip.AddrPort)

	mu      sync.Mutex
	spec    RedisSpec
	members map[netip.AddrPort]*member
	changed chan struct{} // closed (and replaced) whenever the master changes
	stopped bool
	seed    netip.AddrPort // TrackerConfig.Seed until it is confirmed or ruled out; zero after
}

type member struct {
	addr  netip.AddrPort
	order int

	// under RedisTracker.mu
	role     string // "master", "slave", ... ; "" before the first reply
	linkUp   bool   // a replica whose replication link is "connected" (Reader routes)
	answered bool   // a ROLE reply came since the last time it was marked down
	fails    int
	master   bool
	authErr  bool
	// probed: a probe of this member has completed once (whatever its outcome).
	probed bool
	// standIn: handed out by Master before it confirmed itself (closed if it turns out not to be).
	standIn  bool
	sessions map[*session]struct{}

	stop chan struct{}
	// kick asks the probe to run now (another member stopped being the master: the new one
	// should be confirmed in one round trip, not after the rest of an interval).
	kick chan struct{}
}

// TrackerConfig wires a RedisTracker.
type TrackerConfig struct {
	Timing Timing
	Log    *slog.Logger
	// Dial connects a probe (default: TCP with keepalive). Rewrite of a local member is the
	// caller's business.
	Dial func(ctx context.Context, addr netip.AddrPort) (net.Conn, error)
	// Lost is called with a member that stopped being the master.
	Lost func(netip.AddrPort)
	// Seed is the master the previous agent process knew (socket handover). It is the master
	// until it answers a probe itself, fails ProbeFall probes, leaves the member list or another
	// member before it in the panel's order answers "master" (one after it only once the seed's
	// own first probe completed); the recorded primary does not override it.
	Seed netip.AddrPort
}

// NewRedisTracker starts probing spec's members.
func NewRedisTracker(cfg TrackerConfig, spec RedisSpec) *RedisTracker {
	cfg.Timing.defaults()
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Dial == nil {
		ka := net.KeepAliveConfig{Enable: true, Idle: cfg.Timing.KeepAliveIdle, Interval: cfg.Timing.KeepAliveInterval, Count: cfg.Timing.KeepAliveCount}
		cfg.Dial = func(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
			d := net.Dialer{Timeout: cfg.Timing.DialTimeout, KeepAliveConfig: ka}
			return d.DialContext(ctx, "tcp", addr.String())
		}
	}
	rt := &RedisTracker{t: cfg.Timing, log: cfg.Log, dial: cfg.Dial, lost: cfg.Lost, members: map[netip.AddrPort]*member{}, changed: make(chan struct{}), seed: cfg.Seed}
	rt.Update(spec)
	return rt
}

// Update replaces the member list and credentials. Members still listed keep their probe and
// state; new members start probing; removed members stop (and count as lost if they were the
// master). New credentials reconnect every probe.
func (rt *RedisTracker) Update(spec RedisSpec) {
	rt.mu.Lock()
	if rt.stopped {
		rt.mu.Unlock()
		return
	}
	credsChanged := spec.User != rt.spec.User || spec.Password != rt.spec.Password
	rt.spec = RedisSpec{Members: append([]netip.AddrPort(nil), spec.Members...), User: spec.User, Password: spec.Password, Primary: spec.Primary, Reader: spec.Reader}
	keep := map[netip.AddrPort]int{}
	for i, a := range spec.Members {
		if _, dup := keep[a]; !dup {
			keep[a] = i
		}
	}
	prev := rt.pickLocked()
	var lost []netip.AddrPort
	var restart []*member
	for a, m := range rt.members {
		if i, ok := keep[a]; ok {
			m.order = i
			if credsChanged {
				restart = append(restart, m)
			}
			continue
		}
		close(m.stop)
		if m.master || spec.Reader {
			lost = append(lost, a)
		}
		delete(rt.members, a)
	}
	for a, i := range keep {
		if rt.members[a] != nil {
			continue
		}
		m := &member{addr: a, order: i, sessions: map[*session]struct{}{}, stop: make(chan struct{}), kick: make(chan struct{}, 1)}
		rt.members[a] = m
		go rt.probe(m, m.stop)
	}
	for _, m := range restart {
		close(m.stop)
		m.stop = make(chan struct{})
		m.authErr = false
		go rt.probe(m, m.stop)
	}
	if spec.Reader {
		// Read sessions stay where they are unless their member left (lost, above).
		rt.notifyLocked()
		rt.mu.Unlock()
		for _, a := range lost {
			rt.onLost(a)
		}
		return
	}
	rt.seedLostLocked(prev)
	// Whichever member new connections went to and no longer go to loses its sessions: a
	// removed master, or one another master now comes before (a reordered member list), so
	// clients never keep writing to one member while new ones reach another.
	if cur := rt.masterLocked(); prev != nil && (cur == nil || cur.addr != prev.addr) && !slices.Contains(lost, prev.addr) {
		lost = append(lost, prev.addr)
		prev.standIn = false
	}
	rt.notifyLocked()
	rt.mu.Unlock()
	for _, a := range lost {
		rt.onLost(a)
	}
}

// Stop ends every probe.
func (rt *RedisTracker) Stop() {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.stopped {
		return
	}
	rt.stopped = true
	for _, m := range rt.members {
		close(m.stop)
	}
	rt.notifyLocked()
}

// Stopped reports whether Stop ran: Wait no longer waits, so a caller holding a connection for
// a master gives up instead of looping.
func (rt *RedisTracker) Stopped() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.stopped
}

// Peek is Master without marking a stand-in (stats, logs).
func (rt *RedisTracker) Peek() (netip.AddrPort, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if m := rt.pickLocked(); m != nil {
		return m.addr, true
	}
	return netip.AddrPort{}, false
}

// waitChange waits until the master changes or ctx ends (a dial to the current one failed:
// asking again at once would spin).
func (rt *RedisTracker) waitChange(ctx context.Context) {
	rt.mu.Lock()
	ch := rt.changed
	rt.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-ch:
	}
}

// Master is the member to send a new connection to: the first master in the panel's order, or
// the recorded primary while no member has answered a probe (or while the primary, first in the
// order, has not been probed yet).
func (rt *RedisTracker) Master() (netip.AddrPort, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	m := rt.pickLocked()
	if m == nil {
		return netip.AddrPort{}, false
	}
	if !m.master && !rt.spec.Reader {
		m.standIn = true
	}
	return m.addr, true
}

// pickLocked is the member new connections go to: the master, or for a Reader route the nearest
// healthy replica, falling back to the master.
func (rt *RedisTracker) pickLocked() *member {
	if rt.spec.Reader {
		if r := rt.readerLocked(); r != nil {
			return r
		}
	}
	return rt.masterLocked()
}

// readerLocked is the first member in the panel's order (nearest first) that is a replica with
// its link to the master up.
func (rt *RedisTracker) readerLocked() *member {
	var best *member
	for _, m := range rt.members {
		if m.answered && m.linkUp && !m.master && (best == nil || m.order < best.order) {
			best = m
		}
	}
	return best
}

// isReader reports whether this is a Reader route.
func (rt *RedisTracker) isReader() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.spec.Reader
}

// serves reports whether a connection sent to a (a Reader route's pick) may stay: the member is
// still listed and still answering.
func (rt *RedisTracker) serves(a netip.AddrPort) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	m := rt.members[a]
	return m != nil && (m.answered || m.fails < rt.t.ProbeFall)
}

func (rt *RedisTracker) masterLocked() *member {
	var best *member
	for _, m := range rt.members {
		if m.master && (best == nil || m.order < best.order) {
			best = m
		}
	}
	if best != nil {
		// The handed-over seed or the recorded primary comes before that master in the panel's
		// order and has not been probed yet (its first probe is still in flight): it keeps
		// standing in until it answers. Otherwise whichever probe lands first decides, and a
		// slower first answer of the real master would close the sessions it stood in for.
		for _, a := range []netip.AddrPort{rt.seed, rt.spec.Primary} {
			if c := rt.members[a]; a.IsValid() && c != nil && c != best && !c.probed && c.order < best.order {
				return c
			}
		}
		return best
	}
	if rt.seed.IsValid() {
		if s := rt.members[rt.seed]; s != nil && !s.answered && s.fails < rt.t.ProbeFall {
			return s
		}
	}
	// The recorded primary stands in until it has answered for itself: another member's
	// "slave" says nothing about it.
	if p := rt.members[rt.spec.Primary]; p != nil && !p.answered && p.fails < rt.t.ProbeFall {
		return p
	}
	return nil
}

// Wait returns a master, waiting until ctx ends for one to appear.
func (rt *RedisTracker) Wait(ctx context.Context) (netip.AddrPort, bool) {
	for {
		rt.mu.Lock()
		m := rt.pickLocked()
		if m != nil && !m.master && !rt.spec.Reader {
			m.standIn = true
		}
		ch, stopped := rt.changed, rt.stopped
		rt.mu.Unlock()
		if m != nil {
			return m.addr, true
		}
		if stopped {
			return netip.AddrPort{}, false
		}
		select {
		case <-ctx.Done():
			return netip.AddrPort{}, false
		case <-ch:
		}
	}
}

// seedLostLocked retires the handed-over seed once a probe settled it: confirmed (it answered
// "master" and is the master), or no longer standing in (it answered otherwise, failed, left
// the member list, or another member is the master). In the latter case its sessions are lost,
// provided it was the master in use just before (prev).
func (rt *RedisTracker) seedLostLocked(prev *member) (netip.AddrPort, bool) {
	if !rt.seed.IsValid() {
		return netip.AddrPort{}, false
	}
	sm := rt.members[rt.seed]
	if sm != nil && rt.masterLocked() == sm && !sm.master {
		return netip.AddrPort{}, false // still standing in
	}
	addr := rt.seed
	rt.seed = netip.AddrPort{}
	if prev != nil && prev.addr == addr && !prev.master && (sm == nil || !sm.master || rt.masterLocked() != sm) {
		return addr, true
	}
	return netip.AddrPort{}, false
}

func (rt *RedisTracker) notifyLocked() {
	close(rt.changed)
	rt.changed = make(chan struct{})
}

func (rt *RedisTracker) onLost(a netip.AddrPort) {
	if rt.lost != nil {
		rt.lost(a)
	}
}

// probe keeps one connection to m and asks ROLE every interval until stop closes.
func (rt *RedisTracker) probe(m *member, stop chan struct{}) {
	var c *valkey.Conn
	defer func() {
		if c != nil {
			_ = c.Close()
		}
	}()
	tick := time.NewTimer(0)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
		case <-m.kick:
			if !tick.Stop() {
				select {
				case <-tick.C:
				default:
				}
			}
		}
		rt.mu.Lock()
		user, pass := rt.spec.User, rt.spec.Password
		rt.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), rt.t.ProbeTimeout)
		role, linkUp, authErr, err := rt.ask(ctx, &c, m.addr, user, pass)
		cancel()
		if err != nil && c != nil {
			_ = c.Close()
			c = nil
		}
		select {
		case <-stop:
			return
		default:
		}
		rt.result(m, role, linkUp, authErr, err)
		tick.Reset(rt.t.ProbeInterval)
	}
}

// ask runs one ROLE exchange on *c, connecting (and authenticating) first when needed.
//
// linkUp is true for a replica whose ROLE reply reports its link to the master as "connected"
// (the fourth element: connect, connecting, sync, connected, handshake).
func (rt *RedisTracker) ask(ctx context.Context, c **valkey.Conn, addr netip.AddrPort, user, pass string) (role string, linkUp, authErr bool, err error) {
	if *c == nil {
		nc, err := rt.dial(ctx, addr)
		if err != nil {
			return "", false, false, err
		}
		vc := valkey.NewConn(ctx, nc)
		if pass != "" {
			if err := vc.Auth(user, pass); err != nil {
				_ = vc.Close()
				return "", false, strings.Contains(err.Error(), "authentication failed"), err
			}
		}
		*c = vc
	}
	(*c).Reset(ctx)
	r, err := (*c).Do(valkey.Args("ROLE")...)
	if err != nil {
		return "", false, false, err
	}
	if r.GetError() != "" {
		// NOAUTH/NOPERM: the probe user is missing or the credentials are not known yet.
		e := r.GetError()
		return "", false, strings.HasPrefix(e, "NOAUTH") || strings.HasPrefix(e, "NOPERM") || strings.HasPrefix(e, "WRONGPASS"), errors.New("ROLE: " + firstWord(e))
	}
	if !r.GetIsArray() || len(r.GetArray()) == 0 {
		return "", false, false, errors.New("ROLE: unexpected reply")
	}
	arr := r.GetArray()
	role = strings.ToLower(string(arr[0].GetStr()))
	if len(arr) >= 4 {
		linkUp = strings.EqualFold(string(arr[3].GetStr()), "connected")
	}
	return role, linkUp, false, nil
}

func firstWord(s string) string {
	if i := strings.IndexByte(s, ' '); i > 0 {
		return s[:i]
	}
	return s
}

func (rt *RedisTracker) result(m *member, role string, linkUp, authErr bool, err error) {
	rt.mu.Lock()
	if rt.stopped || rt.members[m.addr] != m {
		rt.mu.Unlock()
		return
	}
	if rt.spec.Reader {
		rt.resultReaderLocked(m, role, linkUp, authErr, err)
		return
	}
	was := m.master
	prev := rt.masterLocked()
	m.probed = true
	switch {
	case err == nil:
		m.fails, m.authErr = 0, false
		m.role, m.answered = role, true
		m.master = role == "master"
	case authErr:
		// Not an answer about the role: the member may well be the master. It is neither
		// confirmed nor ruled out, so it keeps its state until the network says otherwise.
		if !m.authErr {
			rt.log.Warn("redis probe cannot authenticate; the member's role is unknown", "member", m.addr.String())
		}
		m.authErr = true
	default:
		m.fails++
		if m.fails >= rt.t.ProbeFall {
			m.master, m.answered = false, false
			m.role = ""
		}
	}
	rt.seedLostLocked(prev)
	cur := rt.masterLocked()
	// A member that only stood in (the recorded or handed-over primary, before any answer)
	// received sessions too: once it answers that it is not the master, or is marked down,
	// they are closed like a demoted master's.
	standIn := m.standIn && !m.master && (m.answered || m.fails >= rt.t.ProbeFall)
	if m.master || standIn {
		m.standIn = false
	}
	// New connections go elsewhere now (another member is the master or comes first, or there
	// is none): the sessions sent to the previous choice are closed, whatever its own probe
	// says (a stand-in whose probe cannot authenticate, a second master).
	var moved *member
	if prev != nil && prev != cur {
		moved = prev
		prev.standIn = false
	}
	if was != m.master || prev != cur {
		rt.notifyLocked()
	}
	rt.mu.Unlock()
	if was && !m.master {
		rt.mu.Lock()
		for _, o := range rt.members {
			if o != m && o.kick != nil {
				select {
				case o.kick <- struct{}{}:
				default:
				}
			}
		}
		rt.mu.Unlock()
		rt.log.Info("redis member is no longer the master; closing its sessions", "member", m.addr.String())
		rt.onLost(m.addr)
	}
	if standIn {
		rt.log.Info("redis member used before its role was known is not the master; closing its sessions", "member", m.addr.String())
		rt.onLost(m.addr)
	}
	if moved != nil && !(moved == m && ((was && !m.master) || standIn)) {
		rt.log.Info("redis connections go to another member now; closing the previous one's sessions", "member", moved.addr.String())
		rt.onLost(moved.addr)
	}
}

// resultReaderLocked is result for a Reader route (rt.mu held; it releases it). The member's
// sessions are closed when it stops answering or its replication link drops: whatever it would
// serve from then on may be stale or nothing.
func (rt *RedisTracker) resultReaderLocked(m *member, role string, linkUp, authErr bool, err error) {
	wasAnswered, wasLinked := m.answered, m.linkUp
	prev := rt.pickLocked()
	m.probed = true
	switch {
	case err == nil:
		m.fails, m.authErr = 0, false
		m.role, m.answered = role, true
		m.master = role == "master"
		m.linkUp = linkUp && !m.master
	case authErr:
		if !m.authErr {
			rt.log.Warn("redis probe cannot authenticate; the member's role is unknown", "member", m.addr.String())
		}
		m.authErr = true
	default:
		m.fails++
		if m.fails >= rt.t.ProbeFall {
			m.master, m.answered, m.linkUp = false, false, false
			m.role = ""
		}
	}
	if prev != rt.pickLocked() {
		rt.notifyLocked()
	}
	closed := (wasAnswered && !m.answered) || (wasLinked && !m.linkUp && m.role != "master")
	rt.mu.Unlock()
	if closed {
		rt.log.Info("redis read member stopped serving reads; closing its sessions", "member", m.addr.String())
		rt.onLost(m.addr)
	}
}

// redisGroup is a route's tracker plus the sessions sent to each member.
type redisGroup struct {
	r  *route
	rt *RedisTracker

	mu       sync.Mutex
	sessions map[netip.AddrPort]map[*session]struct{}
}

func newRedisGroup(f *Forwarder, r *route, spec RedisSpec, seed netip.AddrPort) *redisGroup {
	g := &redisGroup{r: r, sessions: map[netip.AddrPort]map[*session]struct{}{}}
	g.rt = NewRedisTracker(TrackerConfig{
		Timing: f.t, Log: f.cfg.Log.With("route", r.key),
		Dial: func(ctx context.Context, addr netip.AddrPort) (net.Conn, error) { return f.dial(ctx, addr) },
		Lost: g.lost, Seed: seed,
	}, spec)
	return g
}

func (g *redisGroup) update(spec RedisSpec) { g.rt.Update(spec) }
func (g *redisGroup) stop()                 { g.rt.Stop() }

func (g *redisGroup) current() *member {
	a, ok := g.rt.Peek()
	if !ok {
		return nil
	}
	return &member{addr: a}
}

// connect dials the master, waiting up to Hold for one when there is none. A dial that fails
// waits for the next change of master (or a short pause) and tries again within Hold.
func (g *redisGroup) connect() (*net.TCPConn, *member) {
	f := g.r.f
	var ctx context.Context
	var cancel context.CancelFunc
	for {
		a, ok := g.rt.Master()
		if ok {
			c, err := f.dial(context.Background(), a)
			if err == nil {
				return c, &member{addr: a}
			}
			g.r.dialErrors.Add(1)
			f.cfg.Log.Debug("forwarder dial", "route", g.r.key, "member", a.String(), "err", err)
		}
		if g.rt.Stopped() {
			return nil, nil // the route is gone: nothing will become master here
		}
		if ctx == nil {
			ctx, cancel = context.WithTimeout(context.Background(), f.t.Hold)
			defer cancel()
		}
		wctx, wcancel := context.WithTimeout(ctx, 200*time.Millisecond)
		if ok {
			g.rt.waitChange(wctx) // the dial failed: the same master again would spin
		} else {
			g.rt.Wait(wctx)
		}
		wcancel()
		if ctx.Err() != nil {
			return nil, nil
		}
	}
}

// register files s under its member, unless that member stopped being the master meanwhile.
func (g *redisGroup) register(s *session) bool {
	g.mu.Lock()
	if g.sessions[s.member.addr] == nil {
		g.sessions[s.member.addr] = map[*session]struct{}{}
	}
	g.sessions[s.member.addr][s] = struct{}{}
	g.mu.Unlock()
	if g.rt.isReader() {
		// Any member that still serves is fine for a read, not only the first choice.
		if !g.rt.serves(s.member.addr) {
			g.unregister(s)
			return false
		}
		return true
	}
	if a, ok := g.rt.Master(); !ok || a != s.member.addr {
		g.unregister(s)
		return false
	}
	return true
}

func (g *redisGroup) unregister(s *session) {
	g.mu.Lock()
	delete(g.sessions[s.member.addr], s)
	if len(g.sessions[s.member.addr]) == 0 {
		delete(g.sessions, s.member.addr)
	}
	g.mu.Unlock()
}

// lost closes every session sent to a member that is no longer the master.
func (g *redisGroup) lost(a netip.AddrPort) {
	g.mu.Lock()
	ss := make([]*session, 0, len(g.sessions[a]))
	for s := range g.sessions[a] {
		ss = append(ss, s)
	}
	g.mu.Unlock()
	for _, s := range ss {
		s.close()
	}
}
