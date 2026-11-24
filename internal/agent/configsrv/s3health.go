package configsrv

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// Member health of the S3 gateway (s3gateway.go). One agent-wide record per member address, so
// the environments of one project (and every connection) share the probes. A member that was
// never probed counts as up with an unknown latency: the first connection must not wait for a
// probe. docs/ARCHITECTURE.md "Object storage gateway".
const (
	defaultS3ProbeEvery = 2 * time.Second
	s3ProbeTimeout      = 3 * time.Second
	s3DownAfter         = 2 // consecutive failed probes; one success brings a member back
	// A member counts as equally near when its latency is within s3LatencyFactor of the best
	// one's (or within s3LatencyFloor, so sub-millisecond noise does not pick a favourite).
	s3LatencyFactor = 1.5
	s3LatencyFloor  = 2 * time.Millisecond
	// A responded connection is cut when its member goes down only if it has been silent for
	// this many probe intervals: a transfer that is still moving survives a /ready blip.
	s3StallIntervals = 2
)

type s3Health struct {
	up       bool
	fails    int
	ewma     time.Duration // 0: unknown
	sessions map[*s3Session]struct{}
	// heldUntil: a failed dial keeps the member down this long even if a probe answers, so a
	// member whose port refuses while its health check still passes does not flap back at once.
	heldUntil time.Time
}

func (s *Server) s3ProbeEvery() time.Duration {
	if s.cfg.S3ProbeEvery > 0 {
		return s.cfg.S3ProbeEvery
	}
	return defaultS3ProbeEvery
}

// s3HealthLocked returns the member's record (hmu held).
func (s *Server) s3HealthLocked(addr string) *s3Health {
	h := s.s3h[addr]
	if h == nil {
		h = &s3Health{up: true, sessions: map[*s3Session]struct{}{}}
		s.s3h[addr] = h
	}
	return h
}

func (s *Server) s3State(addr string) (bool, time.Duration) {
	s.hmu.Lock()
	defer s.hmu.Unlock()
	h := s.s3HealthLocked(addr)
	return h.up, h.ewma
}

// s3DialFailed takes the member out of rotation at once: connections must not keep choosing a
// member that just refused one. The next successful probe brings it back. Existing connections
// are left to the probes, since a failed dial alone is weak evidence about them.
func (s *Server) s3DialFailed(addr string) {
	s.hmu.Lock()
	h := s.s3HealthLocked(addr)
	h.up = false
	if h.fails < s3DownAfter {
		h.fails = s3DownAfter
	}
	h.heldUntil = s.cfg.Now().Add(2 * s.s3ProbeEvery())
	s.hmu.Unlock()
}

// s3Probed records one probe result. A member that went down loses the connections that cannot
// be saved: those that have not answered yet (they are replayed elsewhere) and stalled ones.
func (s *Server) s3Probed(addr string, took time.Duration, err error) {
	var cut []*s3Session
	s.hmu.Lock()
	h := s.s3HealthLocked(addr)
	if err == nil {
		if s.cfg.Now().Before(h.heldUntil) {
			s.hmu.Unlock()
			return // a dial failed moments ago: one answered probe does not undo it
		}
		h.fails, h.up = 0, true
		if h.ewma == 0 {
			h.ewma = max(took, time.Microsecond)
		} else {
			h.ewma = max(time.Duration(0.7*float64(h.ewma)+0.3*float64(took)), time.Microsecond)
		}
	} else {
		h.fails++
		if h.fails >= s3DownAfter && h.up {
			h.up = false
			for x := range h.sessions {
				cut = append(cut, x)
			}
		}
	}
	s.hmu.Unlock()
	stall := s3StallIntervals * s.s3ProbeEvery()
	now := s.cfg.Now()
	for _, x := range cut {
		x.dropBackend(addr, stall, now)
	}
}

func (s *Server) probeS3(ctx context.Context, addr string) error {
	if s.cfg.S3Probe != nil {
		return s.cfg.S3Probe(ctx, addr)
	}
	ctx, cancel := context.WithTimeout(ctx, s3ProbeTimeout)
	defer cancel()
	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return s.dialS3(ctx, addr) }}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/ready", nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("ready: %s", resp.Status)
	}
	return nil
}

