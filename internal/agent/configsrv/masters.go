package configsrv

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agentpb"
)

// A replicated Redis/Valkey without HAProxy proxies (ARCHITECTURE "Agent forwarder", bullet
// "Cross-project access is unchanged"): the database gateway entry, the project KV and the
// queues list every member, and the agent follows the master with netfwd's tracker (one
// persistent ROLE probe per member). One tracker per consumer: a database route
// ("db|<env>|<port>"), an environment's KV ("kv|<env>") and its queues ("q|<env>"; one more per
// other cell of a regional project, "q|<env>|<region>"), so an environment only ever reaches the
// members of its own entries. Probe credentials live in
// memory only (the config cache) and never reach a log or an error.

// defaultRedisHold is how long a new connection waits while no member is the master (netfwd's
// Hold).
const defaultRedisHold = 5 * time.Second

var errNoMaster = errors.New("no master")

type redisMember struct {
	addr netip.AddrPort
	node string
}

// redisProbe is an entry's member list and probe credentials (nil: a fixed backend).
type redisProbe struct {
	members    []redisMember
	user, pass string
}

func newRedisProbe(members []*agentpb.DatabaseBackend, p *agentpb.RedisProbe) *redisProbe {
	if len(members) == 0 {
		return nil
	}
	out := &redisProbe{user: p.GetUser(), pass: p.GetPassword()}
	for _, m := range members {
		ap, _ := netip.ParseAddrPort(m.GetAddr()) // validated
		out.members = append(out.members, redisMember{addr: ap, node: m.GetNodeId()})
	}
	return out
}

// sameMembers compares the member sets (order is the panel's preference and follows its
// recorded primary; a failover the tracker already followed must not close sessions again).
func (a *redisProbe) sameMembers(b *redisProbe) bool {
	if a == nil || b == nil {
		return a == b
	}
	if len(a.members) != len(b.members) {
		return false
	}
	set := map[redisMember]int{}
	for _, m := range a.members {
		set[m]++
	}
	for _, m := range b.members {
		if set[m] == 0 {
			return false
		}
		set[m]--
	}
	return true
}

func validateMembers(env string, what string, members []*agentpb.DatabaseBackend) error {
	if len(members) > maxDBBackends {
		return errors.New("config: environment " + env + ": too many " + what + " members")
	}
	for _, b := range members {
		ap, err := netip.ParseAddrPort(b.GetAddr())
		if err != nil || ap.Port() == 0 || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() || b.GetNodeId() == "" {
			return errors.New("config: environment " + env + ": invalid " + what + " member")
		}
	}
	return nil
}

// spec is what the tracker of this node probes: the members dialable from here (a loopback
// address only on its own node), primary standing in until a probe answers.
func (p *redisProbe) spec(nodeID string, primary netip.AddrPort) netfwd.RedisSpec {
	sp := netfwd.RedisSpec{User: p.user, Password: p.pass}
	for _, m := range p.members {
		if m.addr.Addr().IsLoopback() && m.node != nodeID {
			continue
		}
		sp.Members = append(sp.Members, m.addr)
	}
	sp.Primary = primary
	if !sp.Primary.IsValid() && len(sp.Members) > 0 {
		sp.Primary = sp.Members[0]
	}
	return sp
}

func sameSpec(a, b netfwd.RedisSpec) bool {
	if a.User != b.User || a.Password != b.Password || a.Primary != b.Primary || len(a.Members) != len(b.Members) {
		return false
	}
	for i := range a.Members {
		if a.Members[i] != b.Members[i] {
			return false
		}
	}
	return true
}

// masterTracker is a tracker plus the client connections sent to each member: they are closed
// when their member stops being the master (HAProxy's shutdown-sessions).
type masterTracker struct {
	rt   *netfwd.RedisTracker
	spec netfwd.RedisSpec
	// lostHook also runs on a lost member (the queue pool drops its idle connections).
	lostHook func(netip.AddrPort)

	mu    sync.Mutex
	conns map[netip.AddrPort]map[net.Conn]struct{}
}

func (s *Server) newMasterTracker(dial func(ctx context.Context, addr string) (net.Conn, error), spec netfwd.RedisSpec, hook func(netip.AddrPort)) *masterTracker {
	mt := &masterTracker{spec: spec, lostHook: hook, conns: map[netip.AddrPort]map[net.Conn]struct{}{}}
	cfg := netfwd.TrackerConfig{Timing: s.cfg.RedisTiming, Log: s.cfg.Log, Lost: mt.lost}
	if dial != nil {
		cfg.Dial = func(ctx context.Context, a netip.AddrPort) (net.Conn, error) { return dial(ctx, a.String()) }
	}
	mt.rt = netfwd.NewRedisTracker(cfg, spec)
	return mt
}

func (mt *masterTracker) lost(a netip.AddrPort) {
	mt.mu.Lock()
	cs := make([]net.Conn, 0, len(mt.conns[a]))
	for c := range mt.conns[a] {
		cs = append(cs, c)
	}
	mt.mu.Unlock()
	for _, c := range cs {
		_ = c.Close()
	}
	if mt.lostHook != nil {
		mt.lostHook(a)
	}
}

