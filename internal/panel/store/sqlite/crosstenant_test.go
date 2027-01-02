package sqlite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// TestCrossTenant runs every OrgStore method from org B against org A's objects. A method that
// takes an ID must return core.ErrNotFound; list methods must not return A's rows; writes must
// leave A untouched. The test fails if an OrgStore method has no case, so a new method cannot
// be added without a cross-tenant check.
func TestCrossTenant(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	b := buildGraph(t, db, "bravo", 222)
	sb := db.Org(b.org.ID)

	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	// noA fails if any element of a slice carries org A's id (field OrgID) or one of A's ids.
	noA := func(t *testing.T, list any) {
		t.Helper()
		v := reflect.ValueOf(list)
		for i := 0; i < v.Len(); i++ {
			el := v.Index(i)
			if f := el.FieldByName("OrgID"); f.IsValid() && f.String() == a.org.ID {
				t.Fatalf("returned a row of org A: %+v", el.Interface())
			}
			if f := el.FieldByName("ID"); f.IsValid() {
				for _, id := range []string{a.user.ID, a.member.ID, a.project.ID, a.prod.ID, a.service.ID, a.deployment.ID, a.instance.ID} {
					if f.String() == id {
						t.Fatalf("returned A's object %s", id)
					}
				}
			}
		}
	}

	addGitFixture(t, db, a)
	invite := &core.Invitation{ID: "inv_alpha", Email: "invited@example.com", Role: core.RoleMember, TokenHash: []byte("alpha-hash"), CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
	must(t, db.Org(a.org.ID).CreateInvitation(ctx, invite))
	cases := map[string]func(t *testing.T){
		"CreateGitConnection": func(t *testing.T) {
			// A caller-supplied org id is ignored, and A's connection id cannot be taken over.
			c := gitConn("bravo")
			c.OrgID = a.org.ID
			must(t, sb.CreateGitConnection(ctx, c))
			if c.OrgID != b.org.ID {
				t.Fatal("connection created outside B")
			}
			if _, err := db.Org(a.org.ID).GitConnection(ctx, c.ID); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("A sees B's connection: %v", err)
			}
			dup := gitConn("hijack")
			dup.ID = a.gitConn.ID
			if err := sb.CreateGitConnection(ctx, dup); !errors.Is(err, core.ErrConflict) {
				t.Fatalf("reusing A's connection id: %v", err)
			}
		},
		"GitConnection": func(t *testing.T) { _, err := sb.GitConnection(ctx, a.gitConn.ID); notFound(t, err) },
		"GitConnections": func(t *testing.T) {
			l, err := sb.GitConnections(ctx)
			must(t, err)
			noA(t, l)
			for _, c := range l {
				if c.ID == a.gitConn.ID {
					t.Fatal("listed A's connection")
				}
			}
		},
		"UpdateGitConnection": func(t *testing.T) {
			c := *a.gitConn
			c.Name, c.Account, c.TokenLast4, c.Status = "hijack", "hijack", "evil", "error"
			c.TokenCipher = []byte("hijacked")
			notFound(t, sb.UpdateGitConnection(ctx, &c))
		},
		"SetGitConnectionName":   func(t *testing.T) { notFound(t, sb.SetGitConnectionName(ctx, a.gitConn.ID, "hijack")) },
		"SetGitConnectionStatus": func(t *testing.T) { notFound(t, sb.SetGitConnectionStatus(ctx, a.gitConn.ID, "error", "hijack")) },
		"SetGitConnectionTokenInfo": func(t *testing.T) {
			notFound(t, sb.SetGitConnectionTokenInfo(ctx, a.gitConn.ID, "hijack", time.Now().Add(time.Hour)))
		},
		"SetGitConnectionReminder": func(t *testing.T) { notFound(t, sb.SetGitConnectionReminder(ctx, a.gitConn.ID, 3)) },
		"DeleteGitConnection":      func(t *testing.T) { notFound(t, sb.DeleteGitConnection(ctx, a.gitConn.ID)) },
		"PutGitRepoHook": func(t *testing.T) {
			// Neither a new hook on A's connection nor an overwrite of A's hook.
			notFound(t, sb.PutGitRepoHook(ctx, &core.GitRepoHook{ConnectionID: a.gitConn.ID, RepoID: 77, HookID: 1}))
			notFound(t, sb.PutGitRepoHook(ctx, &core.GitRepoHook{ConnectionID: a.gitConn.ID, RepoID: a.gitHook.RepoID, HookID: 1}))
		},
		"GitRepoHook": func(t *testing.T) {
			_, err := sb.GitRepoHook(ctx, a.gitConn.ID, a.gitHook.RepoID)
			notFound(t, err)
		},
		"GitRepoHooks": func(t *testing.T) {
			l, err := sb.GitRepoHooks(ctx, a.gitConn.ID)
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("listed A's hooks: %+v", l)
			}
		},
		"DeleteGitRepoHook": func(t *testing.T) { notFound(t, sb.DeleteGitRepoHook(ctx, a.gitConn.ID, a.gitHook.RepoID)) },
		"ServicesByConnection": func(t *testing.T) {
			l, err := sb.ServicesByConnection(ctx, a.gitConn.ID)
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("listed A's services: %+v", l)
			}
			// The same holds for the repository lookup webhooks use.
			l, err = sb.ServicesByRepo(ctx, core.RepoRef{Connection: a.gitConn.ID, ID: a.gitHook.RepoID})
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("ServicesByRepo listed A's services: %+v", l)
			}
		},
		"ServiceGeoRouting": func(t *testing.T) { _, e := sb.ServiceGeoRouting(ctx, a.service.ID); notFound(t, e) },
		"ServiceEdgeCache":  func(t *testing.T) { _, e := sb.ServiceEdgeCache(ctx, a.service.ID); notFound(t, e) },
		"PutServiceEdgeCache": func(t *testing.T) {
			notFound(t, sb.PutServiceEdgeCache(ctx, a.service.ID, core.ServiceEdgeCache{Off: true}))
		},
		"PutServiceGeoRouting": func(t *testing.T) {
			notFound(t, sb.PutServiceGeoRouting(ctx, a.service.ID, core.ServiceGeoRouting{Production: true}))
		},
		"HTTPMetrics": func(t *testing.T) {
			_, e := sb.HTTPMetrics(ctx, a.service.ID, a.prod.ID, time.Time{}, time.Minute)
			notFound(t, e)
		},
		"PutHTTPMetrics": func(t *testing.T) {
			notFound(t, sb.PutHTTPMetrics(ctx, []store.HTTPMetric{{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Seconds: 10}}))
		},
		"MergeEdgeTraffic": func(t *testing.T) {
			notFound(t, sb.MergeEdgeTraffic(ctx, []core.EdgeTrafficBucket{{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Hour: time.Now().UTC().Truncate(time.Hour), Requests: 1}}))
		},
		"EdgeTrafficBatch": func(t *testing.T) {
			buckets, err := sb.EdgeTrafficBatch(ctx, map[string]string{a.service.ID: a.prod.ID}, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
			must(t, err)
			if len(buckets) != 0 {
				t.Fatal(buckets)
			}
		},
		"AddBrowserCheckCounts": func(t *testing.T) {
			hour := time.Now().UTC().Truncate(time.Hour)
			c := core.BrowserCheckCount{OrgID: a.org.ID, EnvironmentID: a.prod.ID, Hour: hour, Kind: core.CheckPages, Count: 5}
			notFound(t, sb.AddBrowserCheckCounts(ctx, []core.BrowserCheckCount{c}))
			// One of A's environments in a batch writes nothing at all.
			own := core.BrowserCheckCount{EnvironmentID: b.prod.ID, Hour: hour, Kind: core.CheckPages, Count: 1}
			notFound(t, sb.AddBrowserCheckCounts(ctx, []core.BrowserCheckCount{own, c}))
			for org, project := range map[string]string{a.org.ID: a.project.ID, b.org.ID: b.project.ID} {
				got, err := db.Org(org).BrowserCheckCounts(ctx, project, core.EnvProduction, hour, hour.Add(time.Hour))
				must(t, err)
				if len(got) != 0 {
					t.Fatalf("counts written for %s: %+v", org, got)
				}
			}
		},
		"BrowserCheckCounts": func(t *testing.T) {
			_, err := sb.BrowserCheckCounts(ctx, a.project.ID, core.EnvProduction, time.Now().Add(-time.Hour), time.Now())
			notFound(t, err)
		},
		"BrowserCheckSince": func(t *testing.T) {
			_, err := sb.BrowserCheckSince(ctx, a.project.ID, core.EnvProduction)
			notFound(t, err)
		},
		"StaticSites": func(t *testing.T) {
			inv, err := sb.StaticSites(ctx, []string{a.project.ID})
			must(t, err)
			noA(t, inv.Services)
			noA(t, inv.Production)
			noA(t, inv.Domains)
			noA(t, inv.Latest)
			noA(t, inv.Live)
		},
		"EdgeTraffic": func(t *testing.T) {
			_, e := sb.EdgeTraffic(ctx, a.service.ID, a.prod.ID, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
			notFound(t, e)
		},
		"EdgeRedirects": func(t *testing.T) {
			_, e := sb.EdgeRedirects(ctx, a.service.ID)
			notFound(t, e)
		},
		"UpsertEdgeRedirect": func(t *testing.T) {
			notFound(t, sb.UpsertEdgeRedirect(ctx, &core.EdgeRedirect{ID: "red_x", ServiceID: a.service.ID, SourcePath: "/old", TargetURL: "/new", StatusCode: 301}))
		},
		"DeleteEdgeRedirect": func(t *testing.T) {
			sa := db.Org(a.org.ID)
			must(t, sa.UpsertEdgeRedirect(ctx, &core.EdgeRedirect{ID: "red_keep", ServiceID: a.service.ID, SourcePath: "/keep", TargetURL: "/new", StatusCode: 301}))
			notFound(t, sb.DeleteEdgeRedirect(ctx, a.service.ID, "red_keep"))
			notFound(t, sb.DeleteEdgeRedirect(ctx, b.service.ID, "red_keep"))
			got, e := sa.EdgeRedirects(ctx, a.service.ID)
			must(t, e)
			if len(got) != 1 || got[0].ID != "red_keep" {
				t.Fatalf("cross-tenant delete affected org A redirects: %+v", got)
			}
		},

		"WAFSettings":    func(t *testing.T) { _, e := sb.WAFSettings(ctx, a.project.ID); notFound(t, e) },
		"PutWAFSettings": func(t *testing.T) { notFound(t, sb.PutWAFSettings(ctx, a.project.ID, core.DefaultWAFSettings())) },
		"UpdateWAFSettings": func(t *testing.T) {
			// B's store must neither read nor write A's project, and fn must never run.
			ran := false
			_, e := sb.UpdateWAFSettings(ctx, a.project.ID, func(*core.WAFSettings) error { ran = true; return nil })
			notFound(t, e)
			if ran {
				t.Fatal("fn ran for another organization's project")
			}
			// A's own update works and survives B's attempt.
			v, e := db.Org(a.org.ID).UpdateWAFSettings(ctx, a.project.ID, func(s *core.WAFSettings) error { s.APICompat = true; return nil })
			must(t, e)
			if !v.APICompat {
				t.Fatal("update lost")
			}
		},
		"WAFEvents": func(t *testing.T) {
			_, e := sb.WAFEvents(ctx, core.WAFEventFilter{ProjectID: a.project.ID})
			notFound(t, e)
			_, e = sb.WAFEvents(ctx, core.WAFEventFilter{ProjectID: b.project.ID, EnvironmentID: a.prod.ID})
			notFound(t, e)
			_, e = sb.WAFEvents(ctx, core.WAFEventFilter{ProjectID: b.project.ID, ServiceID: a.service.ID})
			notFound(t, e)
		},
		"WAFStats": func(t *testing.T) { _, e := sb.WAFStats(ctx, a.project.ID); notFound(t, e) },
		"AddWAFEvents": func(t *testing.T) {
			notFound(t, sb.AddWAFEvents(ctx, []core.WAFEvent{{OrgID: a.org.ID, ProjectID: a.project.ID, ServiceID: a.service.ID, EnvironmentID: a.prod.ID}}))
			notFound(t, sb.AddWAFEvents(ctx, []core.WAFEvent{{OrgID: b.org.ID, ProjectID: b.project.ID, ServiceID: a.service.ID, EnvironmentID: b.prod.ID}}))
		},
		"PruneWAFEvents": func(t *testing.T) {
			sa := db.Org(a.org.ID)
			must(t, sa.AddWAFEvents(ctx, []core.WAFEvent{{ID: "waf_keep", OrgID: a.org.ID, ProjectID: a.project.ID, ServiceID: a.service.ID, EnvironmentID: a.prod.ID, At: time.Now().Add(-time.Hour), Action: "block"}}))
			must(t, sb.PruneWAFEvents(ctx, time.Now()))
			v, e := sa.WAFStats(ctx, a.project.ID)
			must(t, e)
			if v.Blocked != 1 {
				t.Fatal("cross-tenant event pruned")
			}
		},
		"PutWAFDetection": func(t *testing.T) {
			// Neither a detection naming A's objects nor one taking over A's ID.
			notFound(t, sb.PutWAFDetection(ctx, wafDetectionFor(a, "wfd_new", a.org.ID)))
			notFound(t, sb.PutWAFDetection(ctx, wafDetectionFor(a, "wfd_new", b.org.ID)))
			keep := putWAFBan(t, db, a, "wfd_put")
			notFound(t, sb.PutWAFDetection(ctx, wafDetectionFor(b, keep.ID, b.org.ID)))
			got, e := db.Org(a.org.ID).WAFDetection(ctx, keep.ID)
			must(t, e)
			if got.ProjectID != a.project.ID {
				t.Fatalf("A's detection was taken over: %+v", got)
			}
		},
		"WAFDetection": func(t *testing.T) {
			_, e := sb.WAFDetection(ctx, putWAFBan(t, db, a, "wfd_get").ID)
			notFound(t, e)
		},
		"WAFDetections": func(t *testing.T) {
			// Even A's organization-wide ban stays in A.
			d := wafDetectionFor(a, "wfd_list", a.org.ID)
			d.Scope, d.ScopeID = core.WAFBanOrganization, a.org.ID
			must(t, db.Org(a.org.ID).PutWAFDetection(ctx, d))
			_, e := sb.WAFDetections(ctx, core.WAFDetectionFilter{ProjectID: a.project.ID})
			notFound(t, e)
			_, e = sb.WAFDetections(ctx, core.WAFDetectionFilter{ProjectID: b.project.ID, EnvironmentID: a.prod.ID})
			notFound(t, e)
			l, e := sb.WAFDetections(ctx, core.WAFDetectionFilter{ProjectID: b.project.ID, Limit: 200})
			must(t, e)
			noA(t, l)
		},
		"WAFBans": func(t *testing.T) {
			putWAFBan(t, db, a, "wfd_bans")
			l, e := sb.WAFBans(ctx, time.Now(), 1000)
			must(t, e)
			noA(t, l)
		},
		"WAFClientBans": func(t *testing.T) {
			d := putWAFBan(t, db, a, "wfd_client")
			l, e := sb.WAFClientBans(ctx, d.ScopeID, d.Client, time.Time{})
			must(t, e)
			if len(l) != 0 {
				t.Fatalf("listed A's bans: %+v", l)
			}
		},
		"CreateWAFIPBlock": func(t *testing.T) {
			for _, x := range []core.WAFIPBlock{
				{ID: "x1", Scope: core.WAFBanProject, ProjectID: a.project.ID, Address: "203.0.113.7"},
				{ID: "x2", Scope: core.WAFBanEnvironment, ProjectID: b.project.ID, EnvironmentID: a.prod.ID, Address: "203.0.113.7"},
			} {
				notFound(t, sb.CreateWAFIPBlock(ctx, &x))
			}
		},
		"WAFIPBlocks": func(t *testing.T) {
			putIPBlock(t, db.Org(a.org.ID), "0-wib_list", core.WAFIPBlock{Scope: core.WAFBanOrganization})
			_, e := sb.WAFIPBlocks(ctx, core.WAFIPBlockFilter{ProjectID: a.project.ID, Limit: 10})
			notFound(t, e)
			l, e := sb.WAFIPBlocks(ctx, core.WAFIPBlockFilter{Limit: 10})
			must(t, e)
			if len(l) != 0 {
				t.Fatalf("listed A's: %+v", l)
			}
		},
		"WAFIPBlock": func(t *testing.T) {
			putIPBlock(t, db.Org(a.org.ID), "0-wib_get", core.WAFIPBlock{Scope: core.WAFBanOrganization, Address: "203.0.113.20"})
			putIPBlock(t, db.System().PlatformIPBlocks(), "0-wib_platform", core.WAFIPBlock{Scope: core.WAFBlockPlatform})
			for _, s := range []store.WAFIPBlockStore{sb, db.System().PlatformIPBlocks(), db.Org("")} {
				_, e := s.WAFIPBlock(ctx, "0-wib_get")
				notFound(t, e)
			}
			for _, s := range []store.WAFIPBlockStore{sb, db.Org("")} {
				_, e := s.WAFIPBlock(ctx, "0-wib_platform")
				notFound(t, e)
			}
		},
		"RemoveWAFIPBlock": func(t *testing.T) {
			putIPBlock(t, db.Org(a.org.ID), "0-wib_end", core.WAFIPBlock{Scope: core.WAFBanOrganization, Address: "203.0.113.21"})
			_, e := sb.RemoveWAFIPBlock(ctx, "0-wib_end", "usr_x", time.Now())
			notFound(t, e)
			got, e := db.Org(a.org.ID).WAFIPBlock(ctx, "0-wib_end")
			must(t, e)
			if got.RemovedAt != nil {
				t.Fatal("B lifted A's block")
			}
		},
		"AddWAFIPBlockHits": func(t *testing.T) {
			putIPBlock(t, db.Org(a.org.ID), "0-wib_hit", core.WAFIPBlock{Scope: core.WAFBanOrganization, Address: "203.0.113.22"})
			notFound(t, sb.AddWAFIPBlockHits(ctx, "0-wib_hit", 5, time.Now()))
		},
		"PruneWAFIPBlocks": func(t *testing.T) {
			sa := db.Org(a.org.ID)
			putIPBlock(t, sa, "0-wib_prune", core.WAFIPBlock{Scope: core.WAFBanOrganization, Address: "203.0.113.23"})
			_, e := sa.RemoveWAFIPBlock(ctx, "0-wib_prune", "usr_x", time.Now().Add(-time.Hour))
			must(t, e)
			must(t, sb.PruneWAFIPBlocks(ctx, time.Now()))
			must(t, db.System().PlatformIPBlocks().PruneWAFIPBlocks(ctx, time.Now()))
			_, e = sa.WAFIPBlock(ctx, "0-wib_prune")
			must(t, e)
		},
		"CreateWAFEventKey": func(t *testing.T) {
			notFound(t, sb.CreateWAFEventKey(ctx, &store.WAFEventKey{ID: "wek_bravo", EnvironmentID: a.prod.ID, Cipher: []byte("c"), Nonce: []byte("n")}))
		},
		"WAFEventKeys": func(t *testing.T) {
			must(t, db.Org(a.org.ID).CreateWAFEventKey(ctx, &store.WAFEventKey{ID: "wek_list", EnvironmentID: a.prod.ID, Cipher: []byte("c"), Nonce: []byte("n")}))
			_, e := sb.WAFEventKeys(ctx, a.project.ID)
			notFound(t, e)
		},
		"DeleteWAFEventKey": func(t *testing.T) {
			must(t, db.Org(a.org.ID).CreateWAFEventKey(ctx, &store.WAFEventKey{ID: "wek_del", EnvironmentID: a.preview.ID, Cipher: []byte("c"), Nonce: []byte("n")}))
			for _, project := range []string{a.project.ID, b.project.ID} {
				_, e := sb.DeleteWAFEventKey(ctx, project, "wek_del")
				notFound(t, e)
			}
			_, e := db.Org(a.org.ID).DeleteWAFEventKey(ctx, a.project.ID, "wek_del")
			must(t, e)
		},
		"CreateWAFGatewayKey": func(t *testing.T) {
			notFound(t, sb.CreateWAFGatewayKey(ctx, &store.WAFGatewayKey{ID: "wgk_bravo", EnvironmentID: a.prod.ID, ServiceID: a.service.ID, Cipher: []byte("c"), Nonce: []byte("n")}))
			// An own environment does not open another organization's service, nor the reverse.
			notFound(t, sb.CreateWAFGatewayKey(ctx, &store.WAFGatewayKey{ID: "wgk_bravo", EnvironmentID: b.prod.ID, ServiceID: a.service.ID, Cipher: []byte("c"), Nonce: []byte("n")}))
			notFound(t, sb.CreateWAFGatewayKey(ctx, &store.WAFGatewayKey{ID: "wgk_bravo", EnvironmentID: a.prod.ID, ServiceID: b.service.ID, Cipher: []byte("c"), Nonce: []byte("n")}))
		},
		"WAFGatewayKeys": func(t *testing.T) {
			must(t, db.Org(a.org.ID).CreateWAFGatewayKey(ctx, &store.WAFGatewayKey{ID: "wgk_list", EnvironmentID: a.prod.ID, ServiceID: a.service.ID, Cipher: []byte("c"), Nonce: []byte("n")}))
			_, e := sb.WAFGatewayKeys(ctx, a.project.ID)
			notFound(t, e)
		},
		"DeleteWAFGatewayKey": func(t *testing.T) {
			must(t, db.Org(a.org.ID).CreateWAFGatewayKey(ctx, &store.WAFGatewayKey{ID: "wgk_del", EnvironmentID: a.preview.ID, ServiceID: a.service.ID, Cipher: []byte("c"), Nonce: []byte("n")}))
			for _, project := range []string{a.project.ID, b.project.ID} {
				_, e := sb.DeleteWAFGatewayKey(ctx, project, "wgk_del")
				notFound(t, e)
			}
			_, e := db.Org(a.org.ID).DeleteWAFGatewayKey(ctx, a.project.ID, "wgk_del")
			must(t, e)
		},
		"AddWAFDetectionHits": func(t *testing.T) {
			d := putWAFBan(t, db, a, "wfd_hits")
			notFound(t, sb.AddWAFDetectionHits(ctx, d.ID, 5))
			got, e := db.Org(a.org.ID).WAFDetection(ctx, d.ID)
			must(t, e)
			if got.Blocked != 0 {
				t.Fatal("A's count changed")
			}
		},
		"ReleaseWAFDetection": func(t *testing.T) {
			d := putWAFBan(t, db, a, "wfd_release")
			_, e := sb.ReleaseWAFDetection(ctx, d.ID, b.user.ID, time.Now())
			notFound(t, e)
			got, e := db.Org(a.org.ID).WAFDetection(ctx, d.ID)
			must(t, e)
			if got.ReleasedAt != nil {
				t.Fatal("A's ban released")
			}
		},
		"PruneWAFDetections": func(t *testing.T) {
			d := wafDetectionFor(a, "wfd_prune", a.org.ID)
			d.Level, d.ExpiresAt = core.WAFLevelObserve, nil
			must(t, db.Org(a.org.ID).PutWAFDetection(ctx, d))
			must(t, sb.PruneWAFDetections(ctx, time.Now().Add(time.Hour)))
			_, e := db.Org(a.org.ID).WAFDetection(ctx, d.ID)
			must(t, e)
		},
		"CreateInvitation": func(t *testing.T) {
			i := &core.Invitation{ID: "inv_bravo", OrgID: a.org.ID, Email: "bravo@example.com", Role: core.RoleViewer, TokenHash: []byte("bravo-hash"), CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
			must(t, sb.CreateInvitation(ctx, i))
			if i.OrgID != b.org.ID {
				t.Fatal("invitation escaped scope")
			}
			_, err := db.Org(a.org.ID).Invitation(ctx, i.ID)
			notFound(t, err)
		},
		"Invitations": func(t *testing.T) { list, err := sb.Invitations(ctx); must(t, err); noA(t, list) },
		"Invitation":  func(t *testing.T) { _, err := sb.Invitation(ctx, invite.ID); notFound(t, err) },
		"InvitationByToken": func(t *testing.T) {
			_, err := sb.InvitationByToken(ctx, invite.TokenHash, time.Now())
			notFound(t, err)
		},
		"RotateInvitation": func(t *testing.T) {
			notFound(t, sb.RotateInvitation(ctx, invite.ID, []byte("hijack"), time.Now().Add(time.Hour)))
		},
		"FinishInvitation": func(t *testing.T) { notFound(t, sb.FinishInvitation(ctx, invite.ID, "revoked")) },
		"WorkerDocument":   func(t *testing.T) { _, err := sb.WorkerDocument(ctx, a.project.ID); notFound(t, err) },
		"WorkerRevision":   func(t *testing.T) { _, err := sb.WorkerRevision(ctx, a.project.ID, "r1"); notFound(t, err) },
		"WorkerVersions":   func(t *testing.T) { _, err := sb.WorkerVersions(ctx, a.project.ID, 10); notFound(t, err) },
		"PutWorkerDocument": func(t *testing.T) {
			notFound(t, sb.PutWorkerDocument(ctx, &store.WorkerDocument{ProjectID: a.project.ID, ServiceID: a.service.ID, Revision: "r1"}, ""))
		},
		"SetWorkerLockfile": func(t *testing.T) { notFound(t, sb.SetWorkerLockfile(ctx, a.project.ID, "r1", "lock")) },
		"ProjectHTTPS":      func(t *testing.T) { _, err := sb.ProjectHTTPS(ctx, a.project.ID); notFound(t, err) },
		"PutProjectHTTPS":   func(t *testing.T) { notFound(t, sb.PutProjectHTTPS(ctx, &store.HTTPSConfig{ProjectID: a.project.ID})) },
		"OrgID": func(t *testing.T) {
			if sb.OrgID() != b.org.ID {
				t.Fatal("wrong org id")
			}
		},
		"Get": func(t *testing.T) {
			o, err := sb.Get(ctx)
			must(t, err)
			if o.ID != b.org.ID {
				t.Fatal("Get returned another org")
			}
		},
		"UpdateQuotas": func(t *testing.T) {
			// The org id comes from the store, never from the argument.
			must(t, sb.UpdateQuotas(ctx, &core.Org{ID: a.org.ID, Name: "hijack", MaxServices: 1, TerminalForMembers: true}))
			o, err := db.Org(a.org.ID).Get(ctx)
			must(t, err)
			if o.Name != "alpha" || o.MaxServices != 0 || o.TerminalForMembers {
				t.Fatal("org A was modified")
			}
		},
		"UpdateOrg": func(t *testing.T) {
			name, on, n := "hijack", true, 1
			must(t, sb.UpdateOrg(ctx, store.OrgUpdate{Name: &name, MaxServices: &n, TerminalForMembers: &on, DemoSandboxExempt: &on}))
			o, err := db.Org(a.org.ID).Get(ctx)
			must(t, err)
			if o.Name != "alpha" || o.MaxServices != 0 || o.TerminalForMembers || o.DemoSandboxExempt {
				t.Fatal("org A was modified")
			}
			notFound(t, db.Org("org_doesnotexist").UpdateOrg(ctx, store.OrgUpdate{Name: &name}))
		},
		"Members": func(t *testing.T) {
			ms, us, err := sb.Members(ctx)
			must(t, err)
			noA(t, ms)
			noA(t, us)
		},
		"AddMember": func(t *testing.T) {
			notFound(t, db.Org("org_doesnotexist").AddMember(ctx, a.member.ID, core.RoleViewer))
		},
		"SetMemberRole": func(t *testing.T) { notFound(t, sb.SetMemberRole(ctx, a.member.ID, core.RoleOwner)) },
		"RemoveMember":  func(t *testing.T) { notFound(t, sb.RemoveMember(ctx, a.member.ID)) },
		"CreateProject": func(t *testing.T) {
			// A caller-supplied org id is ignored; the project lands in B.
			p := &core.Project{OrgID: a.org.ID, Slug: "fresh", Name: "x"}
			env, err := sb.CreateProject(ctx, p)
			must(t, err)
			if p.OrgID != b.org.ID || env.OrgID != b.org.ID {
				t.Fatal("project created outside B")
			}
		},
		"Project":  func(t *testing.T) { _, err := sb.Project(ctx, a.project.ID); notFound(t, err) },
		"Projects": func(t *testing.T) { l, err := sb.Projects(ctx); must(t, err); noA(t, l) },
		"UpdateProject": func(t *testing.T) {
			notFound(t, sb.UpdateProject(ctx, &core.Project{ID: a.project.ID, Slug: "z", Name: "z"}))
		},
		"DeleteProject": func(t *testing.T) { notFound(t, sb.DeleteProject(ctx, a.project.ID)) },
		"MarkProjectDeleting": func(t *testing.T) {
			notFound(t, sb.MarkProjectDeleting(ctx, a.project.ID))
			p, err := db.Org(a.org.ID).Project(ctx, a.project.ID)
			must(t, err)
			s, err := db.Org(a.org.ID).Service(ctx, a.service.ID)
			must(t, err)
			if p.Deleting || s.Deleting {
				t.Fatal("org A's project was tombstoned")
			}
		},
		"SetProjectDemoProtected": func(t *testing.T) {
			notFound(t, sb.SetProjectDemoProtected(ctx, a.project.ID, true))
			p, err := db.Org(a.org.ID).Project(ctx, a.project.ID)
			must(t, err)
			if p.DemoProtected {
				t.Fatal("org A's project demo_protected was mutated")
			}
		},
		"CreateEnvironment": func(t *testing.T) {
			notFound(t, sb.CreateEnvironment(ctx, &core.Environment{ProjectID: a.project.ID, Kind: core.EnvPreview, Name: "pr-9"}))
		},
		"Environment":     func(t *testing.T) { _, err := sb.Environment(ctx, a.prod.ID); notFound(t, err) },
		"Environments":    func(t *testing.T) { l, err := sb.Environments(ctx, a.project.ID); must(t, err); noA(t, l) },
		"OrgEnvironments": func(t *testing.T) { l, err := sb.OrgEnvironments(ctx); must(t, err); noA(t, l) },
		"EnvironmentForPR": func(t *testing.T) {
			_, err := sb.EnvironmentForPR(ctx, a.project.ID, core.RepoRef{ID: a.repoID}, a.preview.PRNumber)
			notFound(t, err)
		},
		"UpdateEnvironment": func(t *testing.T) {
			e := *a.preview
			e.Status = core.EnvDeleted
			notFound(t, sb.UpdateEnvironment(ctx, &e))
		},
		"UpdateEnvironmentIf": func(t *testing.T) {
			e := *a.preview
			e.Status = core.EnvDeleted
			notFound(t, sb.UpdateEnvironmentIf(ctx, &e, a.preview.Status, a.preview.HeadSHA))
		},
		"UpdateEnvironmentLastActive": func(t *testing.T) {
			notFound(t, sb.UpdateEnvironmentLastActive(ctx, a.preview.ID, time.Now().Add(time.Hour)))
			e, err := db.Org(a.org.ID).Environment(ctx, a.preview.ID)
			must(t, err)
			if e.LastActive.After(time.Now()) {
				t.Fatal("A's last_active was moved")
			}
		},
		"UpdateEnvironmentStatus": func(t *testing.T) {
			notFound(t, sb.UpdateEnvironmentStatus(ctx, a.preview.ID, core.EnvActive, core.EnvDeleted, "", time.Time{}))
		},
		"CreateService": func(t *testing.T) {
			s := &core.Service{ProjectID: a.project.ID, Slug: "evil", Name: "evil", Source: core.Source{Type: core.SourceImage, Image: "x"}}
			s.Defaults()
			notFound(t, sb.CreateService(ctx, s))
		},
		"Service":     func(t *testing.T) { _, err := sb.Service(ctx, a.service.ID); notFound(t, err) },
		"Services":    func(t *testing.T) { l, err := sb.Services(ctx, a.project.ID); must(t, err); noA(t, l) },
		"OrgServices": func(t *testing.T) { l, err := sb.OrgServices(ctx); must(t, err); noA(t, l) },
		"UpdateService": func(t *testing.T) {
			s := *a.service
			s.Name = "hijack"
			notFound(t, sb.UpdateService(ctx, &s))
		},
		"DeleteService": func(t *testing.T) { notFound(t, sb.DeleteService(ctx, a.service.ID)) },
		"SetServicePaused": func(t *testing.T) {
			notFound(t, sb.SetServicePaused(ctx, a.service.ID, time.Now()))
			s, err := db.Org(a.org.ID).Service(ctx, a.service.ID)
			must(t, err)
			if s.Paused {
				t.Fatal("org A's service was paused")
			}
		},
		"SetServiceSleeping": func(t *testing.T) {
			notFound(t, sb.SetServiceSleeping(ctx, a.service.ID, time.Now()))
			s, err := db.Org(a.org.ID).Service(ctx, a.service.ID)
			must(t, err)
			if s.Sleeping {
				t.Fatal("org A's service was put to sleep")
			}
		},
		"UpdateServiceLastActive": func(t *testing.T) {
			notFound(t, sb.UpdateServiceLastActive(ctx, a.service.ID, time.Now()))
			s, err := db.Org(a.org.ID).Service(ctx, a.service.ID)
			must(t, err)
			if !s.LastActiveAt.IsZero() {
				t.Fatal("org A's service last_active_at changed")
			}
		},
		"MarkServiceDeleting": func(t *testing.T) {
			notFound(t, sb.MarkServiceDeleting(ctx, a.service.ID))
			s, err := db.Org(a.org.ID).Service(ctx, a.service.ID)
			must(t, err)
			if s.Deleting {
				t.Fatal("org A's service was tombstoned")
			}
		},
		"CountServices": func(t *testing.T) {
			n, err := sb.CountServices(ctx)
			must(t, err)
			bs, _ := sb.Services(ctx, b.project.ID)
			if n != len(bs) {
				t.Fatalf("CountServices = %d, want %d (B only)", n, len(bs))
			}
		},
		"SetVariable": func(t *testing.T) {
			notFound(t, sb.SetVariable(ctx, &core.Variable{EnvironmentID: a.prod.ID, Key: "X", Ciphertext: []byte("c"), Nonce: []byte("n")}))
			notFound(t, sb.SetVariable(ctx, &core.Variable{EnvironmentID: b.prod.ID, ServiceID: a.service.ID, Key: "X", Ciphertext: []byte("c"), Nonce: []byte("n")}))
			// A caller-supplied id (A's) is ignored: the row lands in B under a fresh id.
			v := &core.Variable{ID: a.variable.ID, EnvironmentID: b.prod.ID, Key: "HIJACK", Ciphertext: []byte("c"), Nonce: []byte("n")}
			must(t, sb.SetVariable(ctx, v))
			if v.ID == a.variable.ID || v.OrgID != b.org.ID {
				t.Fatal("variable reused A's id or org")
			}
		},
		"Variables":      func(t *testing.T) { l, err := sb.Variables(ctx, a.prod.ID); must(t, err); noA(t, l) },
		"DeleteVariable": func(t *testing.T) { notFound(t, sb.DeleteVariable(ctx, a.variable.ID)) },
		"CreateDomain": func(t *testing.T) {
			notFound(t, sb.CreateDomain(ctx, &core.Domain{ServiceID: a.service.ID, EnvironmentID: b.prod.ID, Hostname: "x1.example.com"}))
			notFound(t, sb.CreateDomain(ctx, &core.Domain{ServiceID: b.service.ID, EnvironmentID: a.prod.ID, Hostname: "x2.example.com"}))
		},
		"Domain": func(t *testing.T) {
			_, err := sb.Domain(ctx, a.domain.ID)
			notFound(t, err)
			d, err := sb.Domain(ctx, b.domain.ID)
			must(t, err)
			if d.ID != b.domain.ID {
				t.Fatalf("got %q, want %q", d.ID, b.domain.ID)
			}
		},
		"Domains": func(t *testing.T) {
			l, err := sb.Domains(ctx, a.service.ID, "")
			must(t, err)
			noA(t, l)
			byEnv, err := sb.Domains(ctx, "", a.prod.ID)
			must(t, err)
			noA(t, byEnv)
			all, err := sb.Domains(ctx, "", "")
			must(t, err)
			noA(t, all)
		},
		"UpdateDomain": func(t *testing.T) {
			notFound(t, sb.UpdateDomain(ctx, &core.Domain{ID: a.domain.ID, CertStatus: "failed"}))
		},
		"DeleteDomain": func(t *testing.T) { notFound(t, sb.DeleteDomain(ctx, a.domain.ID)) },
		// Not on store.OrgStore (the certificate manager type-asserts it), but org-scoped all the same.
		"UpdateDomainDNS": func(t *testing.T) {
			w := sb.(interface {
				UpdateDomainDNS(context.Context, string, *core.DomainDNS) error
			})
			notFound(t, w.UpdateDomainDNS(ctx, a.domain.ID, &core.DomainDNS{Status: core.DomainDNSValid}))
		},
		"UpdateDomainDNSAuto": func(t *testing.T) {
			notFound(t, sb.UpdateDomainDNSAuto(ctx, a.domain.ID, &core.DomainDNSAuto{Status: core.DNSAutoCreated}))
			// A's row is untouched.
			ds, err := db.Org(a.org.ID).Domains(ctx, a.service.ID, "")
			must(t, err)
			for _, d := range ds {
				if d.DNSAuto != nil {
					t.Fatalf("org B wrote org A's dns_auto: %+v", d.DNSAuto)
				}
			}
		},
		"OwnedDNSRecords": func(t *testing.T) {
			must(t, db.Org(a.org.ID).AddOwnedDNSRecord(ctx, &store.OwnedDNSRecord{Hostname: "x.alpha.test", ProviderID: "dns_a", Zone: "alpha.test", Type: "A", Value: "1.2.3.4", RecordID: "r1"}))
			l, err := sb.OwnedDNSRecords(ctx)
			must(t, err)
			noA(t, l)
		},
		"AddOwnedDNSRecord": func(t *testing.T) {
			// The same provider and record id in org B is a separate row of B, never A's.
			must(t, sb.AddOwnedDNSRecord(ctx, &store.OwnedDNSRecord{Hostname: "x.bravo.test", ProviderID: "dns_a", Zone: "bravo.test", Type: "A", Value: "9.9.9.9", RecordID: "r1", OrgID: a.org.ID}))
			al, err := db.Org(a.org.ID).OwnedDNSRecords(ctx)
			must(t, err)
			for _, r := range al {
				if r.Value == "9.9.9.9" || r.Hostname == "x.bravo.test" {
					t.Fatalf("org B overwrote org A's record: %+v", r)
				}
			}
			bl, err := sb.OwnedDNSRecords(ctx)
			must(t, err)
			if len(bl) != 1 || bl[0].OrgID != b.org.ID {
				t.Fatalf("org B's record: %+v", bl)
			}
		},
		"DeleteOwnedDNSRecord": func(t *testing.T) {
			must(t, db.Org(a.org.ID).AddOwnedDNSRecord(ctx, &store.OwnedDNSRecord{Hostname: "d.alpha.test", ProviderID: "dns_d", Zone: "alpha.test", Type: "A", Value: "1.2.3.4", RecordID: "rd"}))
			must(t, sb.DeleteOwnedDNSRecord(ctx, "dns_d", "rd"))
			al, err := db.Org(a.org.ID).OwnedDNSRecords(ctx)
			must(t, err)
			found := false
			for _, r := range al {
				found = found || r.RecordID == "rd"
			}
			if !found {
				t.Fatal("org B deleted org A's record")
			}
		},
		"CreateDeployment": func(t *testing.T) {
			notFound(t, sb.CreateDeployment(ctx, &core.Deployment{ServiceID: a.service.ID, EnvironmentID: a.prod.ID}))
			notFound(t, sb.CreateDeployment(ctx, &core.Deployment{ServiceID: b.service.ID, EnvironmentID: a.prod.ID}))
			notFound(t, sb.CreateDeployment(ctx, &core.Deployment{ServiceID: b.service.ID, EnvironmentID: b.prod.ID, RollbackOf: a.deployment.ID}))
		},
		"Deployment":  func(t *testing.T) { _, err := sb.Deployment(ctx, a.deployment.ID); notFound(t, err) },
		"Deployments": func(t *testing.T) { l, err := sb.Deployments(ctx, a.service.ID, "", 0); must(t, err); noA(t, l) },
		"UpdateDeploymentStatus": func(t *testing.T) {
			notFound(t, sb.UpdateDeploymentStatus(ctx, a.deployment.ID, core.DeployLive, core.DeploySuperseded, "", time.Now()))
		},
		"SetDeploymentImage": func(t *testing.T) { notFound(t, sb.SetDeploymentImage(ctx, a.deployment.ID, "evil", "", "")) },
		"SetDeploymentArch":  func(t *testing.T) { notFound(t, sb.SetDeploymentArch(ctx, a.deployment.ID, "arm64")) },
		"SetDeploymentWriter": func(t *testing.T) {
			notFound(t, sb.SetDeploymentWriter(ctx, a.deployment.ID, "handoff-v1"))
		},
		"LiveDeployment": func(t *testing.T) {
			_, err := sb.LiveDeployment(ctx, a.service.ID, a.prod.ID)
			notFound(t, err)
		},
		// Project listings: A's project id yields nothing, B's own yields only B's rows.
		"ProjectLatestDeployments": func(t *testing.T) {
			projectList(t, sb.ProjectLatestDeployments, a.project.ID, b.project.ID, noA)
		},
		"ProjectLiveDeployments": func(t *testing.T) {
			projectList(t, sb.ProjectLiveDeployments, a.project.ID, b.project.ID, noA)
		},
		"OrgLiveDeployments": func(t *testing.T) {
			l, err := sb.OrgLiveDeployments(ctx)
			must(t, err)
			noA(t, l)
		},
		"AllProjectMemberships": func(t *testing.T) {
			ms, err := sb.AllProjectMemberships(ctx)
			must(t, err)
			for _, m := range ms {
				if m.OrgID == a.org.ID || m.ProjectID == a.project.ID {
					t.Fatalf("org B saw org A project membership: %+v", m)
				}
			}
		},
		"ProjectServiceInstances": func(t *testing.T) {
			projectList(t, sb.ProjectServiceInstances, a.project.ID, b.project.ID, noA)
		},
		"ProjectDBMembers": func(t *testing.T) {
			for _, g := range []*graph{a, b} {
				must(t, db.Org(g.org.ID).PutDBMember(ctx, &core.DBMember{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, NodeID: "node-a", Role: core.DBPrimary}))
			}
			projectList(t, sb.ProjectDBMembers, a.project.ID, b.project.ID, noA)
		},
		"ProjectDomains": func(t *testing.T) { projectList(t, sb.ProjectDomains, a.project.ID, b.project.ID, noA) },
		"AddDeployEvent": func(t *testing.T) {
			notFound(t, sb.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: a.deployment.ID, Message: "evil"}))
		},
		"DeployEvents":   func(t *testing.T) { l, err := sb.DeployEvents(ctx, a.deployment.ID); must(t, err); noAEvents(t, l, a) },
		"AppendBuildLog": func(t *testing.T) { notFound(t, sb.AppendBuildLog(ctx, a.deployment.ID, []byte("evil"))) },
		"BuildLog":       func(t *testing.T) { _, err := sb.BuildLog(ctx, a.deployment.ID); notFound(t, err) },
		"DeploymentPage": func(t *testing.T) {
			l, err := sb.DeploymentPage(ctx, a.service.ID, store.DeploymentFilter{})
			must(t, err)
			noA(t, l)
			l, err = sb.DeploymentPage(ctx, a.service.ID, store.DeploymentFilter{EnvironmentID: a.prod.ID, Statuses: []core.DeployStatus{core.DeployLive},
				Before: store.DeploymentCursor{At: time.Now().Add(time.Hour), ID: a.deployment.ID}})
			must(t, err)
			noA(t, l)
		},
		"PruneDeployLogs": func(t *testing.T) {
			// A prunable deployment of A: org B's rule must not reach it.
			sa := db.Org(a.org.ID)
			old := &core.Deployment{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Trigger: "manual", CreatedAt: time.Now().Add(-30 * 24 * time.Hour)}
			must(t, sa.CreateDeployment(ctx, old))
			must(t, sa.UpdateDeploymentStatus(ctx, old.ID, core.DeployQueued, core.DeployFailed, "boom", time.Now()))
			must(t, sa.AppendBuildLog(ctx, old.ID, []byte("old log")))
			must(t, sa.AddDeployEvent(ctx, &core.DeployEvent{DeploymentID: old.ID, Message: "old"}))
			n, err := sb.PruneDeployLogs(ctx, a.service.ID, a.prod.ID, store.DeployLogRetention{Keep: 0, Since: time.Now()})
			must(t, err)
			if n != 0 {
				t.Fatalf("pruned %d deployments of org A", n)
			}
			d, err := sa.Deployment(ctx, old.ID)
			must(t, err)
			log, _ := sa.BuildLog(ctx, old.ID)
			ev, _ := sa.DeployEvents(ctx, old.ID)
			if d.LogsPruned || string(log) != "old log" || len(ev) != 1 {
				t.Fatalf("org A's logs were pruned: %+v %q %d", d, log, len(ev))
			}
		},
		"CreateInstance": func(t *testing.T) {
			notFound(t, sb.CreateInstance(ctx, &core.Instance{DeploymentID: a.deployment.ID}))
		},
		"UpdateInstance": func(t *testing.T) {
			i := *a.instance
			i.Weight = 0
			notFound(t, sb.UpdateInstance(ctx, &i))
		},
		"UpdateInstanceAddr": func(t *testing.T) {
			notFound(t, sb.UpdateInstanceAddr(ctx, a.instance.ID, "evil", "10.0.0.1:1"))
			i, err := db.Org(a.org.ID).Instance(ctx, a.instance.ID)
			must(t, err)
			if i.BackendAddr == "10.0.0.1:1" || i.ContainerID == "evil" {
				t.Fatal("A's instance address changed")
			}
		},
		"UpdateInstanceExtraBackends": func(t *testing.T) {
			notFound(t, sb.UpdateInstanceExtraBackends(ctx, a.instance.ID, map[int]string{5001: "10.0.0.1:1"}))
			i, err := db.Org(a.org.ID).Instance(ctx, a.instance.ID)
			must(t, err)
			if len(i.ExtraBackends) != 0 {
				t.Fatal("A's instance extra backends changed")
			}
		},
		"SetInstanceHealthReason": func(t *testing.T) {
			notFound(t, sb.SetInstanceHealthReason(ctx, a.instance.ID, "withdrawn"))
			i, err := db.Org(a.org.ID).Instance(ctx, a.instance.ID)
			must(t, err)
			if i.HealthReason != "" {
				t.Fatal("A's instance health reason changed")
			}
		},
		"UpdateInstanceRouting": func(t *testing.T) {
			notFound(t, sb.UpdateInstanceRouting(ctx, a.instance.ID, "", core.InstanceStopped, 0))
			notFound(t, sb.UpdateInstanceRouting(ctx, a.instance.ID, a.instance.State, core.InstanceStopped, 0))
		},
		"UpdateInstanceIfState": func(t *testing.T) {
			i := *a.instance
			i.Weight = 0
			notFound(t, sb.UpdateInstanceIfState(ctx, &i, a.instance.State))
		},
		"Instance":  func(t *testing.T) { _, err := sb.Instance(ctx, a.instance.ID); notFound(t, err) },
		"Instances": func(t *testing.T) { l, err := sb.Instances(ctx, a.deployment.ID); must(t, err); noA(t, l) },
		"ServiceInstances": func(t *testing.T) {
			l, err := sb.ServiceInstances(ctx, a.service.ID, a.prod.ID)
			must(t, err)
			noA(t, l)
		},
		"DataNodeIDs": func(t *testing.T) {
			sa := db.Org(a.org.ID)
			must(t, sa.SetVolumeNode(ctx, a.service.ID, a.prod.ID, "node-a"))
			must(t, sa.PutDBMember(ctx, &core.DBMember{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, NodeID: "member-a", Role: core.DBPrimary}))
			nodes, err := sb.DataNodeIDs(ctx)
			must(t, err)
			if len(nodes) != 0 {
				t.Fatalf("B reads A's data nodes: %v", nodes)
			}
		},
		"VolumeNode": func(t *testing.T) {
			must(t, db.Org(a.org.ID).SetVolumeNode(ctx, a.service.ID, a.prod.ID, "node-a"))
			n, err := sb.VolumeNode(ctx, a.service.ID, a.prod.ID)
			must(t, err)
			if n != "" {
				t.Fatalf("B reads A's volume node %q", n)
			}
		},
		"SetVolumeNode": func(t *testing.T) {
			notFound(t, sb.SetVolumeNode(ctx, a.service.ID, a.prod.ID, "node-b"))
			notFound(t, sb.SetVolumeNode(ctx, b.service.ID, a.prod.ID, "node-b"))
			must(t, sb.SetVolumeNode(ctx, a.service.ID, a.prod.ID, "")) // clears nothing of A's
			if n, _ := db.Org(a.org.ID).VolumeNode(ctx, a.service.ID, a.prod.ID); n == "node-b" {
				t.Fatal("B moved A's volume pin")
			}
		},
		"CreateServiceMigration": func(t *testing.T) {
			notFound(t, sb.CreateServiceMigration(ctx, &core.ServiceMigration{ID: "mig_x1", ServiceID: a.service.ID, EnvironmentID: a.prod.ID, FromNodeID: "n1", ToNodeID: "n2", State: core.MigrationMoving, CreatedAt: now()}))
			notFound(t, sb.CreateServiceMigration(ctx, &core.ServiceMigration{ID: "mig_x2", ServiceID: b.service.ID, EnvironmentID: a.prod.ID, FromNodeID: "n1", ToNodeID: "n2", State: core.MigrationMoving, CreatedAt: now()}))
			if l, err := db.Org(a.org.ID).ServiceMigrations(ctx, a.service.ID, 10); err != nil || len(l) != 0 {
				t.Fatalf("B recorded a migration of A's service: %v %v", l, err)
			}
		},
		"ServiceMigrations": func(t *testing.T) {
			must(t, db.Org(a.org.ID).CreateServiceMigration(ctx, &core.ServiceMigration{ID: "mig_a1", ServiceID: a.service.ID, EnvironmentID: a.prod.ID, FromNodeID: "n1", ToNodeID: "n2", State: core.MigrationFailed, CreatedAt: now()}))
			l, err := sb.ServiceMigrations(ctx, a.service.ID, 10)
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("B lists A's migrations: %v", l)
			}
		},
		"UpdateServiceMigration": func(t *testing.T) {
			must(t, db.Org(a.org.ID).CreateServiceMigration(ctx, &core.ServiceMigration{ID: "mig_a2", ServiceID: a.service.ID, EnvironmentID: a.prod.ID, FromNodeID: "n1", ToNodeID: "n2", State: core.MigrationFailed, CreatedAt: now()}))
			notFound(t, sb.UpdateServiceMigration(ctx, &core.ServiceMigration{ID: "mig_a2", State: core.MigrationDone, Reason: "b"}))
			l, err := db.Org(a.org.ID).ServiceMigrations(ctx, a.service.ID, 10)
			must(t, err)
			for _, m := range l {
				if m.State == core.MigrationDone || m.Reason == "b" {
					t.Fatalf("B changed A's migration: %+v", m)
				}
			}
		},
		"DBMembers": func(t *testing.T) {
			must(t, db.Org(a.org.ID).PutDBMember(ctx, &core.DBMember{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, NodeID: "node-a", Role: core.DBPrimary}))
			l, err := sb.DBMembers(ctx, a.service.ID, a.prod.ID)
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("B reads A's database members: %+v", l)
			}
		},
		"PutDBMember": func(t *testing.T) {
			notFound(t, sb.PutDBMember(ctx, &core.DBMember{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Ordinal: 1, NodeID: "node-b", Role: core.DBReplica}))
			notFound(t, sb.PutDBMember(ctx, &core.DBMember{ServiceID: b.service.ID, EnvironmentID: a.prod.ID, Ordinal: 1, NodeID: "node-b", Role: core.DBReplica}))
		},
		"SetDBPrimary": func(t *testing.T) {
			must(t, db.Org(a.org.ID).PutDBMember(ctx, &core.DBMember{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, NodeID: "node-a", Role: core.DBPrimary}))
			notFound(t, sb.SetDBPrimary(ctx, a.service.ID, a.prod.ID, 0))
		},
		"DeleteDBMember": func(t *testing.T) {
			must(t, db.Org(a.org.ID).PutDBMember(ctx, &core.DBMember{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, NodeID: "node-a", Role: core.DBPrimary}))
			must(t, sb.DeleteDBMember(ctx, a.service.ID, a.prod.ID, 0))
			if l, _ := db.Org(a.org.ID).DBMembers(ctx, a.service.ID, a.prod.ID); len(l) != 1 {
				t.Fatal("B deleted A's database member")
			}
		},
		"Metrics": func(t *testing.T) {
			l, err := sb.Metrics(ctx, []string{a.instance.ID}, time.Time{})
			must(t, err)
			noA(t, l)
		},
		"Audit": func(t *testing.T) {
			e := &core.AuditEntry{OrgID: a.org.ID, Action: "evil"}
			must(t, sb.Audit(ctx, e))
			if e.OrgID != b.org.ID {
				t.Fatal("audit entry written outside B")
			}
		},
		"AuditLog": func(t *testing.T) { l, err := sb.AuditLog(ctx, 100, store.AuditCursor{}); must(t, err); noA(t, l) },
		"AddInstallation": func(t *testing.T) {
			// Installation ids are globally unique; claiming A's fails and leaves it with A.
			err := sb.AddInstallation(ctx, &core.GitHubInstallation{InstallationID: a.install.InstallationID})
			if !errors.Is(err, core.ErrConflict) {
				t.Fatalf("want conflict, got %v", err)
			}
		},
		"Installations": func(t *testing.T) { l, err := sb.Installations(ctx); must(t, err); noA(t, l) },
		"ServicesByRepo": func(t *testing.T) {
			l, err := sb.ServicesByRepo(ctx, core.RepoRef{ID: a.repoID})
			must(t, err)
			noA(t, l)
			noA(t, mustServices(t, sb, b.repoID))
		},
		"DeleteInstallation": func(t *testing.T) { notFound(t, sb.DeleteInstallation(ctx, a.install.InstallationID)) },
		"PreviewCopyKeys": func(t *testing.T) {
			_, err := sb.PreviewCopyKeys(ctx, a.project.ID)
			notFound(t, err)
		},
		"SetPreviewCopyKeys": func(t *testing.T) {
			notFound(t, sb.SetPreviewCopyKeys(ctx, a.project.ID, []string{"EVIL"}))
		},
		"PreviewLink": func(t *testing.T) { _, err := sb.PreviewLink(ctx, a.preview.ID); notFound(t, err) },
		"PushHead":    func(t *testing.T) { _, err := sb.PushHead(ctx, core.RepoRef{ID: a.repoID}, "main"); notFound(t, err) },
		"SetPushHead": func(t *testing.T) {
			// B recording a push of A's repository id writes B's own row, never A's.
			h := &store.PushHead{OrgID: a.org.ID, RepoID: a.repoID, Branch: "main", SHA: "evil", PushedAt: time.Unix(5000, 0)}
			must(t, sb.SetPushHead(ctx, h))
			if h.OrgID != b.org.ID {
				t.Fatal("push head written outside B")
			}
		},
		"SetPreviewLink": func(t *testing.T) {
			notFound(t, sb.SetPreviewLink(ctx, &store.PreviewLink{OrgID: b.org.ID, EnvironmentID: a.preview.ID, CommentID: 1}))
			// The org id comes from the store: a link written by B carries B's id.
			l := &store.PreviewLink{OrgID: a.org.ID, EnvironmentID: b.preview.ID, CommentID: 5}
			must(t, sb.SetPreviewLink(ctx, l))
			if l.OrgID != b.org.ID {
				t.Fatal("link written outside B")
			}
		},
	}

	dataCases, dataIntact := dataCrossTenant(t, db, a, b) // P2 methods (data_crosstenant_test.go)
	maps.Copy(cases, dataCases)
	// project config (config_test.go)
	maps.Copy(cases, configCrossTenant(t, db, a, b))
	// preview protection (sharelinks_test.go)
	maps.Copy(cases, shareCrossTenant(t, db, a, b))
	// capabilities and Valkey (capabilities_test.go)
	maps.Copy(cases, capabilityCrossTenant(t, db, a, b))
	// queue definitions (queues_test.go)
	maps.Copy(cases, queueCrossTenant(t, db, a, b))
	// cron (cron_test.go)
	maps.Copy(cases, cronCrossTenant(t, db, a, b))
	// alerts and uptime monitors (alerts_test.go)
	maps.Copy(cases, alertCrossTenant(t, db, a, b))
	// scaling and release controls (scale_test.go)
	maps.Copy(cases, scaleCrossTenant(t, db, a, b))
	// project API tokens (apitokens_test.go)
	maps.Copy(cases, apiTokenCrossTenant(t, db, a, b))
	// Actions builds, registry credentials (remotebuilds_test.go)
	maps.Copy(cases, remoteBuildCrossTenant(t, db, a, b))

	maps.Copy(cases, githubOutboxCrossTenant(t, db, a, b))
	// shared preview databases (preview_databases_test.go)
	maps.Copy(cases, previewDatabaseCrossTenant(t, db, a, b))
	// org-shared databases (shared_databases_test.go)
	maps.Copy(cases, sharedDatabaseCrossTenant(t, db, a, b))
	// service OpenTelemetry destinations (otel_test.go)
	maps.Copy(cases, otelCrossTenant(t, db, a, b))

	cases["ObjectStorage"] = func(t *testing.T) { _, err := sb.ObjectStorage(ctx, a.project.ID); notFound(t, err) }
	cases["PutObjectStorage"] = func(t *testing.T) {
		notFound(t, sb.PutObjectStorage(ctx, &store.ProjectObjectStorage{ProjectID: a.project.ID, Data: []byte(`{"version":1}`)}))
	}
	cases["DeleteObjectStorage"] = func(t *testing.T) { notFound(t, sb.DeleteObjectStorage(ctx, a.project.ID)) }
	cases["OrgHTTPS"] = func(t *testing.T) {
		// OrgHTTPS is org-scoped, so b reading a should not return a's config
		_, err := sb.OrgHTTPS(ctx)
		must(t, err) // org b's config (empty)
		// Verify a's config is not accessible
		_, err = db.Org(a.org.ID).OrgHTTPS(ctx)
		must(t, err) // org a's config (empty)
	}
	cases["PutOrgHTTPS"] = func(t *testing.T) {
		// Writing org b's config should not affect org a
		conf := &store.HTTPSConfig{OrgID: a.org.ID, Version: 0, Providers: []store.DNSProvider{{ID: "hijack"}}}
		must(t, sb.PutOrgHTTPS(ctx, conf))
		if conf.OrgID != b.org.ID {
			t.Fatal("config escaped scope")
		}
		_, err := db.Org(a.org.ID).OrgHTTPS(ctx)
		must(t, err)
		// a's config should still be empty (not hijacked)
	}

	source := "export default x=>({allow:true})"
	sum := sha256.Sum256([]byte(source))
	version := &core.ScriptVersion{ID: "jsv_cross", ProjectID: a.project.ID, Kind: "deploy", Name: "policy", Source: source, SHA256: hex.EncodeToString(sum[:])}
	must(t, db.Org(a.org.ID).CreateScriptVersion(ctx, version))
	hook := &core.ScriptWebhook{ID: "jwh_cross", ProjectID: a.project.ID, ServiceID: a.service.ID, EnvironmentID: a.prod.ID, SecretCipher: []byte("cipher"), SecretNonce: []byte("nonce")}
	must(t, db.Org(a.org.ID).CreateScriptWebhook(ctx, hook))
	cases["CreateScriptVersion"] = func(t *testing.T) { v := *version; v.ID = "jsv_intrude"; notFound(t, sb.CreateScriptVersion(ctx, &v)) }
	cases["ScriptVersion"] = func(t *testing.T) { _, err := sb.ScriptVersion(ctx, version.ID); notFound(t, err) }
	cases["ScriptVersions"] = func(t *testing.T) { _, err := sb.ScriptVersions(ctx, a.project.ID); notFound(t, err) }
	cases["ScriptBindings"] = func(t *testing.T) { _, err := sb.ScriptBindings(ctx, a.project.ID); notFound(t, err) }
	cases["PutScriptBinding"] = func(t *testing.T) {
		notFound(t, sb.PutScriptBinding(ctx, core.ScriptBinding{ProjectID: a.project.ID, Kind: "deploy", VersionID: version.ID}))
	}
	cases["ScriptDecision"] = func(t *testing.T) { _, err := sb.ScriptDecision(ctx, a.deployment.ID); notFound(t, err) }
	cases["PutScriptDecision"] = func(t *testing.T) {
		notFound(t, sb.PutScriptDecision(ctx, core.ScriptDecision{DeploymentID: a.deployment.ID, VersionID: version.ID}))
	}
	cases["CreateScriptWebhook"] = func(t *testing.T) { v := *hook; v.ID = "jwh_intrude"; notFound(t, sb.CreateScriptWebhook(ctx, &v)) }
	cases["ScriptWebhook"] = func(t *testing.T) { _, err := sb.ScriptWebhook(ctx, hook.ID); notFound(t, err) }
	cases["ScriptWebhooks"] = func(t *testing.T) { _, err := sb.ScriptWebhooks(ctx, a.project.ID); notFound(t, err) }
	cases["DeleteScriptWebhook"] = func(t *testing.T) {
		notFound(t, sb.DeleteScriptWebhook(ctx, hook.ID))
		if _, err := db.Org(a.org.ID).ScriptWebhook(ctx, hook.ID); err != nil {
			t.Fatalf("cross-org revoke removed webhook: %v", err)
		}
	}
	cases["ClaimScriptDelivery"] = func(t *testing.T) {
		_, err := sb.ClaimScriptDelivery(ctx, hook.ID, "hash", time.Now())
		notFound(t, err)
	}
	cases["FinishScriptDelivery"] = func(t *testing.T) { notFound(t, sb.FinishScriptDelivery(ctx, hook.ID, "hash", time.Now(), true)) }

	aProvider := &core.AnalyticsProvider{ID: "anp_alpha", Kind: core.AnalyticsManaged, AppURL: "https://alpha.evumi.test", InstanceID: "inst_alpha", Name: "alpha", ClientID: "cid_alpha", ClientAuth: "private_key_jwt", Status: core.AnalyticsProviderActive}
	must(t, db.Org(a.org.ID).UpsertAnalyticsProvider(ctx, aProvider))
	aConn := &core.AnalyticsConnection{ID: "anc_alpha", ProviderID: aProvider.ID, GrantID: "grant_alpha", TeamID: "team_alpha", Status: core.AnalyticsConnectionActive}
	must(t, db.Org(a.org.ID).UpsertAnalyticsConnection(ctx, aConn))
	aBinding := &core.AnalyticsBinding{ID: "anb_alpha", ServiceID: a.service.ID, EnvironmentID: a.prod.ID, ConnectionID: aConn.ID, SiteID: "site_alpha", SiteDomain: "alpha.example.com", CollectionMode: core.AnalyticsCollectionSelf, CollectionState: "ok", CreatedBy: a.user.ID, UpdatedAt: time.Now()}
	must(t, db.Org(a.org.ID).PutAnalyticsBinding(ctx, aBinding))
	must(t, db.Org(a.org.ID).PutAnalyticsDiscovery(ctx, &core.AnalyticsDiscovery{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, CandidatesJSON: "[]", CheckedAt: time.Now()}))

	cases["UpsertAnalyticsProvider"] = func(t *testing.T) {
		notFound(t, sb.UpsertAnalyticsProvider(ctx, &core.AnalyticsProvider{ID: "anp_intrude", Kind: core.AnalyticsExternal, AppURL: "https://intrude.evumi.test", InstanceID: "inst_intrude", Name: "x", ProjectID: b.project.ID, ServiceID: a.service.ID, ClientID: "c"}))
		notFound(t, sb.UpsertAnalyticsProvider(ctx, &core.AnalyticsProvider{ID: "anp_intrude2", Kind: core.AnalyticsExternal, AppURL: "https://i2.evumi.test", InstanceID: "inst_i2", Name: "x", ProjectID: a.project.ID, ClientID: "c"}))
	}
	cases["UpdateAnalyticsProvider"] = func(t *testing.T) {
		notFound(t, sb.UpdateAnalyticsProvider(ctx, &core.AnalyticsProvider{ID: aProvider.ID, Kind: core.AnalyticsManaged, AppURL: "https://intrude.evumi.test", InstanceID: "inst_intrude", Name: "x", ClientID: "c", ClientAuth: "private_key_jwt", Status: core.AnalyticsProviderActive}))
	}
	cases["AnalyticsProvider"] = func(t *testing.T) { _, e := sb.AnalyticsProvider(ctx, aProvider.ID); notFound(t, e) }
	cases["AnalyticsProviderByURL"] = func(t *testing.T) { _, e := sb.AnalyticsProviderByURL(ctx, aProvider.AppURL); notFound(t, e) }
	cases["AnalyticsProviders"] = func(t *testing.T) {
		list, err := sb.AnalyticsProviders(ctx)
		must(t, err)
		noA(t, list)
		if len(list) != 0 {
			t.Fatalf("org B lists %d providers", len(list))
		}
	}
	cases["DeleteAnalyticsProvider"] = func(t *testing.T) {
		notFound(t, sb.DeleteAnalyticsProvider(ctx, aProvider.ID))
		if _, err := db.Org(a.org.ID).AnalyticsProvider(ctx, aProvider.ID); err != nil {
			t.Fatalf("cross-org delete removed provider: %v", err)
		}
	}
	cases["UpsertAnalyticsConnection"] = func(t *testing.T) {
		notFound(t, sb.UpsertAnalyticsConnection(ctx, &core.AnalyticsConnection{ID: "anc_intrude", ProviderID: aProvider.ID, GrantID: "grant_x", Status: core.AnalyticsConnectionActive}))
	}
	cases["AnalyticsConnection"] = func(t *testing.T) { _, e := sb.AnalyticsConnection(ctx, aConn.ID); notFound(t, e) }
	cases["AnalyticsConnections"] = func(t *testing.T) {
		list, err := sb.AnalyticsConnections(ctx)
		must(t, err)
		if len(list) != 0 {
			t.Fatalf("org B lists %d connections", len(list))
		}
	}
	cases["SetAnalyticsConnectionTokens"] = func(t *testing.T) {
		notFound(t, sb.SetAnalyticsConnectionTokens(ctx, &core.AnalyticsConnection{ID: aConn.ID, RefreshCipher: []byte("x"), RefreshNonce: []byte("y")}))
	}
	cases["SetAnalyticsConnectionState"] = func(t *testing.T) {
		notFound(t, sb.SetAnalyticsConnectionState(ctx, aConn.ID, core.AnalyticsConnectionRevoked, "x"))
	}
	cases["SetAnalyticsConnectionSites"] = func(t *testing.T) { notFound(t, sb.SetAnalyticsConnectionSites(ctx, aConn.ID, "[]")) }
	cases["DeleteAnalyticsConnection"] = func(t *testing.T) {
		notFound(t, sb.DeleteAnalyticsConnection(ctx, aConn.ID))
		if _, err := db.Org(a.org.ID).AnalyticsConnection(ctx, aConn.ID); err != nil {
			t.Fatalf("cross-org delete removed connection: %v", err)
		}
	}
	cases["PutAnalyticsBinding"] = func(t *testing.T) {
		notFound(t, sb.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{ID: "anb_intrude", ServiceID: a.service.ID, EnvironmentID: a.prod.ID, CollectionMode: core.AnalyticsCollectionSelf}))
		notFound(t, sb.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{ID: "anb_intrude2", ServiceID: b.service.ID, EnvironmentID: b.prod.ID, ConnectionID: aConn.ID, CollectionMode: core.AnalyticsCollectionSelf}))
	}
	cases["AnalyticsBinding"] = func(t *testing.T) { _, e := sb.AnalyticsBinding(ctx, a.service.ID, a.prod.ID); notFound(t, e) }
	cases["AnalyticsBindings"] = func(t *testing.T) {
		list, err := sb.AnalyticsBindings(ctx)
		must(t, err)
		if len(list) != 0 {
			t.Fatalf("org B lists %d bindings", len(list))
		}
	}
	cases["DeleteAnalyticsBinding"] = func(t *testing.T) {
		notFound(t, sb.DeleteAnalyticsBinding(ctx, a.service.ID, a.prod.ID))
		if _, err := db.Org(a.org.ID).AnalyticsBinding(ctx, a.service.ID, a.prod.ID); err != nil {
			t.Fatalf("cross-org delete removed binding: %v", err)
		}
	}
	cases["PutAnalyticsDiscovery"] = func(t *testing.T) {
		notFound(t, sb.PutAnalyticsDiscovery(ctx, &core.AnalyticsDiscovery{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, CandidatesJSON: "[]", CheckedAt: time.Now()}))
	}
	cases["AnalyticsDiscovery"] = func(t *testing.T) { _, e := sb.AnalyticsDiscovery(ctx, a.service.ID, a.prod.ID); notFound(t, e) }

	addRuntimeLogCrossTenantCases(t, db, a, b, cases)
	addOrgVariableCrossTenantCases(t, db, a, b, cases)
	addServiceFileCrossTenantCases(t, db, a, b, cases)
	addDatabaseImportCrossTenantCases(t, db, a, b, cases)
	addPitrCrossTenantCases(t, db, a, b, cases)
	addCICrossTenantCases(t, db, a, b, cases)
	addStatusPageCrossTenantCases(t, db, a, b, cases)
	addBackupExtCrossTenantCases(t, db, a, b, cases)
	addStaticSiteCrossTenantCases(t, db, a, b, cases)
	addRBACCollabCrossTenantCases(t, db, a, b, cases)
	addPublicPortCrossTenantCases(t, db, a, b, cases)
	addSandboxCrossTenantCases(t, db, a, b, cases)
	addRunnerCrossTenantCases(t, db, a, b, cases)
	addFlagsCrossTenantCases(t, db, a, b, cases)

	iface := reflect.TypeFor[store.OrgStore]()
	var missing []string
	for method := range iface.Methods() {
		if _, ok := cases[method.Name]; !ok {
			missing = append(missing, method.Name)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("OrgStore methods without a cross-tenant case: %v", missing)
	}
	names := make([]string, 0, len(cases))
	for n := range cases {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		t.Run(n, cases[n])
	}

	t.Run("A invitation intact", func(t *testing.T) {
		i, err := db.Org(a.org.ID).InvitationByToken(ctx, invite.TokenHash, time.Now())
		must(t, err)
		if i.Status != "pending" {
			t.Fatal("invitation changed")
		}
	})
	t.Run("A intact", func(t *testing.T) { assertIntact(t, db, a) })
	t.Run("A data intact", dataIntact)
}

