package api

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/analytics"
	"github.com/evumi/berth/internal/panel/oauth"
)

func registerStaticProvider(t *testing.T, h *harness, w *world, status string) {
	t.Helper()
	must(t, h.db.Org(w.orgA).UpsertAnalyticsProvider(t.Context(), &core.AnalyticsProvider{
		ID: "anp_static", Kind: core.AnalyticsExternal, AppURL: "https://evumi.test", InstanceID: "ins_static", Name: "Evumi", ClientID: "client", Status: status,
	}))
}

func waitForStaticAnalytics(t *testing.T, h *harness) {
	t.Helper()
	q := &h.s.staticAnalytics
	eventually(t, "static analytics work", func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return len(q.pending) == 0
	})
}

func TestStaticAutoEvumiPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		ttl          time.Duration
		auto         *bool
		want         bool
	}{
		{"no provider", "", 0, nil, false},
		{"provider down", core.AnalyticsProviderUnreachable, 0, new(true), false},
		{"default", core.AnalyticsProviderActive, 0, nil, true},
		{"one day", core.AnalyticsProviderActive, 24 * time.Hour, nil, false},
		{"long lived", core.AnalyticsProviderActive, 48 * time.Hour, nil, true},
		{"opt in", core.AnalyticsProviderActive, time.Hour, new(true), true},
		{"opt out", core.AnalyticsProviderActive, 0, new(false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			w := setupWorld(t, h)
			ctx := t.Context()
			os := h.db.Org(w.orgA)
			h.s.d.Analytics = analytics.New(analytics.Config{Store: h.db})
			if tc.status != "" {
				registerStaticProvider(t, h, w, tc.status)
			}
			cfg := core.DefaultStaticConfig()
			cfg.AutoEvumi = tc.auto
			if tc.ttl > 0 {
				at := h.s.now().Add(tc.ttl)
				cfg.ExpiresAt = &at
			}
			var site core.Service
			base := "/orgs/" + w.orgA
			w.owner.must(201, "POST", base+"/projects/"+w.project+"/services", map[string]any{
				"kind": "static", "name": "Studio", "source": map[string]string{"type": "static"}, "static": cfg,
			}, &site)
			waitForStaticAnalytics(t, h)
			b, err := os.AnalyticsBinding(ctx, site.ID, w.prod)
			if tc.want {
				must(t, err)
				if b.ConnectionID != "" || b.CollectionMode != core.AnalyticsCollectionOff {
					t.Fatalf("unauthorized collection: %+v", b)
				}
			} else if !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("unexpected tracking %+v: %v", b, err)
			}
			caps, err := os.ProjectCapabilities(ctx, w.project)
			must(t, err)
			if slices.Contains(caps, core.CapabilityAnalytics) != tc.want {
				t.Fatal(caps)
			}
			var gallery artifactGallery
			w.owner.must(200, "GET", base+"/artifacts", nil, &gallery)
			if gallery.EvumiAvailable != (tc.status == core.AnalyticsProviderActive) || len(gallery.Items) != 1 || gallery.Items[0].Evumi.Tracked != tc.want {
				t.Fatalf("inconsistent gallery state: %+v", gallery)
			}
		})
	}
}

func TestStaticEvumiPublishForkOptOutAndDelete(t *testing.T) {
	h, w, site := staticFixture(t)
	ctx := t.Context()
	os := h.db.Org(w.orgA)
	h.s.d.Analytics = analytics.New(analytics.Config{Store: h.db})
	registerStaticProvider(t, h, w, core.AnalyticsProviderActive)
	base := "/orgs/" + w.orgA + "/services/"
	path := base + site.ID
	var d staticPublishResponse
	w.owner.must(201, "POST", path+"/static-upload?filename=index.html&ttl_seconds=60&auto_evumi=true", []byte("test"), &d)
	waitForStaticAnalytics(t, h)
	if _, err := os.AnalyticsBinding(ctx, site.ID, w.prod); err != nil {
		t.Fatal(err)
	}
	must(t, os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeployLive, "", time.Now()))
	var fork staticPublishResponse
	w.owner.must(201, "POST", path+"/static-fork", map[string]any{"name": "copy"}, &fork)
	waitForStaticAnalytics(t, h)
	if _, err := os.AnalyticsBinding(ctx, fork.ServiceID, w.prod); err != nil {
		t.Fatal(err)
	}
	var updated core.Service
	w.owner.must(200, "PATCH", path, map[string]any{"static": map[string]any{"auto_evumi": false}}, &updated)
	if updated.Static.AutoEvumi == nil || *updated.Static.AutoEvumi {
		t.Fatal("opt-out lost")
	}
	waitForStaticAnalytics(t, h)
	if _, err := os.AnalyticsBinding(ctx, site.ID, w.prod); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("opt-out retained binding", err)
	}
	w.owner.must(204, "DELETE", base+fork.ServiceID, nil, nil)
	if _, err := os.AnalyticsBinding(ctx, fork.ServiceID, w.prod); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("deleted site still tracked", err)
	}
}

