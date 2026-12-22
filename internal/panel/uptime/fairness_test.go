package uptime

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

// One organization's monitors that never answer must not stop the others from being probed.
func TestRunLeavesSlotsForOtherOrgs(t *testing.T) {
	ctx := t.Context()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ok" {
			<-release
		}
	}))
	defer srv.Close()
	defer close(release)
	ms := memstore.New()
	must(t, ms.System().CreateOrg(ctx, &core.Org{ID: "org_a", Slug: "a", Name: "a"}, "usr", &core.OrgKey{}))
	must(t, ms.System().CreateOrg(ctx, &core.Org{ID: "org_b", Slug: "b", Name: "b"}, "usr", &core.OrgKey{}))
	m := New(Config{Store: ms, AllowPrivate: true, Tick: 10 * time.Millisecond, Concurrency: 4, Log: slog.New(slog.DiscardHandler)})
	for i := range 6 {
		u := fmt.Sprintf("%s/hang%d", srv.URL, i)
		_, err := m.Create(ctx, "org_a", Input{URL: &u, IntervalSeconds: new(30), TimeoutSeconds: new(20)}, "usr")
		must(t, err)
	}
	// The store lists monitors in a fixed order; this one is last in both stores (by id here, by
	// org id first in SQL).
	mon := &store.UptimeMonitor{ID: "zzz", URL: srv.URL + "/ok", Method: "GET", IntervalSeconds: 30, TimeoutSeconds: 2,
		StatusMin: 200, StatusMax: 399, FailuresBeforeAlert: 1, Enabled: true}
	must(t, ms.Org("org_b").CreateUptimeMonitor(ctx, mon))
	list, err := ms.System().EnabledUptimeMonitors(ctx)
	must(t, err)
	if list[len(list)-1].ID != mon.ID {
		t.Fatal("test needs the other org's monitor listed last")
	}
	go m.Run(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got, err := ms.Org("org_b").UptimeMonitor(ctx, mon.ID)
		must(t, err)
		if !got.LastCheckedAt.IsZero() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the other organization's monitor was not probed")
}