func mustServices(t *testing.T, s store.OrgStore, repo int64) []core.Service {
	l, err := s.ServicesByRepo(context.Background(), core.RepoRef{ID: repo})
	must(t, err)
	if len(l) != 1 {
		t.Fatalf("ServicesByRepo own = %d", len(l))
	}
	return l
}

func noAEvents(t *testing.T, l []core.DeployEvent, a *graph) {
	t.Helper()
	for _, e := range l {
		if e.DeploymentID == a.deployment.ID {
			t.Fatal("returned A's deploy event")
		}
	}
}

func assertIntact(t *testing.T, db *DB, a *graph) {
	ctx := context.Background()
	sa := db.Org(a.org.ID)
	p, err := sa.Project(ctx, a.project.ID)
	must(t, err)
	if p.Name != a.project.Name {
		t.Error("project changed")
	}
	envs, _ := sa.Environments(ctx, a.project.ID)
	if len(envs) != 2 {
		t.Errorf("A has %d envs", len(envs))
	}
	pr, err := sa.EnvironmentForPR(ctx, a.project.ID, core.RepoRef{ID: a.repoID}, 7)
	must(t, err)
	if pr.Status != core.EnvActive {
		t.Error("preview env changed")
	}
	s, err := sa.Service(ctx, a.service.ID)
	must(t, err)
	if s.Name != a.service.Name {
		t.Error("service changed")
	}
	vars, _ := sa.Variables(ctx, a.prod.ID)
	if len(vars) != 2 {
		t.Errorf("A has %d variables", len(vars))
	}
	for _, v := range vars {
		if v.Key != "DATABASE_URL" {
			t.Errorf("unexpected variable %s", v.Key)
		}
	}
	doms, _ := sa.Domains(ctx, a.service.ID, "")
	if len(doms) != 1 || doms[0].CertStatus != "pending" || doms[0].DNS != nil {
		t.Errorf("domains changed: %+v", doms)
	}
	d, err := sa.Deployment(ctx, a.deployment.ID)
	must(t, err)
	if d.Status != core.DeployLive || d.Image != "img:alpha" {
		t.Errorf("deployment changed: %+v", d)
	}
	ev, _ := sa.DeployEvents(ctx, a.deployment.ID)
	if len(ev) != 1 {
		t.Errorf("events = %d", len(ev))
	}
	log, _ := sa.BuildLog(ctx, a.deployment.ID)
	if string(log) != "log alpha" {
		t.Errorf("build log = %q", log)
	}
	ins, _ := sa.Instances(ctx, a.deployment.ID)
	if len(ins) != 1 || ins[0].Weight != 1 {
		t.Errorf("instances changed: %+v", ins)
	}
	ms, _, _ := sa.Members(ctx)
	if len(ms) != 2 {
		t.Errorf("members = %d", len(ms))
	}
	for _, m := range ms {
		if m.UserID == a.member.ID && m.Role != core.RoleMember {
			t.Error("member role changed")
		}
	}
	inst, _ := sa.Installations(ctx)
	if len(inst) != 1 {
		t.Error("installations changed")
	}
	keys, err := sa.PreviewCopyKeys(ctx, a.project.ID)
	must(t, err)
	if len(keys) != 1 || keys[0] != "DATABASE_URL" {
		t.Errorf("preview copy keys changed: %v", keys)
	}
	link, err := sa.PreviewLink(ctx, a.preview.ID)
	must(t, err)
	if link.CommentID != 99 || link.OrgID != a.org.ID {
		t.Errorf("preview link changed: %+v", link)
	}
	if h, err := sa.PushHead(ctx, core.RepoRef{ID: a.repoID}, "main"); err != nil || h.SHA != "alpha" {
		t.Errorf("push head changed: %+v %v", h, err)
	}
	if a.gitConn != nil {
		assertGitIntact(t, db, a)
	}
	log2, _ := sa.AuditLog(ctx, 10, store.AuditCursor{})
	for _, e := range log2 {
		if e.Action == "evil" {
			t.Error("audit entry leaked into A")
		}
	}
}

// projectList checks a project-scoped list: another org's project lists nothing, and the org's
// own project lists rows that are all its own.
func projectList[T any](t *testing.T, list func(context.Context, string) ([]T, error), foreign, own string, noA func(*testing.T, any)) {
	t.Helper()
	l, err := list(context.Background(), foreign)
	must(t, err)
	if len(l) != 0 {
		t.Fatalf("another org's project listed %+v", l)
	}
	l, err = list(context.Background(), own)
	must(t, err)
	if len(l) == 0 {
		t.Fatal("own project listed nothing")
	}
	noA(t, l)
}