type blockedStaticAnalytics struct {
	*fakeAnalytics
	started chan struct{}
	release chan struct{}
}

func (b *blockedStaticAnalytics) Track(ctx context.Context, org, user, svc, env string) error {
	close(b.started)
	select {
	case <-b.release:
		return analytics.ErrProviderUnavailable
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestStaticEvumiFailureCannotBlockCreateOrUpload(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	registerStaticProvider(t, h, w, core.AnalyticsProviderActive)
	blocked := &blockedStaticAnalytics{&fakeAnalytics{}, make(chan struct{}), make(chan struct{})}
	h.s.d.Analytics = blocked
	// The HTTP requests must finish while the analytics call is still blocked.
	site := newStaticSite(t, h, w)
	select {
	case <-blocked.started:
	case <-time.After(3 * time.Second):
		t.Fatal("tracking did not start")
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/services/"+site.ID+"/static-upload?filename=index.html", []byte("hello"), nil)
	close(blocked.release)
	waitForStaticAnalytics(t, h)
	if _, err := h.db.Org(w.orgA).AnalyticsBinding(t.Context(), site.ID, w.prod); !errors.Is(err, core.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestStaticEvumiUsesOwnGrantAfterConsent(t *testing.T) {
	h, w, site := staticFixture(t)
	ctx := t.Context()
	os := h.db.Org(w.orgA)
	registerStaticProvider(t, h, w, core.AnalyticsProviderActive)
	fake := &fakeAnalytics{}
	h.s.d.Analytics = fake
	must(t, os.UpsertAnalyticsConnection(ctx, &core.AnalyticsConnection{ID: "anc_static", ProviderID: "anp_static", GrantID: "grant_static", TeamID: "team", Status: core.AnalyticsConnectionActive}))
	b := &core.AnalyticsBinding{ID: "anb_static", ServiceID: site.ID, EnvironmentID: w.prod, CollectionMode: core.AnalyticsCollectionOff}
	must(t, os.PutAnalyticsBinding(ctx, b))
	j := &staticAnalyticsJob{org: w.orgA, service: site.ID, afterConnect: true}
	must(t, h.s.reconcileStaticAnalytics(ctx, j))
	if fake.collection.Enabled {
		t.Fatal("borrowed a connection")
	}
	b.ConnectionID = "anc_static"
	must(t, os.PutAnalyticsBinding(ctx, b))
	// Resume and TTL changes must respect the retained, disabled connection.
	j.afterConnect = false
	must(t, h.s.reconcileStaticAnalytics(ctx, j))
	if fake.collection.Enabled {
		t.Fatal("ordinary reconciliation overrode a manual opt-out")
	}
	j.afterConnect = true
	must(t, h.s.reconcileStaticAnalytics(ctx, j))
	if !fake.collection.Enabled || fake.collection.ServiceID != site.ID || fake.collection.EnvironmentID != w.prod || fake.collection.DataDomain == "" {
		t.Fatalf("missing collection request: %+v", fake.collection)
	}
}

func TestStaticResumeEvumiRequiresCapabilityScope(t *testing.T) {
	h, op := oauthHarness(t)
	w := setupWorld(t, h)
	site := newStaticSite(t, h, w)
	ctx := t.Context()
	os := h.db.Org(w.orgA)
	registerStaticProvider(t, h, w, core.AnalyticsProviderActive)
	h.s.d.Analytics = analytics.New(analytics.Config{Store: h.db})
	h.s.d.Pauser = &fakePauser{st: h.db}
	for _, tc := range []struct {
		scopes []string
		want   bool
	}{
		{[]string{oauth.ScopeDeploy}, false},
		{[]string{oauth.ScopeDeploy, oauth.ScopeServicesWrite}, false},
		{[]string{oauth.ScopeDeploy, oauth.ScopeServicesWrite, oauth.ScopeCapabilitiesWrite}, true},
	} {
		token := cliLogin(t, h, op, w.owner, []string{w.orgA}, tc.scopes...)
		must(t, os.SetServicePaused(ctx, site.ID, time.Now()))
		token.must(200, "POST", "/orgs/"+w.orgA+"/services/"+site.ID+"/resume", nil, nil)
		waitForStaticAnalytics(t, h)
		caps, err := os.ProjectCapabilities(ctx, w.project)
		must(t, err)
		if slices.Contains(caps, core.CapabilityAnalytics) != tc.want {
			t.Fatalf("scopes %v: unexpected capabilities %v", tc.scopes, caps)
		}
		b, err := os.AnalyticsBinding(ctx, site.ID, w.prod)
		if tc.want && (err != nil || b == nil) || !tc.want && !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("scopes %v: unexpected binding %+v, %v", tc.scopes, b, err)
		}
	}
}
