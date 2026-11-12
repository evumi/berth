package edge

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/errorpage"
)

// Server-Timing entries the edge adds (docs/ARCHITECTURE.md §6 "Response headers"). They name
// nodes by tag only, like X-Berth-Id. The app's own Server-Timing values are kept; entries
// starting with timingPrefix are never stored in the cache (storedHeader) and are set afresh
// on every response.
const (
	timingPrefix   = "berth-"
	timingIngress  = "berth-ingress"  // desc: the tag of the node whose edge answered
	timingUpstream = "berth-upstream" // desc: the tag of the instance's node; dur: ms to its response headers
)

func ingressTiming(tag string) string { return timingIngress + `;desc="` + tag + `"` }

// upstreamTiming is what poolTransport saw for one proxied request: the backend that answered
// and how long it took from the first attempt until its response headers arrived (including
// failed dials to other backends).
type upstreamTiming struct {
	mu   sync.Mutex
	node string
	dur  time.Duration
}

type upstreamTimingKey struct{}

func withUpstreamTiming(ctx context.Context) (context.Context, *upstreamTiming) {
	t := &upstreamTiming{}
	return context.WithValue(ctx, upstreamTimingKey{}, t), t
}

func (t *upstreamTiming) record(node string, d time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.node, t.dur = node, d
	t.mu.Unlock()
}

// entry is the berth-upstream Server-Timing value, "" when no backend answered.
func (t *upstreamTiming) entry() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dur <= 0 && t.node == "" {
		return ""
	}
	desc := "unknown"
	if t.node != "" {
		desc = errorpage.NodeTag(t.node)
	}
	return fmt.Sprintf(`%s;desc="%s";dur=%.1f`, timingUpstream, desc, float64(t.dur.Microseconds())/1000)
}

// stripBerthTiming removes the edge's own Server-Timing values, keeping the app's.
func stripBerthTiming(h http.Header) {
	vs := h.Values("Server-Timing")
	if len(vs) == 0 {
		return
	}
	kept := make([]string, 0, len(vs))
	for _, v := range vs {
		if !strings.HasPrefix(strings.TrimSpace(v), timingPrefix) {
			kept = append(kept, v)
		}
	}
	if len(kept) == 0 {
		h.Del("Server-Timing")
		return
	}
	h["Server-Timing"] = kept
}
