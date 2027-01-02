package telemetry

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// An event without "count" stands for one request.
func TestWAFStatsRequests(t *testing.T) {
	ctx := context.Background()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var events []core.WAFEvent
	for i, e := range []struct {
		action string
		count  int
	}{{"block", 0}, {"block", 40}, {"log", 0}, {"log", 5}} {
		events = append(events, core.WAFEvent{ID: string(rune('a' + i)), OrgID: "org_1", ProjectID: "prj_1", EnvironmentID: "env_1", ServiceID: "svc_1",
			At: time.Now(), Action: e.action, Count: e.count})
	}
	if err := st.AddWAFEvents(ctx, "org_1", "acme", events); err != nil {
		t.Fatal(err)
	}
	got, err := st.WAFStats(ctx, "org_1", "acme", "prj_1")
	if err != nil {
		t.Fatal(err)
	}
	if want := (core.WAFStats{Total: 4, Blocked: 2, Logged: 2, BlockedRequests: 41, LoggedRequests: 6}); got != want {
		t.Fatalf("%+v, want %+v", got, want)
	}
}
