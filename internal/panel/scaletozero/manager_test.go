package scaletozero

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/routing"
)

type fakeHB struct {
	reqs map[string]int64
}

func (f *fakeHB) ConnectedNodes() []string { return []string{"node_1"} }
func (f *fakeHB) LastHeartbeat(string) (*agentpb.Heartbeat, bool) {
	return &agentpb.Heartbeat{RouterRequests: f.reqs}, true
}

type fakeCtrl struct {
	sleeps atomic.Int32
	wakes  atomic.Int32
	st     *memstore.Store
	now    func() time.Time
	// gate, when set, holds every wake until it is closed: the service stays asleep for as
	// long as a test needs it to, as a real start does for seconds.
	gate chan struct{}
}

func (f *fakeCtrl) SleepService(ctx context.Context, orgID, serviceID string) (*core.Service, *deploy.PauseReport, error) {
	f.sleeps.Add(1)
	_ = f.st.Org(orgID).SetServiceSleeping(ctx, serviceID, f.now())
	svc, err := f.st.Org(orgID).Service(ctx, serviceID)
	return svc, &deploy.PauseReport{ContainersStopped: 1}, err
}

func (f *fakeCtrl) WakeService(ctx context.Context, orgID, serviceID, _ string) (*core.Service, *core.Deployment, error) {
	f.wakes.Add(1)
	if f.gate != nil {
		<-f.gate
	}
	_ = f.st.Org(orgID).SetServiceSleeping(ctx, serviceID, time.Time{})
	svc, err := f.st.Org(orgID).Service(ctx, serviceID)
	return svc, &core.Deployment{ID: "dep_wake"}, err
}

