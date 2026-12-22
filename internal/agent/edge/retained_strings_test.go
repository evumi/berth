package edge

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/evumi/berth/internal/core"
)

func liveHeap() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// Anyone can send URLs of up to a megabyte. What the node keeps about a request holds a cut path
// or nothing, never the URL it was cut from.
func TestLongURLsAreNotRetained(t *testing.T) {
	const urlLen, limit = 256 << 10, 4 << 20
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	tail := strings.Repeat("a", urlLen)
	browser := trafficRequestHeaders{userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36",
		secFetchDest: "document", secFetchMode: "navigate", secFetchSite: "none", accept: "text/html,application/xhtml+xml", acceptLanguage: "en", isHTTPS: true}
	for _, tc := range []struct {
		name string
		send func() (keep any)
	}{
		{"traffic counters", func() any {
			c := newEdgeTrafficCollector(func() time.Time { return now })
			for i := range maxTrackedBrokenPerWin {
				c.recordWithMeta("org_1", "svc_1", "env_1", "example.com", "GET", fmt.Sprintf("/%04d%s", i, tail), "", "", "192.0.2.1", "text/html",
					browser, 404, 0, "", 0)
			}
			for _, b := range c.shards[trafficShardIndex("org_1", "svc_1", "env_1")].buckets {
				if len(b.brokenMap) != maxTrackedBrokenPerWin {
					t.Fatalf("%d broken links counted", len(b.brokenMap))
				}
			}
			return c
		}},
		{"raw events", func() any {
			in := newEdgeRawIngestor(edgeRawIngestConfig{NodeID: "nod_1"})
			in.enabled.Store(true)
			c := newEdgeTrafficCollector(func() time.Time { return now })
			c.setRawSink(func(ev core.EdgeTrafficEvent) { in.Enqueue(ev) })
			for i := range 100 {
				c.recordWithMeta("org_1", "svc_1", "env_1", "example.com", "GET", fmt.Sprintf("/%04d%s", i, tail), "", "", "192.0.2.1", "text/html",
					browser, 200, 0, "", 0)
			}
			return []any{in, c}
		}},
		{"referrers and methods", func() any {
			in := newEdgeRawIngestor(edgeRawIngestConfig{NodeID: "nod_1"})
			in.enabled.Store(true)
			c := newEdgeTrafficCollector(func() time.Time { return now })
			c.setRawSink(func(ev core.EdgeTrafficEvent) { in.Enqueue(ev) })
			for i := range 100 {
				line := "GET /?" + fmt.Sprint(i) + tail // as net/http slices the request line
				c.recordWithMeta("org_1", "svc_1", "env_1", "example.com", line[:3], "/", "", fmt.Sprintf("https://r%d.example.org/%s", i, tail), "192.0.2.1", "text/html",
					browser, 200, 0, "", 0)
			}
			return []any{in, c}
		}},
		{"uncacheable marks", func() any {
			c := newEdgeCache("", nil, func() time.Time { return now })
			for i := range 100 {
				p := fmt.Sprintf("/%04d%s", i, tail)
				c.markHitForPass("example.com|dep_1|GET|"+p, "example.com", p, now)
			}
			return c
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := liveHeap()
			keep := tc.send()
			if grown := liveHeap() - before; grown > limit {
				t.Errorf("%d KiB still held", grown>>10)
			}
			runtime.KeepAlive(keep)
		})
	}
}

func TestRawEventsCountWhatTheyHold(t *testing.T) {
	in := newEdgeRawIngestor(edgeRawIngestConfig{NodeID: "nod_1"})
	in.enabled.Store(true)
	ev := core.EdgeTrafficEvent{OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", Path: "/" + strings.Repeat("a", 255), RouteKey: "/" + strings.Repeat("b", 255)}
	in.Enqueue(ev)
	if n := in.pendingBytes.Load(); n < 700 {
		t.Fatalf("an event with %d bytes of paths counts as %d bytes", len(ev.Path)+len(ev.RouteKey), n)
	}
	in.Enqueue(ev)
	if _, n := in.drainShards(); n != 2 || in.pendingBytes.Load() != 0 || in.pendingRows.Load() != 0 {
		t.Fatalf("after draining %d events: %d bytes, %d rows pending", n, in.pendingBytes.Load(), in.pendingRows.Load())
	}
}

// truncateUTF8 must detach even short substrings from large backing request buffers.
func TestTruncateUTF8ClonesShortSubstrings(t *testing.T) {
	backing := "/short" + strings.Repeat("x", 256<<10)
	sub := backing[:6]
	got := truncateUTF8(sub, 256)
	if got != "/short" {
		t.Fatalf("got %q, want /short", got)
	}
	if unsafe.StringData(got) == unsafe.StringData(sub) {
		t.Fatal("truncateUTF8 returned an alias into the backing buffer when len(s) <= maxBytes")
	}
	before := liveHeap()
	kept := make([]string, 0, 100)
	for i := range 100 {
		huge := fmt.Sprintf("/p%02d", i) + strings.Repeat("z", 256<<10)
		kept = append(kept, truncateUTF8(huge[:4], 256))
	}
	if grown := liveHeap() - before; grown > 4<<20 {
		t.Fatalf("short truncateUTF8 results retained %d KiB", grown>>10)
	}
	runtime.KeepAlive(kept)
}
