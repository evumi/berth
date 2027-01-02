package edge

import (
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Graded checks (docs/WAF.md "Graded checks"): with attack_mode.adaptive the visitor's standing in
// attack detection decides whether they are asked, and for how much work. Standing is only read
// here: passing a check never improves it, and failing one never makes it worse.

const (
	powLightDifficulty = core.AttackModeMinDifficulty
	// powPagesPerMinute is how many pages a client with a standing gets before it is turned away
	// with a short answer instead.
	powPagesPerMinute = 20
)

// standing is the level that attack detection gives a client now, 0 to 3. In enforce mode 3 does
// not occur: a ban is refused before this.
func (d *detector) standing(h *hostDetect, client netip.Addr) int {
	k := detKey{h.scope, client}
	sh := d.shard(k)
	if sh.n.Load() == 0 {
		return 0
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	rec := sh.records[k]
	if rec == nil {
		return 0
	}
	return rec.standing(d.now(), h.enforce)
}

func (r *detRecord) standing(now time.Time, enforce bool) int {
	switch {
	case now.Before(r.quietUntil):
		if enforce {
			return 0 // the ban was lifted
		}
		return 3
	case r.level >= 2 && now.Before(r.limitUntil):
		return 2
	case r.rank(now, minuteOf(now)) > 0:
		return 1
	}
	return 0
}

// pageTurnedAway counts a page for a client that has a standing. Others are not counted: in a spike
// their records would push out those of the suspicious ones, and a single missing page makes a
// record, which must not limit everybody behind a shared address.
func (d *detector) pageTurnedAway(h *hostDetect, client netip.Addr) bool {
	k := detKey{h.scope, client}
	sh := d.shard(k)
	if sh.n.Load() == 0 {
		return false
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	rec := sh.records[k]
	now := d.now()
	if rec == nil || rec.standing(now, h.enforce) == 0 {
		return false
	}
	if m := minuteOf(now); rec.pageMinute != m {
		rec.pageMinute, rec.pages = m, 0
	}
	if rec.pages >= powPagesPerMinute {
		return true
	}
	rec.pages++
	return false
}

// gradedDifficulty is what a client at level has to solve, 0 for nothing. Only opening a page is
// asked of a client that is merely watched: weak signs must not break an application's requests.
func gradedDifficulty(level, full int, page bool) int {
	switch {
	case level >= 3:
		return min(full+2, core.AttackModeMaxDifficulty)
	case level == 2:
		return full
	case level == 1 && page:
		return powLightDifficulty
	}
	return 0
}

// The indexes of checkCounts, in the order of core.CheckKinds.
const (
	checkPages = iota
	checkLight
	checkFull
	checkRefused
	checkWouldLight
	checkWouldFull
	checkWouldRefuse
	checkPassedLight
	checkPassedFull
	checkFailed
	checkObserved
	checkKinds
)

// checkCounts is what an environment's checks did since the last heartbeat.
type checkCounts struct {
	org, env string
	n        [checkKinds]atomic.Uint64
}

func (c *checkCounts) add(kind int) {
	if c != nil {
		c.n[kind].Add(1)
	}
}

type checkTally struct {
	mu   sync.Mutex
	envs map[[2]string]*checkCounts
	// unsent: what a broken stream gave back, still for the hour it was counted in.
	unsent []*agentpb.EdgeCheckDelta
}

// maxUnsentChecks bounds what is kept while the panel is away: a day of 170 environments.
const maxUnsentChecks = 4096

func (t *checkTally) of(org, env string) *checkCounts {
	if org == "" || env == "" {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	k := [2]string{org, env}
	c := t.envs[k]
	if c == nil {
		if t.envs == nil {
			t.envs = map[[2]string]*checkCounts{}
		}
		c = &checkCounts{org: org, env: env}
		t.envs[k] = c
	}
	return c
}

// keep forgets the environments that no host uses any more, once their counts are sent.
func (t *checkTally) keep(tab *table) {
	used := map[*checkCounts]bool{}
	for _, e := range tab.hosts {
		used[e.checks] = true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
next:
	for k, c := range t.envs {
		if used[c] {
			continue
		}
		for i := range c.n {
			if c.n[i].Load() > 0 {
				continue next
			}
		}
		delete(t.envs, k)
	}
}

// DrainCheckDeltas takes what was counted since the last call. Heartbeats are seconds apart, so
// all of it is put down to the current hour.
func (s *Server) DrainCheckDeltas() []*agentpb.EdgeCheckDelta {
	t, hour := &s.checks, s.cfg.Now().UTC().Truncate(time.Hour).Unix()
	kinds := core.CheckKinds()
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.unsent
	t.unsent = nil
	for _, c := range t.envs {
		var counts map[string]uint64
		for i := range c.n {
			if n := c.n[i].Swap(0); n > 0 {
				if counts == nil {
					counts = map[string]uint64{}
				}
				counts[kinds[i]] = n
			}
		}
		if counts != nil {
			out = append(out, &agentpb.EdgeCheckDelta{OrgId: c.org, EnvironmentId: c.env, HourUnix: hour, Counts: counts})
		}
	}
	return out
}

// RequeueCheckDeltas takes back what could not be sent. Counts of the same hour are added up, and
// the oldest go first when there are too many.
func (s *Server) RequeueCheckDeltas(ds []*agentpb.EdgeCheckDelta) {
	t := &s.checks
	t.mu.Lock()
	defer t.mu.Unlock()
	type key struct {
		org, env string
		hour     int64
	}
	at := map[key]*agentpb.EdgeCheckDelta{}
	all := append(ds[:len(ds):len(ds)], t.unsent...)
	t.unsent = nil
	for _, d := range all {
		k := key{d.GetOrgId(), d.GetEnvironmentId(), d.GetHourUnix()}
		if have := at[k]; have != nil {
			for kind, n := range d.GetCounts() {
				have.Counts[kind] += n
			}
			continue
		}
		at[k] = d
		t.unsent = append(t.unsent, d)
	}
	if over := len(t.unsent) - maxUnsentChecks; over > 0 {
		t.unsent = t.unsent[over:]
	}
}

// renewable says whether a response may carry a renewed clearance: pages and the requests of
// scripts. Files are left out, because a cache between here and the visitor may keep them.
func renewable(r *http.Request) bool {
	return wantsHTML(r) || r.Header.Get("Sec-Fetch-Dest") == "empty"
}
