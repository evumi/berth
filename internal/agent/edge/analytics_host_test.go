package edge

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// A host with an analytics profile and the toolbar off gets the analytics snippet alone, on
// every request (the second one is not a cache hit: injected HTML is never stored).
func TestAnalyticsHostWithoutToolbar(t *testing.T) {
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, pageHTML)
	})
	profile := &agentpb.EdgeAnalytics{ScriptUrl: "https://evumi.example/js/script.js", DataDomain: "shop.example.org", DataApi: "https://evumi.example/api/event", Version: "1"}
	f := newFixture(t, app, func(h *agentpb.EdgeHost) {
		h.Protected, h.Toolbar, h.Analytics = false, false, profile
	})
	snip := (&analyticsSnippet{ScriptURL: profile.ScriptUrl, DataDomain: profile.DataDomain, DataAPI: profile.DataApi}).html()
	want := strings.Replace(pageHTML, "</body>", snip+"</body>", 1)
	for i := range 2 {
		resp := f.do("GET", "/html", map[string]string{"Accept": "text/html"}, nil)
		if body := readAll(t, resp.Body); body != want {
			t.Fatalf("request %d: body = %.300q", i, body)
		}
	}
	if got := f.edge.AnalyticsCounts()[host][OutcomeInjected]; got != 2 {
		t.Fatalf("injected count = %d, want 2", got)
	}
}