func TestScaleToZeroSweepAndAutoWake(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	org := &core.Org{ID: "org_s2z", Name: "S2Z", Slug: "s2zorg", CreatedAt: now}
	_ = st.System().CreateOrg(ctx, org, "usr_1", &core.OrgKey{OrgID: org.ID})
	proj := &core.Project{ID: "prj_1", OrgID: org.ID, Slug: "app", Name: "App", CreatedAt: now}
	prod, err := st.Org(org.ID).CreateProject(ctx, proj)
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{
		ID:          "svc_web",
		OrgID:       org.ID,
		ProjectID:   proj.ID,
		Slug:        "web",
		Name:        "Web App",
		Kind:        core.ServiceHTTP,
		Port:        8080,
		Public:      true,
		Replicas:    1,
		ScaleToZero: &core.ScaleToZero{Enabled: true, IdleMinutes: 15, WakeTimeoutSecs: 30},
		CreatedAt:   now,
	}
	if err := st.Org(org.ID).CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	dep := &core.Deployment{
		ID:            "dep_live",
		OrgID:         org.ID,
		ProjectID:     proj.ID,
		ServiceID:     svc.ID,
		EnvironmentID: prod.ID,
		Status:        core.DeployLive,
		Image:         "berth/svc_web:dep_live",
		CreatedAt:     now,
	}
	if err := st.Org(org.ID).CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	_ = st.Org(org.ID).UpdateDeploymentStatus(ctx, dep.ID, core.DeployQueued, core.DeployLive, "", now)
	dm := &core.Domain{ID: "dom_1", OrgID: org.ID, ServiceID: svc.ID, EnvironmentID: prod.ID, Hostname: "web.example.com", CreatedAt: now}
	if err := st.Org(org.ID).CreateDomain(ctx, dm); err != nil {
		t.Fatal(err)
	}

	hb := &fakeHB{reqs: map[string]int64{routing.DomainRouterPrefix + dm.ID + "@file": 10}}
	// The wake the first request starts runs in the background. Finished at once, it could
	// have the service awake before the second request, which then went to the app (200)
	// instead of getting the waking answer: about one run in thirteen.
	ctrl := &fakeCtrl{st: st, now: func() time.Time { return now }, gate: make(chan struct{})}
	mgr := New(Config{
		Store:      st,
		Heartbeats: hb,
		Controller: ctrl,
		Now:        func() time.Time { return now },
	})

	// Baseline sweep (counter initialized; not idle yet).
	mgr.Sweep(ctx)
	if ctrl.sleeps.Load() != 0 {
		t.Fatal("slept prematurely")
	}

	// Traffic arrives at +10m on the GET/HEAD -read router -> updates LastActiveAt, resets idle timer.
	now = now.Add(10 * time.Minute)
	hb.reqs[routing.DomainRouterPrefix+dm.ID+"-read@file"] = 5
	mgr.Sweep(ctx)
	if ctrl.sleeps.Load() != 0 {
		t.Fatal("slept despite recent traffic on -read router")
	}

	// 16m later with zero traffic -> puts service to sleep!
	now = now.Add(16 * time.Minute)
	mgr.Sweep(ctx)
	if ctrl.sleeps.Load() != 1 {
		t.Fatalf("expected 1 sleep call, got %d", ctrl.sleeps.Load())
	}

	// WakeHandler serves HTML wake page and coalesces concurrent wakes.
	nextCalled := false
	h := mgr.WakeHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(200)
	}))
	req := httptest.NewRequest(http.MethodGet, "https://web.example.com/dashboard", nil)
	req.Host = "web.example.com"
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if nextCalled || rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "Web App") {
		t.Fatalf("unexpected HTML wake response: code=%d next=%v body=%s", rec.Code, nextCalled, rec.Body.String())
	}

	// API client with X-Berth-No-Wait gets fast JSON 503 with Retry-After and coalesced wake (still 1 wake call!).
	apiReq := httptest.NewRequest(http.MethodPost, "https://web.example.com/api/ping", nil)
	apiReq.Host = "web.example.com"
	apiReq.Header.Set("X-Berth-No-Wait", "1")
	apiRec := httptest.NewRecorder()
	h.ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusServiceUnavailable || apiRec.Header().Get("Retry-After") != "2" || !strings.Contains(apiRec.Body.String(), `"waking"`) {
		t.Fatalf("unexpected API wake response: code=%d body=%s", apiRec.Code, apiRec.Body.String())
	}

	// Let the wake finish, and wait briefly for its goroutine.
	close(ctrl.gate)
	deadline := time.Now().Add(time.Second)
	for ctrl.wakes.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if ctrl.wakes.Load() != 1 {
		t.Fatalf("expected exactly 1 coalesced wake call, got %d", ctrl.wakes.Load())
	}

	// Unrelated host passes through to next.
	otherReq := httptest.NewRequest(http.MethodGet, "https://panel.example.com/", nil)
	otherReq.Host = "panel.example.com"
	otherRec := httptest.NewRecorder()
	h.ServeHTTP(otherRec, otherReq)
	if !nextCalled || otherRec.Code != 200 {
		t.Fatalf("unrelated host did not pass through: code=%d next=%v", otherRec.Code, nextCalled)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWakeHandlerSyncHoldAndProxy(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	org := &core.Org{ID: "org_sync", Name: "Sync", Slug: "syncorg", CreatedAt: now}
	_ = st.System().CreateOrg(ctx, org, "usr_1", &core.OrgKey{OrgID: org.ID})
	proj := &core.Project{ID: "prj_sync", OrgID: org.ID, Slug: "app", Name: "App", CreatedAt: now}
	prod, err := st.Org(org.ID).CreateProject(ctx, proj)
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{
		ID:          "svc_hook",
		OrgID:       org.ID,
		ProjectID:   proj.ID,
		Slug:        "hook",
		Name:        "Webhook Service",
		Kind:        core.ServiceHTTP,
		Port:        8080,
		Public:      true,
		Replicas:    1,
		ScaleToZero: &core.ScaleToZero{Enabled: true, IdleMinutes: 15, WakeTimeoutSecs: 30},
		CreatedAt:   now,
	}
	if err := st.Org(org.ID).CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	_ = st.Org(org.ID).SetServiceSleeping(ctx, svc.ID, now)
	dm := &core.Domain{ID: "dom_hook", OrgID: org.ID, ServiceID: svc.ID, EnvironmentID: prod.ID, Hostname: "hook.example.com", CreatedAt: now}
	if err := st.Org(org.ID).CreateDomain(ctx, dm); err != nil {
		t.Fatal(err)
	}
	if err := st.System().UpsertNode(ctx, &core.Node{
		ID:        "node_1",
		Name:      "worker-1",
		Status:    core.NodeOnline,
		BackendIP: "10.0.0.2",
	}); err != nil {
		t.Fatal(err)
	}

	var proxiedHost, proxiedPath, proxiedBody, spoofHeader, xfProto, gotCookie string
	ctrl := &fakeCtrl{st: st, now: func() time.Time { return now }}
	mgr := New(Config{
		Store:            st,
		Controller:       ctrl,
		WakePollInterval: 15 * time.Millisecond,
		WakeHoldTimeout:  2 * time.Second,
		Now:              func() time.Time { return now },
		ProxyTransport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			proxiedHost = r.Host
			proxiedPath = r.URL.Path
			spoofHeader = r.Header.Get("X-Berth-User")
			xfProto = r.Header.Get("X-Forwarded-Proto")
			gotCookie = r.Header.Get("Cookie")
			b, _ := io.ReadAll(r.Body)
			proxiedBody = string(b)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}, "X-Berth-Fake": {"bad"}},
				Body:       io.NopCloser(strings.NewReader(`{"received":true}`)),
			}, nil
		}),
	})

	// Simulate an untrusted loopback/mismatched backend first (must be rejected), then a valid node_1 backend.
	go func() {
		time.Sleep(20 * time.Millisecond)
		_ = st.Org(org.ID).CreateInstance(ctx, &core.Instance{
			ID:            "ins_ssrf",
			OrgID:         org.ID,
			ServiceID:     svc.ID,
			EnvironmentID: prod.ID,
			DeploymentID:  "dep_wake",
			NodeID:        "node_1",
			State:         core.InstanceHealthy,
			Weight:        100,
			BackendAddr:   "[::ffff:169.254.169.254]:80",
		})
		time.Sleep(25 * time.Millisecond)
		_ = st.Org(org.ID).CreateInstance(ctx, &core.Instance{
			ID:            "ins_woken",
			OrgID:         org.ID,
			ServiceID:     svc.ID,
			EnvironmentID: prod.ID,
			DeploymentID:  "dep_wake",
			NodeID:        "node_1",
			State:         core.InstanceHealthy,
			Weight:        100,
			BackendAddr:   "10.0.0.2:18080",
		})
	}()

	h := mgr.WakeHandler(http.NotFoundHandler())
	req := httptest.NewRequest(http.MethodPost, "https://hook.example.com/webhooks/stripe", strings.NewReader(`{"evt":"paid"}`))
	req.Host = "hook.example.com"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Cookie", "__Host-berth_pow=secret; session=abc")
	req.Header.Set("X-Berth-User", "spoofed@evil.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || rec.Header().Get("X-Berth-Woke") != "1" || !strings.Contains(rec.Body.String(), `"received":true`) {
		t.Fatalf("sync wake proxy failed: code=%d woke=%q body=%s", rec.Code, rec.Header().Get("X-Berth-Woke"), rec.Body.String())
	}
	if proxiedHost != "hook.example.com" || proxiedPath != "/webhooks/stripe" || proxiedBody != `{"evt":"paid"}` {
		t.Fatalf("unexpected proxied request: host=%q path=%q body=%q", proxiedHost, proxiedPath, proxiedBody)
	}
	if spoofHeader != "" {
		t.Fatalf("expected X-Berth-* stripped before proxy, got %q", spoofHeader)
	}
	if xfProto != "https" {
		t.Fatalf("expected X-Forwarded-Proto=https preserved, got %q", xfProto)
	}
	if gotCookie != "session=abc" {
		t.Fatalf("expected Berth cookies stripped before proxy, got %q", gotCookie)
	}
	if rec.Header().Get("X-Berth-Fake") != "" {
		t.Fatalf("expected backend X-Berth-* response header stripped, got %q", rec.Header().Get("X-Berth-Fake"))
	}

	// Error-page subrequests (/_berth/error/...) must pass straight through to next even on a sleeping host.
	_ = st.Org(org.ID).SetServiceSleeping(ctx, svc.ID, now)
	mgr.InvalidateHosts()
	errCalled := false
	errH := mgr.WakeHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		errCalled = true
		w.WriteHeader(http.StatusBadGateway)
	}))
	errReq := httptest.NewRequest(http.MethodGet, "https://hook.example.com/_berth/error/waf-unavailable", nil)
	errReq.Host = "hook.example.com"
	errRec := httptest.NewRecorder()
	errH.ServeHTTP(errRec, errReq)
	if !errCalled || errRec.Code != http.StatusBadGateway {
		t.Fatalf("expected /_berth/error/ passthrough, got called=%v code=%d", errCalled, errRec.Code)
	}

	// Timeout fallback returns 503 Retry-After: 2 cleanly when no instance comes up.
	mgrTimeout := New(Config{
		Store:            st,
		Controller:       ctrl,
		WakePollInterval: 10 * time.Millisecond,
		WakeHoldTimeout:  35 * time.Millisecond,
		Now:              func() time.Time { return now },
	})
	_ = st.Org(org.ID).UpdateInstanceRouting(ctx, "ins_woken", "", core.InstanceStopped, 0)
	_ = st.Org(org.ID).SetServiceSleeping(ctx, svc.ID, now)
	tReq := httptest.NewRequest(http.MethodPost, "https://hook.example.com/webhooks/timeout", nil)
	tReq.Host = "hook.example.com"
	tRec := httptest.NewRecorder()
	mgrTimeout.WakeHandler(http.NotFoundHandler()).ServeHTTP(tRec, tReq)
	if tRec.Code != http.StatusServiceUnavailable || tRec.Header().Get("Retry-After") != "2" {
		t.Fatalf("expected 503 timeout fallback, got %d hdr=%v", tRec.Code, tRec.Header())
	}

	// Live awake service must NOT be intercepted by WakeHandler (falls through to next).
	_ = st.Org(org.ID).SetServiceSleeping(ctx, svc.ID, time.Time{})
	mgr.InvalidateHosts()
	livePass := false
	liveH := mgr.WakeHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		livePass = true
		w.WriteHeader(http.StatusTeapot)
	}))
	liveReq := httptest.NewRequest(http.MethodPost, "https://hook.example.com/live", nil)
	liveReq.Host = "hook.example.com"
	liveRec := httptest.NewRecorder()
	liveH.ServeHTTP(liveRec, liveReq)
	if !livePass || liveRec.Code != http.StatusTeapot {
		t.Fatalf("awake service should not be intercepted: livePass=%v code=%d", livePass, liveRec.Code)
	}
}

