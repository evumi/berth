package edge

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/errorpage"
)

func TestServerTiming(t *testing.T) {
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header()["Date"] = nil // the fixture clock is not the wall clock
		w.Header().Add("Server-Timing", "db;dur=1.5")
		w.Header().Add("Server-Timing", `berth-upstream;desc="spoofed";dur=0`)
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
	f := cacheFixture(t, app, func(h *agentpb.EdgeHost) {
		h.Backends = []*agentpb.EdgeBackend{{Url: h.Backends[0].Url, NodeId: "node_far"}}
	})
	ingress := ingressTiming(errorpage.NodeTag(""))
	upstream := `berth-upstream;desc="` + errorpage.NodeTag("node_far") + `";dur=`

	miss, _ := f.get("/a.css", nil)
	vs := miss.Header.Values("Server-Timing")
	if !slices.Contains(vs, "db;dur=1.5") || !slices.Contains(vs, ingress) {
		t.Fatalf("miss Server-Timing = %q", vs)
	}
	var ups []string
	for _, v := range vs {
		if strings.HasPrefix(v, "berth-upstream") {
			ups = append(ups, v)
		}
	}
	if len(ups) != 1 || !strings.HasPrefix(ups[0], upstream) {
		t.Fatalf("upstream entries = %q, want one starting %q", ups, upstream)
	}

	hit, _ := f.get("/a.css", nil)
	if hit.Header.Get(CacheHeader) != cacheHit {
		t.Fatalf("second request %q, want HIT", hit.Header.Get(CacheHeader))
	}
	// A hit names this ingress afresh and never replays the stored request's upstream timing.
	if got := hit.Header.Values("Server-Timing"); !slices.Equal(got, []string{"db;dur=1.5", ingress}) {
		t.Fatalf("hit Server-Timing = %q", got)
	}
}

func TestServerTimingOnErrorPage(t *testing.T) {
	f := newFixture(t, htmlApp(), func(h *agentpb.EdgeHost) { h.Protected = false; h.Backends = nil })
	resp := f.do("GET", "/", nil, nil)
	if got := resp.Header.Values("Server-Timing"); !slices.Equal(got, []string{ingressTiming(errorpage.NodeTag(""))}) {
		t.Fatalf("Server-Timing = %q", got)
	}
}

// An app that sends no Server-Timing: a hit carries berth-ingress once, not twice.
func TestServerTimingHitWithoutAppTiming(t *testing.T) {
	f := cacheFixture(t, publicApp("public, max-age=60"), nil)
	f.get("/b", nil)
	hit, _ := f.get("/b", nil)
	if hit.Header.Get(CacheHeader) != cacheHit {
		t.Fatalf("second request %q, want HIT", hit.Header.Get(CacheHeader))
	}
	if got := hit.Header.Values("Server-Timing"); !slices.Equal(got, []string{ingressTiming(errorpage.NodeTag(""))}) {
		t.Fatalf("hit Server-Timing = %q", got)
	}
}