// register files c under member a, unless a stopped being the master meanwhile.
func (mt *masterTracker) register(c net.Conn, a netip.AddrPort) bool {
	mt.mu.Lock()
	if mt.conns[a] == nil {
		mt.conns[a] = map[net.Conn]struct{}{}
	}
	mt.conns[a][c] = struct{}{}
	mt.mu.Unlock()
	if m, ok := mt.rt.Master(); !ok || m != a {
		mt.unregister(c, a)
		return false
	}
	return true
}

func (mt *masterTracker) unregister(c net.Conn, a netip.AddrPort) {
	mt.mu.Lock()
	delete(mt.conns[a], c)
	if len(mt.conns[a]) == 0 {
		delete(mt.conns, a)
	}
	mt.mu.Unlock()
}

// isMaster reports whether a is still the member new connections go to.
func (mt *masterTracker) isMaster(a netip.AddrPort) bool {
	m, ok := mt.rt.Master()
	return ok && m == a
}

func (s *Server) redisHold() time.Duration {
	if s.cfg.RedisTiming.Hold > 0 {
		return s.cfg.RedisTiming.Hold
	}
	return defaultRedisHold
}

// master returns the cached master, waiting up to the hold (and ctx) for one.
func (s *Server) master(ctx context.Context, mt *masterTracker) (netip.AddrPort, error) {
	if a, ok := mt.rt.Master(); ok {
		return a, nil
	}
	wctx, cancel := context.WithTimeout(ctx, s.redisHold())
	defer cancel()
	if a, ok := mt.rt.Wait(wctx); ok {
		return a, nil
	}
	return netip.AddrPort{}, errNoMaster
}

// connectMaster dials the cached master; with none (or when the dial fails) it waits for the
// next change of master within the hold. Nothing is probed on the caller's behalf.
func (s *Server) connectMaster(mt *masterTracker, dial func(ctx context.Context, addr string) (net.Conn, error)) (net.Conn, netip.AddrPort, bool) {
	deadline := time.Now().Add(s.redisHold())
	for {
		a, ok := mt.rt.Master()
		if ok {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			c, err := dial(ctx, a.String())
			cancel()
			if err == nil {
				return c, a, true
			}
			s.cfg.Log.Debug("redis master dial", "member", a.String(), "err", err)
		}
		left := time.Until(deadline)
		if left <= 0 || mt.rt.Stopped() {
			// A stopped tracker (its entry went) answers Wait at once: give up, do not spin.
			return nil, netip.AddrPort{}, false
		}
		step := min(left, 200*time.Millisecond)
		if ok {
			time.Sleep(step) // the dial failed: Wait would return the same master at once
			continue
		}
		wctx, cancel := context.WithTimeout(context.Background(), step)
		mt.rt.Wait(wctx)
		cancel()
	}
}

func dbTrackerKey(env string, port int) string { return "db|" + env + "|" + strconv.Itoa(port) }
func kvTrackerKey(env string) string           { return "kv|" + env }
func qTrackerKey(env string) string            { return "q|" + env }

type wantTracker struct {
	spec netfwd.RedisSpec
	dial func(ctx context.Context, addr string) (net.Conn, error)
	hook func(netip.AddrPort)
}

// syncTrackersLocked starts, updates and stops the trackers the cached entries need.
func (s *Server) syncTrackersLocked() {
	want := map[string]wantTracker{}
	if !s.closed {
		for id, e := range s.envs {
			for port, r := range e.dbs {
				if r.redis != nil {
					want[dbTrackerKey(id, port)] = wantTracker{spec: r.redis.spec(s.cfg.NodeID, netip.AddrPort{}), dial: s.cfg.DBDial}
				}
			}
			if e.kv != nil && e.kv.redis != nil {
				want[kvTrackerKey(id)] = wantTracker{spec: e.kv.redis.spec(s.cfg.NodeID, parseAddrPort(e.kv.backend)), dial: s.cfg.KVDial}
			}
			if e.q != nil {
				for _, c := range e.q.allCells() {
					if c.redis != nil {
						want[e.q.trackerKey(c)] = wantTracker{spec: c.redis.spec(s.cfg.NodeID, parseAddrPort(c.backend)), dial: s.cfg.KVDial,
							hook: s.vpool.dropBackend}
					}
				}
			}
		}
	}
	for k, mt := range s.trackers {
		if _, ok := want[k]; !ok {
			mt.rt.Stop()
			delete(s.trackers, k)
		}
	}
	for k, w := range want {
		mt := s.trackers[k]
		if mt == nil {
			s.trackers[k] = s.newMasterTracker(w.dial, w.spec, w.hook)
			continue
		}
		if !sameSpec(mt.spec, w.spec) {
			mt.spec = w.spec
			mt.rt.Update(w.spec) // a lost master's sessions close through the callback
		}
	}
}

func parseAddrPort(s string) netip.AddrPort {
	ap, _ := netip.ParseAddrPort(s)
	return ap
}
