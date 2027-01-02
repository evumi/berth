package edge

import (
	"net/http"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// What turning a refused request away costs, over all cores: a flood of them is the whole load of
// a node under attack.
func benchRefusal(b *testing.B, prepare func(s *Server), want int) {
	for _, accept := range []string{"application/json", "text/html"} {
		b.Run(accept, func(b *testing.B) {
			s := benchServer(b, true)
			prepare(s)
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				r := benchRequest("/v1/models", attacker)
				r.Header.Set("Accept", accept)
				w := &statusWriter{h: http.Header{}}
				for pb.Next() {
					clear(w.h)
					s.ServeHTTP(w, r)
					if w.code != want {
						b.Errorf("answered %d, want %d", w.code, want)
						return
					}
				}
			})
		})
	}
}

type statusWriter struct {
	h    http.Header
	code int
}

func (w *statusWriter) Header() http.Header         { return w.h }
func (w *statusWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *statusWriter) WriteHeader(code int)        { w.code = code }

func BenchmarkBannedClient(b *testing.B) {
	benchRefusal(b, func(s *Server) {
		if err := s.SetBans(setBans(0, 1, true, wireBan("1", attacker, 3600))); err != nil {
			b.Fatal(err)
		}
	}, http.StatusForbidden)
}

func BenchmarkBlockedIP(b *testing.B) {
	benchRefusal(b, func(s *Server) {
		if err := s.SetBans(setBans(0, 1, true, wireBlock("1", core.WAFBlockPlatformID, core.WAFBlockPlatformID, attacker, 3600))); err != nil {
			b.Fatal(err)
		}
	}, http.StatusForbidden)
}

func BenchmarkLimitedClient(b *testing.B) {
	benchRefusal(b, func(s *Server) {
		h := s.tab.Load().hosts[hostA.host].detect
		for range 9 {
			s.detect.score(h, ip(attacker), detSignal{kind: detProbe})
		}
		k := detKey{h.scope, ip(attacker)}
		sh := s.detect.shard(k)
		sh.mu.Lock()
		sh.records[k].limitUsed, sh.records[k].limitMinute = uint32(h.LimitRPM), minuteOf(s.cfg.Now())
		sh.mu.Unlock()
	}, http.StatusTooManyRequests)
}