// s3Addrs lists every member address a cached environment lists (s.mu held).
func (s *Server) s3AddrsLocked() []string {
	seen := map[string]bool{}
	var out []string
	for _, e := range s.envs {
		if e.s3 == nil {
			continue
		}
		for _, m := range e.s3.members {
			a := m.addr.String()
			if !seen[a] && (!m.addr.Addr().IsLoopback() || m.node == s.cfg.NodeID) {
				seen[a] = true
				out = append(out, a)
			}
		}
	}
	sort.Strings(out)
	return out
}

// startS3ProberLocked starts the probe loop the first time an environment lists members.
func (s *Server) startS3ProberLocked() {
	if s.s3probing || s.closed {
		return
	}
	for _, e := range s.envs {
		if e.s3 != nil && len(e.s3.members) > 0 {
			s.s3probing = true
			ctx, cancel := context.WithCancel(context.Background())
			s.s3stop = cancel
			go s.s3ProbeLoop(ctx)
			return
		}
	}
}

func (s *Server) s3ProbeLoop(ctx context.Context) {
	t := time.NewTicker(s.s3ProbeEvery())
	defer t.Stop()
	for {
		s.s3ProbeOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// s3ProbeOnce probes every listed member concurrently and forgets the ones no environment lists.
func (s *Server) s3ProbeOnce(ctx context.Context) {
	s.mu.RLock()
	addrs := s.s3AddrsLocked()
	s.mu.RUnlock()
	var wg sync.WaitGroup
	for _, a := range addrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			err := s.probeS3(ctx, a)
			if ctx.Err() != nil {
				return
			}
			s.s3Probed(a, time.Since(start), err)
		}()
	}
	wg.Wait()
	have := map[string]bool{}
	for _, a := range addrs {
		have[a] = true
	}
	s.hmu.Lock()
	for a, h := range s.s3h {
		if !have[a] && len(h.sessions) == 0 {
			delete(s.s3h, a)
		}
	}
	s.hmu.Unlock()
}

// orderS3 is the order in which a new connection tries the members: healthy ones first, nearest
// tier first (this node, then this region, then the rest), and within a tier those whose
// latency is close to the best one's rotated by rot so they share the load, then the rest of
// the healthy members by latency, and a member that is down only as the last resort (its
// health may be stale). A member with no latency yet sorts after measured ones of its tier.
func orderS3(members []s3Member, state func(addr string) (bool, time.Duration), node, region string, rot uint64) []s3Member {
	return orderS3Tiers(members, state, func(m s3Member) int {
		switch {
		case node != "" && m.node == node:
			return 0
		case region != "" && m.region == region:
			return 1
		}
		return 2
	}, rot)
}

// readTier ranks the members of the read gateway: a read standby on this node, one in this
// region, any other read standby, and last the members that take writes (the source). Within a
// tier the order is orderS3's: health, then latency.
func readTier(node, region string) func(s3Member) int {
	return func(m s3Member) int {
		switch {
		case !m.readOnly:
			return 3
		case node != "" && m.node == node:
			return 0
		case region != "" && m.region == region:
			return 1
		}
		return 2
	}
}

