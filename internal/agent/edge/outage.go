package edge

import (
	"sort"
	"sync"
	"time"
)

const (
	// outageRetention is how long an ended outage is still reported, so a heartbeat gap or a
	// panel restart does not lose it.
	outageRetention = 10 * time.Minute
	// maxEndedOutages bounds the ended outages kept however many hosts flap, and
	// maxOpenOutages the ongoing ones. An ongoing outage is never dropped to make room: when a
	// link goes, every host behind it is out at once, and dropping the oldest for the newest
	// would start each of them over before any had lasted an alert rule's window.
	maxEndedOutages = 64
	maxOpenOutages  = 1024
	// outageRejoin: a host that loses its backends again this soon after getting one back is
	// still in the same outage. A lossy link lets a check through now and then; reported as
	// separate short outages, none of them would reach an alert rule's window.
	outageRejoin = time.Minute
)

// BackendOutage is one period during which a host's pool had no usable backend. Until is the
// zero time while it lasts.
type BackendOutage struct {
	ServiceID, EnvironmentID, Host string
	Backends                       int // size of the pool, none of them usable
	Since, Until                   time.Time
	NoBackendResponses             int64 // 503 pages answered for lack of a backend
	Reason                         string
}

// outageRef ties a pool to its host in the tracker. It is replaced on every Apply, never mutated.
type outageRef struct {
	tr           *outageTracker
	host         string
	service, env string
	wake         bool
}

type outageRec struct {
	BackendOutage
	pool *pool // set while open: the pool whose state is judged
}

// outageTracker is keyed by host so an outage survives the pool being rebuilt by a table apply.
// Lock order: tracker.mu, then pool.mu. Nothing takes them the other way round.
type outageTracker struct {
	mu   sync.Mutex
	open map[string]*outageRec
	recs []*outageRec // every record, open and ended
}

func newOutageTracker() *outageTracker { return &outageTracker{open: map[string]*outageRec{}} }

// usableLocked mirrors pickGeo: a backend is usable when healthy or in the fail-open case.
func (p *pool) usable(now time.Time) (usable bool, n int, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, b := range p.backends {
		if (!b.unhealthy && !now.Before(b.downUntil)) || (b.unhealthy && b.slow && !now.Before(b.downUntil)) {
			usable = true
		}
	}
	return usable, len(p.backends), p.lastReason
}

// down notes that the pool may have lost its last usable backend (an active check failed, or a
// request found none). answered counts a 503 page for this outage.
func (r *outageRef) down(p *pool, now time.Time, answered bool) {
	if r == nil {
		return
	}
	t := r.tr
	t.mu.Lock()
	defer t.mu.Unlock()
	o := t.open[r.host]
	if r.wake {
		t.closeLocked(o, r.host, now)
		return
	}
	if o != nil && o.pool != p {
		return // a request of a pool that a newer table replaced
	}
	usable, n, reason := p.usable(now)
	if n == 0 {
		t.closeLocked(o, r.host, now)
		return
	}
	if usable {
		return // still serving (or the passive hold expired): that is not evidence of recovery
	}
	if reason == "" {
		reason = "connect"
	}
	if o == nil {
		t.pruneLocked(now)
		if o = t.rejoinLocked(r.host, now); o != nil {
			o.Until, o.pool = time.Time{}, p
		} else if len(t.open) >= maxOpenOutages {
			return // more hosts than any ingress serves; the ones recorded keep counting
		} else {
			o = &outageRec{BackendOutage: BackendOutage{Host: r.host, Since: now}, pool: p}
			t.recs = append(t.recs, o)
		}
		t.open[r.host] = o
		p.outOpen.Store(true)
		t.capLocked()
	}
	o.ServiceID, o.EnvironmentID, o.Backends, o.Reason = r.service, r.env, n, reason
	if answered {
		o.NoBackendResponses++
	}
}

// up is positive evidence: a check passed or a request reached a backend.
func (r *outageRef) up(now time.Time) {
	if r == nil {
		return
	}
	r.tr.mu.Lock()
	defer r.tr.mu.Unlock()
	r.tr.closeLocked(r.tr.open[r.host], r.host, now)
}

// rejoinLocked is the host's outage that ended less than outageRejoin ago, if any.
func (t *outageTracker) rejoinLocked(host string, now time.Time) *outageRec {
	for _, o := range t.recs {
		if o.Host == host && !o.Until.IsZero() && now.Sub(o.Until) < outageRejoin {
			return o
		}
	}
	return nil
}

func (t *outageTracker) closeLocked(o *outageRec, host string, now time.Time) {
	if o == nil {
		return
	}
	o.Until = now
	if o.pool != nil {
		o.pool.outOpen.Store(false)
		o.pool = nil
	}
	delete(t.open, host)
}

// pruneLocked forgets ended outages past retention.
func (t *outageTracker) pruneLocked(now time.Time) {
	kept := t.recs[:0]
	for _, o := range t.recs {
		if !o.Until.IsZero() && now.Sub(o.Until) > outageRetention {
			continue
		}
		kept = append(kept, o)
	}
	clear(t.recs[len(kept):])
	t.recs = kept
}

// capLocked drops the oldest ended records past the bound. Ongoing ones stay.
func (t *outageTracker) capLocked() {
	for {
		ended, drop := 0, -1
		for i, o := range t.recs {
			if o.Until.IsZero() {
				continue
			}
			ended++
			if drop < 0 || o.Until.Before(t.recs[drop].Until) {
				drop = i
			}
		}
		if ended <= maxEndedOutages {
			return
		}
		t.recs = append(t.recs[:drop], t.recs[drop+1:]...)
	}
}

// settleLocked ends the open outages of hosts without an active check whose backends can be
// tried again (the passive hold is over). Nothing probes such a pool: without this an outage
// opened by one failed request would stay open until the next visitor happened to succeed,
// long after the backend was back. If it is still unreachable, the next request reopens the
// same outage (rejoinLocked).
func (t *outageTracker) settleLocked(now time.Time) {
	for host, o := range t.open {
		if o.pool == nil || o.pool.health != "" {
			continue
		}
		if usable, _, _ := o.pool.usable(now); usable {
			t.closeLocked(o, host, now)
		}
	}
}

// sync follows a table apply: an open outage ends when its host left the table, lost its
// backends or became a wake host, and moves to the new pool otherwise.
func (t *outageTracker) sync(hosts map[string]*pool, wake map[string]bool, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for host, o := range t.open {
		p := hosts[host]
		if p == nil || wake[host] || len(p.backends) == 0 {
			t.closeLocked(o, host, now)
			continue
		}
		if o.pool != p {
			o.pool.outOpen.Store(false)
			o.pool = p
			p.outOpen.Store(true)
		}
		o.Backends = len(p.backends)
	}
}

// BackendOutages lists the host pools that had no usable backend: ongoing first, then the
// ended ones that are still retained, each newest first.
func (s *Server) BackendOutages(now time.Time) []BackendOutage {
	t := s.outages
	t.mu.Lock()
	defer t.mu.Unlock()
	t.settleLocked(now)
	t.pruneLocked(now)
	t.capLocked()
	out := make([]BackendOutage, 0, len(t.recs))
	for _, o := range t.recs {
		out = append(out, o.BackendOutage)
	}
	sort.SliceStable(out, func(i, j int) bool {
		oi, oj := out[i].Until.IsZero(), out[j].Until.IsZero()
		if oi != oj {
			return oi
		}
		if oi {
			return out[i].Since.After(out[j].Since)
		}
		return out[i].Until.After(out[j].Until)
	})
	return out
}
