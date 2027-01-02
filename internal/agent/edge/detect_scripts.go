package edge

import (
	"hash/maphash"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
)

// scriptEvidence is what an environment showed of serving scripts. A missing script there is a
// missing page; anywhere else it is a probe. One answer proves little: a wildcard route answers
// for /search/x.php as well. So the whole environment counts only after several clients got several
// scripts within a day; until then a client that was served some is believed about that directory,
// for itself.
type scriptEvidence struct {
	// until is the minute up to which the environment counts as serving scripts.
	until atomic.Uint32
	mu    sync.Mutex
	seen  [scriptMaxSeen]scriptSeen
}

type scriptSeen struct {
	client    netip.Addr
	dir, path uint64
	minute, n uint32
}

const (
	scriptMaxSeen = 32 // per environment
	scriptWindow  = 24 * 60
	scriptClients = 3
	scriptPaths   = 3
	scriptOwn     = 3 // answers that make a client's own directory one with scripts
)

var scriptSeed = maphash.MakeSeed()

func scriptHashes(lower string) (dir, path uint64) {
	return maphash.String(scriptSeed, lower[:strings.LastIndexByte(lower, '/')+1]), maphash.String(scriptSeed, lower)
}

// add notes that a client was served a script.
func (s *scriptEvidence) add(client netip.Addr, lower string, m uint32) {
	// A site known for it is asked again only in the second half of the window.
	if s.until.Load() > m+scriptWindow/2 {
		return
	}
	dir, path := scriptHashes(lower)
	s.mu.Lock()
	defer s.mu.Unlock()
	at := 0
	for i := range s.seen {
		e := &s.seen[i]
		if e.client == client && e.path == path {
			at = i
			break
		}
		if e.minute < s.seen[at].minute {
			at = i
		}
	}
	e := &s.seen[at]
	if e.client != client || e.path != path || !e.fresh(m) {
		*e = scriptSeen{client: client, dir: dir, path: path}
	}
	e.minute = m
	e.n++
	clients, paths := map[netip.Addr]bool{}, map[uint64]bool{}
	for i := range s.seen {
		if e := &s.seen[i]; e.fresh(m) {
			clients[e.client], paths[e.path] = true, true
		}
	}
	if len(clients) >= scriptClients && len(paths) >= scriptPaths {
		s.until.Store(m + scriptWindow)
		s.seen = [scriptMaxSeen]scriptSeen{} // what extends it must be new
	}
}

func (e *scriptSeen) fresh(m uint32) bool { return e.n > 0 && m < e.minute+scriptWindow }

// servesHere reports whether a missing script under this path is a missing page.
func (s *scriptEvidence) servesHere(client netip.Addr, lower string, m uint32) bool {
	if m < s.until.Load() {
		return true
	}
	if !scriptedPath(lower) {
		return false
	}
	dir, _ := scriptHashes(lower)
	s.mu.Lock()
	defer s.mu.Unlock()
	n := uint32(0)
	for i := range s.seen {
		if e := &s.seen[i]; e.client == client && e.dir == dir && e.fresh(m) {
			n += e.n
		}
	}
	return n >= scriptOwn
}
