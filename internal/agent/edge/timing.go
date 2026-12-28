package edge

import (
	"context"
	"net/http"
	"strconv"
	"strings"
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
// failed dials to other backends). RoundTrip writes it strictly before ModifyResponse reads it
// on the same request goroutine, so no mutex is required.
type upstreamTiming struct {
	nodeTag string
	dur     time.Duration
}

type upstreamTimingKey struct{}

func withUpstreamTiming(ctx context.Context) (context.Context, *upstreamTiming) {
	t := &upstreamTiming{}
	return context.WithValue(ctx, upstreamTimingKey{}, t), t
}

func (t *upstreamTiming) reset() {
	if t == nil {
		return
	}
	t.nodeTag = ""
	t.dur = 0
}

func (t *upstreamTiming) record(node string, d time.Duration) {
	if t == nil {
		return
	}
	tag := "unknown"
	if node != "" {
		tag = errorpage.NodeTag(node)
	}
	t.nodeTag, t.dur = tag, d
}

func (t *upstreamTiming) recordTag(nodeTag string, d time.Duration) {
	if t == nil {
		return
	}
	if nodeTag == "" {
		nodeTag = "unknown"
	}
	t.nodeTag, t.dur = nodeTag, d
}

// entry is the berth-upstream Server-Timing value, "" when no backend answered.
func (t *upstreamTiming) entry() string {
	if t == nil || (t.dur <= 0 && t.nodeTag == "") {
		return ""
	}
	desc := t.nodeTag
	if desc == "" {
		desc = "unknown"
	}
	var buf [96]byte
	b := append(buf[:0], timingUpstream...)
	b = append(b, `;desc="`...)
	b = append(b, desc...)
	b = append(b, `";dur=`...)
	b = strconv.AppendFloat(b, float64(t.dur.Microseconds())/1000, 'f', 1, 64)
	return string(b)
}

// stripBerthTiming removes the edge's own Server-Timing values, keeping the app's.
func stripBerthTiming(h http.Header) {
	vs := h["Server-Timing"]
	if len(vs) == 0 {
		return
	}
	hasBerth := false
	for _, v := range vs {
		if strings.HasPrefix(strings.TrimSpace(v), timingPrefix) {
			hasBerth = true
			break
		}
	}
	if !hasBerth {
		return
	}
	kept := make([]string, 0, len(vs))
	for _, v := range vs {
		if !strings.HasPrefix(strings.TrimSpace(v), timingPrefix) {
			kept = append(kept, v)
		}
	}
	if len(kept) == 0 {
		delete(h, "Server-Timing")
		return
	}
	h["Server-Timing"] = kept
}