// orderS3Tiers is orderS3 with the tiers given by tier (lower is nearer).
func orderS3Tiers(members []s3Member, state func(addr string) (bool, time.Duration), tier func(s3Member) int, rot uint64) []s3Member {
	type cand struct {
		m    s3Member
		tier int
		lat  time.Duration
		idx  int
	}
	const unknown = time.Duration(1 << 62)
	var up, down []cand
	for i, m := range members {
		ok, lat := state(m.addr.String())
		c := cand{m: m, idx: i, lat: lat}
		if lat == 0 {
			c.lat = unknown
		}
		c.tier = tier(m)
		if ok {
			up = append(up, c)
		} else {
			down = append(down, c)
		}
	}
	sort.SliceStable(up, func(i, j int) bool {
		if up[i].tier != up[j].tier {
			return up[i].tier < up[j].tier
		}
		return up[i].lat < up[j].lat
	})
	out := make([]s3Member, 0, len(members))
	if len(up) > 0 {
		best := up[0]
		n := 1
		for n < len(up) && up[n].tier == best.tier {
			limit := unknown
			if best.lat != unknown {
				limit = max(time.Duration(float64(best.lat)*s3LatencyFactor), best.lat+s3LatencyFloor)
			}
			if up[n].lat > limit {
				break
			}
			n++
		}
		for i := range n {
			out = append(out, up[(i+int(rot%uint64(n)))%n].m)
		}
		for _, c := range up[n:] {
			out = append(out, c.m)
		}
	}
	sort.SliceStable(down, func(i, j int) bool { return down[i].idx < down[j].idx })
	for _, c := range down {
		out = append(out, c.m)
	}
	return out
}

// ---- counters reported in the heartbeat (Heartbeat.s3_gateway) ----

// s3Counter counts what one environment's gateway did with one member since the agent started.
type s3Counter struct{ picks, fails atomic.Int64 }

// s3Count returns the counter of (environment, member address), creating it.
func (s *Server) s3Count(env, addr string) *s3Counter {
	s.hmu.Lock()
	defer s.hmu.Unlock()
	m := s.s3counts[env]
	if m == nil {
		m = map[string]*s3Counter{}
		s.s3counts[env] = m
	}
	c := m[addr]
	if c == nil {
		c = &s3Counter{}
		m[addr] = c
	}
	return c
}

// maxS3StatusEnvs bounds one heartbeat; the excess is cut by environment id.
const maxS3StatusEnvs = 256

// S3GatewayStatus is Heartbeat.s3_gateway: for every environment that lists storage members,
// its open connections and, per member, picks, dial failures, probe latency and health. nil when
// no environment lists any. Counters of environments or members the panel dropped are forgotten
// here, so a member that returns starts from zero.
func (s *Server) S3GatewayStatus() *agentpb.S3GatewayStatus {
	type envView struct {
		id      string
		active  int
		members []s3Member
	}
	var envs []envView
	s.mu.RLock()
	for id, e := range s.envs {
		if e.s3 == nil || len(e.s3.members) == 0 {
			continue
		}
		envs = append(envs, envView{id: id, active: len(s.s3Conns[id]), members: append([]s3Member(nil), e.s3.members...)})
	}
	s.mu.RUnlock()
	if len(envs) == 0 {
		s.hmu.Lock()
		clear(s.s3counts)
		s.hmu.Unlock()
		return nil
	}
	sort.Slice(envs, func(i, j int) bool { return envs[i].id < envs[j].id })
	if len(envs) > maxS3StatusEnvs {
		envs = envs[:maxS3StatusEnvs]
	}
	out := &agentpb.S3GatewayStatus{}
	s.hmu.Lock()
	defer s.hmu.Unlock()
	listed := map[string]map[string]bool{}
	for _, ev := range envs {
		pe := &agentpb.S3GatewayEnv{EnvId: ev.id, ActiveConns: int32(ev.active)}
		listed[ev.id] = map[string]bool{}
		for _, m := range ev.members {
			addr := m.addr.String()
			listed[ev.id][addr] = true
			pm := &agentpb.S3GatewayMember{NodeId: m.node, Up: true}
			if c := s.s3counts[ev.id][addr]; c != nil {
				pm.Picks, pm.DialFailures = c.picks.Load(), c.fails.Load()
			}
			if h := s.s3h[addr]; h != nil {
				pm.Up, pm.ProbeEwmaMicros = h.up, h.ewma.Microseconds()
			}
			pe.Members = append(pe.Members, pm)
		}
		out.Envs = append(out.Envs, pe)
	}
	for env, m := range s.s3counts {
		for addr := range m {
			if !listed[env][addr] {
				delete(m, addr)
			}
		}
		if len(m) == 0 {
			delete(s.s3counts, env)
		}
	}
	return out
}
