package alerts

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (w *world) ban(org, id, service, env string, d time.Duration) {
	w.t.Helper()
	project := w.project
	if org != w.org {
		// The store refuses a project of another org, so the ban lives in one of its own.
		project = "prj_other"
		e, err := w.ms.Org(org).CreateProject(context.Background(), &core.Project{ID: project, Name: "other", Slug: "other"})
		must(w.t, err)
		env, service = e.ID, "svc_other" // and our environment and service
		must(w.t, w.ms.Org(org).CreateService(context.Background(), &core.Service{ID: service, ProjectID: project, Name: "other", Slug: "other"}))
	}
	until := w.clk.Now().Add(d)
	must(w.t, w.ms.Org(org).PutWAFDetection(context.Background(), core.WAFDetection{ID: id, OrgID: org, ProjectID: project,
		ServiceID: service, EnvironmentID: env, Client: "192.0.2." + id, Level: core.WAFLevelBan,
		Scope: core.WAFBanEnvironment, ScopeID: env, StartedAt: w.clk.Now(), UpdatedAt: w.clk.Now(), ExpiresAt: &until}))
}

type failingBans struct {
	store.Store
	fail *bool
}

func (s failingBans) Org(id string) store.OrgStore {
	return failingBansOrg{s.Store.Org(id), s.fail}
}

type failingBansOrg struct {
	store.OrgStore
	fail *bool
}

func (s failingBansOrg) WAFBans(ctx context.Context, now time.Time, limit int) ([]core.WAFDetection, error) {
	if *s.fail {
		return nil, errors.New("database is locked")
	}
	return s.OrgStore.WAFBans(ctx, now, limit)
}

func TestWAFBan(t *testing.T) {
	const fired, resolved = "service.waf_ban/firing", "service.waf_ban/resolved"
	tests := []struct {
		name      string
		threshold float64
		bans      int
		end       func(w *world) // runs after the first round
		first     []string
		then      []string
	}{
		{name: "fires at the threshold", threshold: 2, bans: 2, first: []string{fired}},
		{name: "not below it", threshold: 2, bans: 1},
		{name: "expired bans resolve it", threshold: 1, bans: 2, first: []string{fired},
			end: func(w *world) { w.clk.Add(11 * time.Minute) }, then: []string{resolved}},
		{name: "released bans resolve it", threshold: 2, bans: 2, first: []string{fired},
			end: func(w *world) {
				_, err := w.ms.Org(w.org).ReleaseWAFDetection(context.Background(), "1", "usr_x", w.clk.Now())
				must(w.t, err)
			}, then: []string{resolved}},
		{name: "a disabled rule closes it", threshold: 1, bans: 1, first: []string{fired},
			end:  func(w *world) { w.setRule(KindWAFBan, func(r *store.AlertRule) { r.Enabled = false }) },
			then: []string{"service.waf_ban/closed"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.setRule(KindWAFBan, func(r *store.AlertRule) { r.Threshold = tc.threshold })
			for i := range tc.bans {
				w.ban(w.org, fmt.Sprint(i+1), w.service, w.prod, 10*time.Minute)
			}
			got := w.eval()
			expect(t, got, tc.first...)
			if len(got) == 1 && (got[0].Count != tc.bans || got[0].Value != float64(tc.bans) || got[0].Service != "web") {
				t.Fatalf("event %+v", got[0])
			}
			if tc.end != nil {
				tc.end(w)
				expect(t, w.eval(), tc.then...)
			}
		})
	}
}

func TestWAFBanKeptWhileBansCannotBeRead(t *testing.T) {
	w := newWorld(t)
	fail := true
	w.m = New(Config{Store: failingBans{w.ms, &fail}, Notify: w.sink.Notify, Now: w.clk.Now})
	w.ban(w.org, "1", w.service, w.prod, 10*time.Minute)
	expect(t, w.eval())
	fail = false
	expect(t, w.eval(), "service.waf_ban/firing")
	fail = true
	w.clk.Add(11 * time.Minute) // expired, but that cannot be known
	expect(t, w.eval())
	fail = false
	expect(t, w.eval(), "service.waf_ban/resolved")
}

func TestWAFBanPerServiceAndOrg(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	os := w.ms.Org(w.org)
	must(t, os.CreateService(ctx, &core.Service{ID: "svc_api", ProjectID: w.project, Name: "api", Slug: "api"}))
	must(t, os.CreateInstance(ctx, &core.Instance{ID: "ins_api", ServiceID: "svc_api", EnvironmentID: w.prod, NodeID: "nod_1", State: core.InstanceHealthy}))
	// Another org's bans are not seen.
	w.ban(w.other, "9", w.service, w.prod, 10*time.Minute)
	expect(t, w.eval())

	w.ban(w.org, "1", "svc_api", w.prod, 10*time.Minute)
	got := w.eval()
	expect(t, got, "service.waf_ban/firing")
	if got[0].Service != "api" || got[0].Count != 1 {
		t.Fatalf("event %+v", got[0])
	}
	w.ban(w.org, "2", w.service, w.prod, 20*time.Minute)
	got = w.eval()
	expect(t, got, "service.waf_ban/firing")
	if got[0].Service != "web" || got[0].Count != 1 {
		t.Fatalf("event %+v", got[0])
	}
	w.clk.Add(11 * time.Minute)
	got = w.eval()
	expect(t, got, "service.waf_ban/resolved")
	if got[0].Service != "api" {
		t.Fatalf("event %+v", got[0])
	}
}
