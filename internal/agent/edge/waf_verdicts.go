package edge

import (
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

// wafVerdicts remembers what the engine said about a request. The same request gets the same
// verdict (wafengine.TestVerdictsAreRepeatable), and the rules are by far the most expensive part
// of serving one: a page many people open, or a flood that repeats a request from many
// addresses, costs the engine one inspection a minute. Only a hash of the request is kept.
type wafVerdicts struct{ shards [16]wafVerdictShard }

type wafVerdictShard struct {
	mu sync.Mutex
	// Two generations: a full one becomes the old one, and the old one is dropped whole.
	now, old map[wafRequestKey]wafKnown
}

type wafRequestKey [sha256.Size]byte

type wafKnown struct {
	action  string
	matches []core.WAFMatch
	until   time.Time
}

const (
	wafVerdictTTL   = time.Minute // after an engine update, what the old one said is soon gone
	wafVerdictShare = 1024        // requests in one generation of a shard: 32,768 in all, 3 MB
)

func (c *wafVerdicts) get(k wafRequestKey, now time.Time) (wafwire.Verdict, bool) {
	s := &c.shards[k[0]%16]
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.now[k]
	if !ok {
		v, ok = s.old[k]
	}
	if !ok || !now.Before(v.until) {
		return wafwire.Verdict{}, false
	}
	return wafwire.Verdict{Action: v.action, Matches: v.matches}, true
}

func (c *wafVerdicts) put(k wafRequestKey, v wafwire.Verdict, now time.Time) {
	s := &c.shards[k[0]%16]
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.now == nil || len(s.now) >= wafVerdictShare {
		s.old, s.now = s.now, make(map[wafRequestKey]wafKnown, 64)
	}
	s.now[k] = wafKnown{v.Action, v.Matches, now.Add(wafVerdictTTL)}
}

// wafKey hashes everything the engine is shown, except the client's address, which no rule reads,
// and the numbers that proxies give each request.
func wafKey(r *wafwire.Request) (k wafRequestKey) {
	b := make([]byte, 0, 2048)
	add := func(s string) {
		b = binary.AppendUvarint(b, uint64(len(s)))
		b = append(b, s...)
	}
	for _, s := range [...]string{r.ProfileID, r.Method, r.URI, r.Protocol, r.Host} {
		add(s)
	}
	// Every length is in the key, and the body's with them: a body could otherwise be made to read
	// like the last header of another request, and lend it its verdict.
	cut := uint64(0)
	if r.Truncated {
		cut = 1
	}
	b = binary.AppendUvarint(b, cut)
	b = binary.AppendUvarint(b, uint64(len(r.Body)))
	b = binary.AppendUvarint(b, uint64(len(r.Headers)))
	for _, name := range slices.Sorted(maps.Keys(r.Headers)) {
		add(name)
		vs := r.Headers[name]
		b = binary.AppendUvarint(b, uint64(len(vs)))
		for _, v := range vs {
			if harmlessNumber(name, v) {
				v = ""
			}
			add(v)
		}
	}
	h := sha256.New()
	h.Write(b)
	h.Write(r.Body)
	h.Sum(k[:0])
	return k
}

// harmlessNumber reports a header that differs in every request or for every client and holds
// nothing but an address or a number, which no rule has anything against. Anything else in such a
// header counts as part of the request.
func harmlessNumber(name, v string) bool {
	if len(v) == 0 || len(v) > 200 {
		return false
	}
	var also string
	switch name {
	case "X-Forwarded-For", "X-Real-Ip", "Cf-Connecting-Ip", "True-Client-Ip":
		also = ".:, "
	case "X-Request-Id", "X-Correlation-Id", "Traceparent", "X-B3-Traceid", "X-B3-Spanid":
		also = "-"
	case "Cf-Ray": // 8f0123456789abcd-NRT
		id, place, _ := strings.Cut(v, "-")
		if len(place) > 3 || strings.Trim(place, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
			return false
		}
		v = id
	default:
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; (c < '0' || c > '9') && (c|0x20 < 'a' || c|0x20 > 'f') && strings.IndexByte(also, c) < 0 {
			return false
		}
	}
	return true
}

// headerBytes is the size of what the engine reads besides the body.
func headerBytes(uri string, h http.Header) int {
	n := len(uri)
	for name, vs := range h {
		for _, v := range vs {
			n += len(name) + len(v)
		}
	}
	return n
}

// wafVerdictCounter is an optional capability of the WAF: counting a request answered from
// memory, so that the node's totals include it.
type wafVerdictCounter interface{ CountKnownVerdict(action string) }
