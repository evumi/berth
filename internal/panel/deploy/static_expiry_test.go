package deploy

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

func TestStaticExpiryAfterManualPause(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			now := time.Now().UTC()
			deadline := now.Add(time.Hour)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			var st store.Store = memstore.New()
			reopen := func() {}
			if backend == "sqlite" {
				path := testDBPath(t)
				open := func() store.Store {
					db, err := sqlite.Open(path)
					check(err)
					return db
				}
				st = open()
				t.Cleanup(func() { st.Close() })
				reopen = func() {
					check(st.Close())
					st = open()
				}
			}
			check(st.System().CreateUser(ctx, &core.User{ID: "usr_1", Email: "test@example.com", Name: "Test", PasswordHash: "x"}))
			check(st.System().CreateOrg(ctx, &core.Org{ID: "org_1", Slug: "acme", Name: "Acme"}, "usr_1", &core.OrgKey{WrappedDEK: []byte("wrapped"), KEKVersion: 1}))
			org := st.Org("org_1")
			env, err := org.CreateProject(ctx, &core.Project{ID: "prj_1", Slug: "docs", Name: "Docs"})
			check(err)
			site := &core.Service{
				ID: "svc_site", ProjectID: "prj_1", Slug: "site", Name: "Site", Kind: core.ServiceKindStatic,
				Source: core.Source{Type: core.SourceStatic}, Static: &core.StaticConfig{ExpiresAt: &deadline},
			}
			site.Defaults()
			check(org.CreateService(ctx, site))
			binding := &core.AnalyticsBinding{ID: "anb_site", ServiceID: site.ID, EnvironmentID: env.ID, CollectionMode: core.AnalyticsCollectionHost, CollectionState: "active"}
			check(org.PutAnalyticsBinding(ctx, binding))
			router := &fakeStaticRouter{}
			newOrchestrator := func() *Orchestrator {
				o, err := New(Config{Now: func() time.Time { return now }}, Deps{
					Store: st, Agents: &fakeStaticAgents{}, Placer: &fakeNoWorkerPlacer{},
					Router: router, Secrets: fakeStaticSecrets{},
				})
				check(err)
				return o
			}
			o := newOrchestrator()
			paused, _, err := o.PauseService(ctx, org.OrgID(), site.ID)
			check(err)
			before := router.refreshes
			o.sweepStaticExpiry(ctx)
			_, err = org.AnalyticsBinding(ctx, site.ID, env.ID)
			check(err)

			assertExpired := func(wantAudits int) {
				t.Helper()
				svc, err := org.Service(ctx, site.ID)
				check(err)
				if !svc.Paused || !svc.PausedAt.Equal(paused.PausedAt) || router.refreshes != before {
					t.Fatalf("expiry repeated the pause: %+v, refresh count %d -> %d", svc, before, router.refreshes)
				}
				if _, err := org.AnalyticsBinding(ctx, site.ID, env.ID); !errors.Is(err, core.ErrNotFound) {
					t.Fatalf("expired binding retained: %v", err)
				}
				if err := org.PutAnalyticsBinding(ctx, binding); !errors.Is(err, core.ErrNotFound) {
					t.Fatalf("late callback reattached binding: %v", err)
				}
				audit, err := org.AuditLog(ctx, 50, store.AuditCursor{})
				check(err)
				n := 0
				for _, e := range audit {
					if e.Action == "service.static_expired" && e.Target == "service:"+site.ID {
						n++
					}
				}
				if n != wantAudits {
					t.Fatalf("got %d expiry audits, want %d", n, wantAudits)
				}
			}
			now = deadline
			o.sweepStaticExpiry(ctx)
			assertExpired(1)
			reopen()
			org = st.Org("org_1")
			o = newOrchestrator()
			paused.Name = "Renamed"
			check(org.UpdateService(ctx, paused)) // unrelated edits keep the marker
			if ids, err := org.ExpiredStaticServices(ctx, now); err != nil || len(ids) != 0 {
				t.Fatalf("expired site was scanned again: ids=%v err=%v", ids, err)
			}
			o.sweepStaticExpiry(ctx)
			check(o.expireStatic(ctx, org, site.ID)) // an earlier scan already had this ID
			assertExpired(1)
			if _, _, err := o.ResumeService(ctx, org.OrgID(), site.ID, "usr_1"); !errors.Is(err, core.ErrConflict) {
				t.Fatalf("resumed expired site: %v", err)
			}

			// Extending a TTL re-arms cleanup without undoing the manual pause.
			next := now.Add(time.Hour)
			paused.Static.ExpiresAt = &next
			check(org.UpdateService(ctx, paused))
			check(org.PutAnalyticsBinding(ctx, binding))
			check(o.expireStatic(ctx, org, site.ID))
			_, err = org.AnalyticsBinding(ctx, site.ID, env.ID)
			check(err)
			now = next
			o.sweepStaticExpiry(ctx)
			assertExpired(2)
			paused.Static.ExpiresAt = nil
			check(org.UpdateService(ctx, paused))
			resumed, _, err := o.ResumeService(ctx, org.OrgID(), site.ID, "usr_1")
			check(err)
			if resumed.Paused {
				t.Fatal("site still paused after clearing TTL and resuming")
			}
		})
	}
}