// Checking by visitor grades nobody on a sleeping host, so callers are still held until it is up.
func TestBrowserCheckAndHeldCallers(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_1", Name: "Org", Slug: "org", CreatedAt: now}, "usr_1", &core.OrgKey{OrgID: "org_1"}); err != nil {
		t.Fatal(err)
	}
	os := st.Org("org_1")
	prod, err := os.CreateProject(ctx, &core.Project{ID: "prj_1", OrgID: "org_1", Slug: "app", Name: "App", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CreateService(ctx, &core.Service{ID: "svc_1", OrgID: "org_1", ProjectID: "prj_1", Slug: "hook", Name: "Hook", Kind: core.ServiceHTTP,
		Port: 8080, Public: true, Replicas: 1, ScaleToZero: &core.ScaleToZero{Enabled: true, IdleMinutes: 15}, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := os.SetServiceSleeping(ctx, "svc_1", now); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateDomain(ctx, &core.Domain{ID: "dom_1", OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: prod.ID, Hostname: "hook.example.com", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	m := New(Config{Store: st, Controller: &fakeCtrl{st: st, now: func() time.Time { return now }}, Now: func() time.Time { return now }})
	for _, tc := range []struct {
		name  string
		check *core.WAFAttackMode
		edge  bool
	}{
		{"off", nil, false},
		{"observe", &core.WAFAttackMode{Adaptive: core.AttackModeAdaptiveObserve}, false},
		{"by visitor", &core.WAFAttackMode{Adaptive: core.AttackModeAdaptiveOn}, false},
		{"spikes", &core.WAFAttackMode{Adaptive: core.AttackModeAdaptiveOn, AutoTriggerRPS: 500}, true},
		{"always", &core.WAFAttackMode{Enabled: true}, true},
	} {
		if _, err := os.UpdateWAFSettings(ctx, "prj_1", func(s *core.WAFSettings) error { s.Production.AttackMode = tc.check; return nil }); err != nil {
			t.Fatal(err)
		}
		hosts, err := m.buildHostTable(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if e, ok := hosts["hook.example.com"]; !ok || e.hasEdgeSecurity != tc.edge {
			t.Errorf("%s: %+v (found %t), want edge security %t", tc.name, e, ok, tc.edge)
		}
	}
}
