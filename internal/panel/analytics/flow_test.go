package analytics

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

var testNow = time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)

type fakeBox struct{}

func (fakeBox) SealOrgSecret(_ context.Context, _, _, _ string, v []byte) ([]byte, []byte, error) {
	return append([]byte("ct:"), v...), []byte("n"), nil
}

func (fakeBox) OpenOrgSecret(_ context.Context, _, _, _ string, ct, _ []byte) ([]byte, error) {
	v, ok := strings.CutPrefix(string(ct), "ct:")
	if !ok {
		return nil, errors.New("bad ciphertext")
	}
	return []byte(v), nil
}

type fakePanel struct{}

func (fakePanel) Public() string { return "https://panel.example" }

type fakeOrg struct {
	store.OrgStore
	// State discovers sites in the background, so the fake is used from two goroutines.
	mu          sync.Mutex
	env         *core.Environment
	envs        map[string]*core.Environment
	services    map[string]*core.Service
	projectCaps map[string][]string
	caps        []string
	providers   map[string]*core.AnalyticsProvider
	conns       map[string]*core.AnalyticsConnection
	bindings    map[string]*core.AnalyticsBinding
	discoveries map[string]*core.AnalyticsDiscovery
	audits      []core.AuditEntry
}

func (o *fakeOrg) AnalyticsBindings(context.Context) ([]core.AnalyticsBinding, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := []core.AnalyticsBinding{}
	for _, b := range o.bindings {
		out = append(out, *b)
	}
	return out, nil
}

func (o *fakeOrg) Service(_ context.Context, id string) (*core.Service, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	svc, ok := o.services[id]
	if !ok {
		return nil, core.ErrNotFound
	}
	cp := *svc
	return &cp, nil
}

func (o *fakeOrg) Services(_ context.Context, projectID string) ([]core.Service, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := []core.Service{}
	for _, svc := range o.services {
		if svc.ProjectID == projectID {
			out = append(out, *svc)
		}
	}
	return out, nil
}

func (o *fakeOrg) ProjectCapabilities(_ context.Context, projectID string) ([]string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if caps, ok := o.projectCaps[projectID]; ok {
		return caps, nil
	}
	return o.caps, nil
}

func (o *fakeOrg) Environment(_ context.Context, id string) (*core.Environment, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if env, ok := o.envs[id]; ok {
		return env, nil
	}
	if o.env == nil || o.env.ID != id {
		return nil, core.ErrNotFound
	}
	return o.env, nil
}

func (o *fakeOrg) Environments(_ context.Context, projectID string) ([]core.Environment, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []core.Environment
	seen := map[string]bool{}
	for _, env := range o.envs {
		if env.ProjectID == projectID {
			out, seen[env.ID] = append(out, *env), true
		}
	}
	if o.env != nil && o.env.ProjectID == projectID && !seen[o.env.ID] {
		out = append(out, *o.env)
	}
	return out, nil
}

func (o *fakeOrg) AnalyticsProvider(_ context.Context, id string) (*core.AnalyticsProvider, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if p, ok := o.providers[id]; ok {
		return p, nil
	}
	return nil, core.ErrNotFound
}

func (o *fakeOrg) AnalyticsConnection(_ context.Context, id string) (*core.AnalyticsConnection, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if c, ok := o.conns[id]; ok {
		return c, nil
	}
	return nil, core.ErrNotFound
}

func (o *fakeOrg) AnalyticsConnections(context.Context) ([]core.AnalyticsConnection, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []core.AnalyticsConnection
	for _, c := range o.conns {
		out = append(out, *c)
	}
	return out, nil
}

func (o *fakeOrg) UpsertAnalyticsConnection(_ context.Context, c *core.AnalyticsConnection) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	cp := *c
	o.conns[c.ID] = &cp
	return nil
}

func (o *fakeOrg) AnalyticsBinding(_ context.Context, serviceID, envID string) (*core.AnalyticsBinding, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if b, ok := o.bindings[serviceID+"|"+envID]; ok {
		return b, nil
	}
	return nil, core.ErrNotFound
}

func (o *fakeOrg) PutAnalyticsBinding(_ context.Context, b *core.AnalyticsBinding) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	cp := *b
	o.bindings[b.ServiceID+"|"+b.EnvironmentID] = &cp
	return nil
}

func (o *fakeOrg) Audit(_ context.Context, e *core.AuditEntry) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.audits = append(o.audits, *e)
	return nil
}

func (o *fakeOrg) AnalyticsProviderByURL(_ context.Context, appURL string) (*core.AnalyticsProvider, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, p := range o.providers {
		if p.AppURL == appURL {
			return p, nil
		}
	}
	return nil, core.ErrNotFound
}

func (o *fakeOrg) UpsertAnalyticsProvider(_ context.Context, p *core.AnalyticsProvider) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	cp := *p
	o.providers[p.ID] = &cp
	return nil
}

func (o *fakeOrg) AnalyticsProviders(context.Context) ([]core.AnalyticsProvider, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []core.AnalyticsProvider
	for _, p := range o.providers {
		out = append(out, *p)
	}
	return out, nil
}

func (o *fakeOrg) DeleteAnalyticsConnection(_ context.Context, id string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.conns[id]; !ok {
		return core.ErrNotFound
	}
	delete(o.conns, id)
	for k, b := range o.bindings {
		if b.ConnectionID == id {
			b.ConnectionID, b.SiteID = "", ""
			b.CollectionMode, b.CollectionState = core.AnalyticsCollectionOff, "idle"
			o.bindings[k] = b
		}
	}
	return nil
}

func (o *fakeOrg) DeleteAnalyticsProvider(_ context.Context, id string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.providers[id]; !ok {
		return core.ErrNotFound
	}
	for cid, c := range o.conns {
		if c.ProviderID != id {
			continue
		}
		for k, b := range o.bindings {
			if b.ConnectionID == cid {
				delete(o.bindings, k)
			}
		}
		delete(o.conns, cid)
	}
	delete(o.providers, id)
	return nil
}

func (o *fakeOrg) AnalyticsDiscovery(_ context.Context, serviceID, envID string) (*core.AnalyticsDiscovery, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if d, ok := o.discoveries[serviceID+"|"+envID]; ok {
		cp := *d
		return &cp, nil
	}
	return nil, core.ErrNotFound
}

func (o *fakeOrg) PutAnalyticsDiscovery(_ context.Context, d *core.AnalyticsDiscovery) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	cp := *d
	o.discoveries[d.ServiceID+"|"+d.EnvironmentID] = &cp
	return nil
}

func (o *fakeOrg) SetAnalyticsConnectionSites(_ context.Context, id, siteCacheJSON string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	c, ok := o.conns[id]
	if !ok {
		return core.ErrNotFound
	}
	c.SiteCacheJSON = siteCacheJSON
	return nil
}

func (o *fakeOrg) SetAnalyticsConnectionState(_ context.Context, id, status, problem string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	c, ok := o.conns[id]
	if !ok {
		return core.ErrNotFound
	}
	c.Status, c.ProblemCode = status, problem
	return nil
}

func (o *fakeOrg) DeleteAnalyticsBinding(_ context.Context, serviceID, envID string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	k := serviceID + "|" + envID
	if _, ok := o.bindings[k]; !ok {
		return core.ErrNotFound
	}
	delete(o.bindings, k)
	return nil
}

type fakeSystem struct {
	store.SystemStore
	txs map[string]*core.AnalyticsAuthTx
}

func (s *fakeSystem) CreateAnalyticsAuthTx(_ context.Context, tx *core.AnalyticsAuthTx) error {
	cp := *tx
	s.txs[string(tx.StateHash)] = &cp
	return nil
}

func (s *fakeSystem) ConsumeAnalyticsAuthTx(_ context.Context, h []byte, now time.Time) (*core.AnalyticsAuthTx, error) {
	tx, ok := s.txs[string(h)]
	if !ok || !tx.ConsumedAt.IsZero() || !now.Before(tx.ExpiresAt) {
		return nil, core.ErrNotFound
	}
	tx.ConsumedAt = now
	return tx, nil
}

func (s *fakeSystem) Membership(_ context.Context, orgID, userID string) (*core.Membership, error) {
	if userID != "usr_1" {
		return nil, core.ErrNotFound
	}
	return &core.Membership{OrgID: orgID, UserID: userID, Role: core.RoleOwner}, nil
}

type fakeStore struct {
	org *fakeOrg
	sys *fakeSystem
}

func (f fakeStore) Org(string) store.OrgStore { return f.org }
func (f fakeStore) System() store.SystemStore { return f.sys }

type fakeEvumi struct {
	t             *testing.T
	srv           *httptest.Server
	challenge     string
	sites         []grantSite
	reportBodies  []string
	reportAuthHdr string

	// Visitors Evumi reports for the 7-day and the 366-day data status windows.
	visitorsWeek  float64
	visitorsYear  float64
	overviewFails bool

	// Discovery and registration knobs.
	appURL        string
	versions      []string
	dynamic       bool
	authMethods   []string
	registrations []map[string]any
	// metaOverride replaces fields of the discovery document ("issuer", "sdk_base") and the
	// authorization server metadata (its field names).
	metaOverride map[string]string
	revoked      []string
	revokeFails  bool

	// Site creation knobs: transient failures left, a forced 403, and sites by externalRef.
	siteFailures  int
	siteForbidden bool
	created       map[string]string
	siteCreates   int
	grantScopes   []string
	grantID       string
	refreshError  string
}

func newFakeEvumi(t *testing.T) *fakeEvumi {
	f := &fakeEvumi{
		t:           t,
		grantID:     "ig_1",
		sites:       []grantSite{{ID: "site_1", Domain: "example.com", Timezone: "UTC"}},
		versions:    []string{"1.0"},
		dynamic:     true,
		authMethods: []string{"client_secret_basic"},
		created:     map[string]string{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/sdk/v1/sites", f.siteRoute)
	mux.HandleFunc("/as/token", f.token)
	mux.HandleFunc("/.well-known/evumi", f.wellKnown)
	mux.HandleFunc("/.well-known/oauth-authorization-server", f.authServer)
	mux.HandleFunc("/oauth/register", f.register)
	mux.HandleFunc("/as/revoke", f.revoke)
	mux.HandleFunc("/api/sdk/v1/grant", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer AT1" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		scopes := f.grantScopes
		if scopes == nil {
			scopes = []string{"reports:read", "offline_access"}
		}
		writeJSON(w, map[string]any{
			"grantId": f.grantID, "instanceId": "evi_1",
			"team":   map[string]string{"id": "team_1", "name": "Acme"},
			"scopes": scopes,
			"sites":  f.sites,
		})
	})
	mux.HandleFunc("/api/sdk/v1/sites/site_1/reports/overview", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.reportBodies = append(f.reportBodies, string(b))
		f.reportAuthHdr = r.Header.Get("Authorization")
		if f.overviewFails {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		var win struct {
			Start int64 `json:"start"`
			End   int64 `json:"end"`
		}
		if json.Unmarshal(b, &win) == nil && win.End-win.Start > 0 && win.End-win.Start <= 8*24*time.Hour.Milliseconds() {
			writeJSON(w, map[string]float64{"visitors": f.visitorsWeek})
			return
		}
		if win.End-win.Start > 0 {
			writeJSON(w, map[string]float64{"visitors": f.visitorsYear})
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	})
	f.srv = httptest.NewTLSServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEvumi) siteRoute(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer AT1" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if f.siteForbidden {
		w.WriteHeader(http.StatusForbidden)
		writeJSON(w, map[string]string{"error": "insufficient_scope"})
		return
	}
	if f.siteFailures > 0 {
		f.siteFailures--
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	var in struct {
		Domain      string `json:"domain"`
		ExternalRef string `json:"externalRef"`
		Timezone    string `json:"timezone"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	status := http.StatusOK
	if _, ok := f.created[in.ExternalRef]; !ok {
		f.created[in.ExternalRef] = "site_berth"
		f.siteCreates++
		f.sites = append(f.sites, grantSite{ID: "site_berth", Domain: in.Domain, Timezone: in.Timezone})
		status = http.StatusCreated
	}
	w.WriteHeader(status)
	writeJSON(w, map[string]string{"id": f.created[in.ExternalRef], "domain": in.Domain})
}

func (f *fakeEvumi) wellKnown(w http.ResponseWriter, _ *http.Request) {
	appURL := f.appURL
	if appURL == "" {
		appURL = f.srv.URL
	}
	issuer, sdkBase := f.srv.URL, f.srv.URL+"/api/sdk/v1"
	if v, ok := f.metaOverride["issuer"]; ok {
		issuer = v
	}
	if v, ok := f.metaOverride["sdk_base"]; ok {
		sdkBase = v
	}
	writeJSON(w, map[string]any{
		"instance_id": "evi_1",
		"issuer":      issuer,
		"app_url":     appURL,
		"sdk_api":     map[string]any{"base": sdkBase, "versions": f.versions},
		"oauth": map[string]any{
			"authorization_server": f.srv.URL + "/.well-known/oauth-authorization-server",
			"resource":             f.srv.URL + "/api/sdk",
			"scopes":               []string{"reports:read", "sites:write", "offline_access"},
			"registration":         map[string]any{"dynamic": f.dynamic, "token_endpoint_auth_methods": f.authMethods},
		},
	})
}

func (f *fakeEvumi) authServer(w http.ResponseWriter, _ *http.Request) {
	m := map[string]string{
		"issuer":                 f.srv.URL,
		"authorization_endpoint": f.srv.URL + "/as/authorize",
		"token_endpoint":         f.srv.URL + "/as/token",
		"registration_endpoint":  f.srv.URL + "/oauth/register",
		"revocation_endpoint":    f.srv.URL + "/as/revoke",
	}
	for k, v := range f.metaOverride {
		if _, ok := m[k]; ok || k == "issuer" {
			m[k] = v
		}
	}
	writeJSON(w, m)
}

func (f *fakeEvumi) revoke(w http.ResponseWriter, r *http.Request) {
	if user, pass, ok := r.BasicAuth(); !ok || user != "cli_1" || pass != "secret" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if err := r.ParseForm(); err != nil {
		f.t.Fatal(err)
	}
	f.revoked = append(f.revoked, r.Form.Get("token"))
	if f.revokeFails {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (f *fakeEvumi) register(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	f.registrations = append(f.registrations, body)
	out := map[string]any{"client_id": "cli_new"}
	if body["token_endpoint_auth_method"] == "client_secret_basic" {
		out["client_secret"] = "secret_new"
	}
	writeJSON(w, out)
}

func (f *fakeEvumi) token(w http.ResponseWriter, r *http.Request) {
	if user, pass, ok := r.BasicAuth(); !ok || user != "cli_1" || pass != "secret" {
		writeJSON(w, map[string]string{"error": "invalid_client"})
		return
	}
	if err := r.ParseForm(); err != nil {
		f.t.Fatal(err)
	}
	if r.Form.Get("grant_type") == "refresh_token" {
		if f.refreshError != "" {
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]string{"error": f.refreshError})
			return
		}
		writeJSON(w, map[string]any{"access_token": "AT2", "refresh_token": "RT3", "expires_in": 3600})
		return
	}
	sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge {
		writeJSON(w, map[string]string{"error": "invalid_grant"})
		return
	}
	writeJSON(w, map[string]any{"access_token": "AT1", "refresh_token": "RT2", "expires_in": 3600})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

type testEnv struct {
	svc *Service
	org *fakeOrg
	sys *fakeSystem
	evu *fakeEvumi
}

const testReturnTo = "/o/org_1/services/svc_1/analytics"

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	evu := newFakeEvumi(t)
	meta, err := json.Marshal(providerMeta{
		Issuer:                evu.srv.URL,
		AuthorizationEndpoint: evu.srv.URL + "/as/authorize",
		TokenEndpoint:         evu.srv.URL + "/as/token",
		RevocationEndpoint:    evu.srv.URL + "/as/revoke",
		SDKBase:               evu.srv.URL + "/api/sdk/v1",
		Resource:              evu.srv.URL + "/api/sdk",
		FetchedAt:             testNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	env := &core.Environment{ID: "env_1", ProjectID: "prj_1", Kind: core.EnvProduction}
	org := &fakeOrg{
		env:  env,
		envs: map[string]*core.Environment{"env_1": env},
		services: map[string]*core.Service{
			"svc_1": {ID: "svc_1", ProjectID: "prj_1", Source: core.Source{Type: core.SourceGit}, Port: 8080, Public: true},
		},
		caps: []string{core.CapabilityAnalytics},
		providers: map[string]*core.AnalyticsProvider{"anp_1": {
			ID: "anp_1", OrgID: "org_1", Kind: core.AnalyticsExternal, Status: core.AnalyticsProviderActive,
			InstanceID: "evi_1", ClientID: "cli_1", ClientAuth: "client_secret_basic",
			ClientSecretCipher: []byte("ct:secret"), ClientSecretNonce: []byte("n"),
			MetadataJSON: string(meta),
		}},
		conns:       map[string]*core.AnalyticsConnection{},
		bindings:    map[string]*core.AnalyticsBinding{},
		discoveries: map[string]*core.AnalyticsDiscovery{},
	}
	sys := &fakeSystem{txs: map[string]*core.AnalyticsAuthTx{}}
	svc := New(Config{
		Store:    fakeStore{org: org, sys: sys},
		Box:      fakeBox{},
		Panel:    fakePanel{},
		Outbound: evu.srv.Client(),
		Now:      func() time.Time { return testNow },
	})
	if err := svc.Track(context.Background(), "org_1", "usr_1", "svc_1", "env_1"); err != nil {
		t.Fatal(err)
	}
	return &testEnv{svc: svc, org: org, sys: sys, evu: evu}
}

func (e *testEnv) connect(t *testing.T) string {
	t.Helper()
	return e.connectFor(t, "example.com")
}

func (e *testEnv) connectFor(t *testing.T, dataDomain string) string {
	t.Helper()
	authURL, err := e.svc.Connect(context.Background(), ConnectRequest{
		OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		ProviderID: "anp_1", ReturnTo: testReturnTo, DataDomain: dataDomain,
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("evumi_site_hint") != dataDomain || q.Get("prompt") != "consent" {
		t.Fatalf("authorize url missing PKCE, site hint or consent prompt: %s", authURL)
	}
	e.evu.challenge = q.Get("code_challenge")
	return q.Get("state")
}

func TestConnectThenCallbackBindsSite(t *testing.T) {
	e := newTestEnv(t)
	state := e.connect(t)
	var connected bool
	redirect, err := e.svc.Callback(context.Background(), CallbackRequest{
		AfterConnect: func(org, svc, user string) { connected = org == "org_1" && svc == "svc_1" && user == "usr_1" },
		UserID:       "usr_1", State: state, Code: "code_ok", Iss: e.evu.srv.URL,
	})
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if !connected || redirect != testReturnTo+"?evumi_connect=connected" {
		t.Fatalf("redirect = %q", redirect)
	}
	b := e.org.bindings["svc_1|env_1"]
	if b == nil || b.SiteID != "site_1" || b.ConnectionID == "" {
		t.Fatalf("binding not set: %+v", b)
	}
	if last := e.org.audits[len(e.org.audits)-1]; last.Action != "analytics.connect" {
		t.Fatalf("audit = %+v", e.org.audits)
	}
}

func TestCallbackStateIsSingleUse(t *testing.T) {
	e := newTestEnv(t)
	state := e.connect(t)
	req := CallbackRequest{UserID: "usr_1", State: state, Code: "code_ok", Iss: e.evu.srv.URL}
	if _, err := e.svc.Callback(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Callback(context.Background(), req); !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("second callback err = %v, want ErrStateInvalid", err)
	}
}

func TestCallbackRejectsOtherUser(t *testing.T) {
	e := newTestEnv(t)
	state := e.connect(t)
	_, err := e.svc.Callback(context.Background(), CallbackRequest{UserID: "usr_2", State: state, Code: "code_ok", Iss: e.evu.srv.URL})
	if !errors.Is(err, ErrStateInvalid) {
		t.Fatalf("err = %v, want ErrStateInvalid", err)
	}
}

func TestCallbackFailsOnIssuerMismatch(t *testing.T) {
	e := newTestEnv(t)
	state := e.connect(t)
	redirect, err := e.svc.Callback(context.Background(), CallbackRequest{
		UserID: "usr_1", State: state, Code: "code_ok", Iss: "https://evil.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	if redirect != testReturnTo+"?evumi_connect=failed&evumi_error=issuer_mismatch" {
		t.Fatalf("redirect = %q", redirect)
	}
	if len(e.org.conns) != 0 {
		t.Fatal("connection stored after a failed callback")
	}
}

func TestCallbackCancelledCreatesNothing(t *testing.T) {
	e := newTestEnv(t)
	state := e.connect(t)
	redirect, err := e.svc.Callback(context.Background(), CallbackRequest{UserID: "usr_1", State: state, Error: "access_denied"})
	if err != nil {
		t.Fatal(err)
	}
	if redirect != testReturnTo+"?evumi_connect=cancelled" || len(e.org.conns) != 0 {
		t.Fatalf("redirect = %q, conns = %d", redirect, len(e.org.conns))
	}
}

func TestReportProxiesBoundSiteAndDropsSiteFields(t *testing.T) {
	e := newTestEnv(t)
	state := e.connect(t)
	if _, err := e.svc.Callback(context.Background(), CallbackRequest{UserID: "usr_1", State: state, Code: "code_ok", Iss: e.evu.srv.URL}); err != nil {
		t.Fatal(err)
	}
	resp, err := e.svc.Report(context.Background(), ReportRequest{
		OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", Card: "overview", DataDomain: "example.com",
		Body: []byte(`{"start":1,"end":2,"siteId":"other"}`),
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if resp.Status != http.StatusOK || e.evu.reportAuthHdr != "Bearer AT1" {
		t.Fatalf("status %d, auth %q", resp.Status, e.evu.reportAuthHdr)
	}
	if len(e.evu.reportBodies) != 1 || strings.Contains(e.evu.reportBodies[0], "siteId") {
		t.Fatalf("upstream body = %v", e.evu.reportBodies)
	}
}

func TestReportRejectsUnknownCardAndUnboundService(t *testing.T) {
	e := newTestEnv(t)
	_, err := e.svc.Report(context.Background(), ReportRequest{OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", Card: "../grant"})
	if !errors.Is(err, ErrUnknownCard) {
		t.Fatalf("card err = %v", err)
	}
	_, err = e.svc.Report(context.Background(), ReportRequest{OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", Card: "overview"})
	if !errors.Is(err, ErrNotBound) {
		t.Fatalf("unbound err = %v", err)
	}
}

func TestConnectRequiresProduction(t *testing.T) {
	e := newTestEnv(t)
	e.org.env.Kind = core.EnvPreview
	_, err := e.svc.Connect(context.Background(), ConnectRequest{
		OrgID: "org_1", UserID: "usr_1", ServiceID: "svc_1", EnvironmentID: "env_1",
		ProviderID: "anp_1", ReturnTo: testReturnTo,
	})
	if !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
}

func TestNormalizeOrigin(t *testing.T) {
	tests := []struct {
		in, want string
		bad      bool
	}{
		{in: "https://Analytics.Example.com/path?q=1", want: "https://analytics.example.com"},
		{in: "https://example.com:8443/", want: "https://example.com:8443"},
		{in: "https://example.com:443", want: "https://example.com"},
		{in: "http://example.com", bad: true},
		{in: "https://user@example.com", bad: true},
		{in: "https://", bad: true},
	}
	for _, tt := range tests {
		got, err := normalizeOrigin(tt.in)
		if tt.bad {
			if !errors.Is(err, core.ErrInvalid) {
				t.Errorf("normalizeOrigin(%q) err = %v, want ErrInvalid", tt.in, err)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("normalizeOrigin(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
}

func TestReportBody(t *testing.T) {
	if got, err := reportBody(nil); err != nil || string(got) != "{}" {
		t.Fatalf("empty body = %q, %v", got, err)
	}
	if _, err := reportBody([]byte(`[1]`)); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("array body err = %v", err)
	}
	if _, err := reportBody([]byte(strings.Repeat("a", reportBodyLimit+1))); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("oversized body err = %v", err)
	}
}

func TestRefreshErrorsMapInvalidTargetToReauthAndKeepDiagnosticCause(t *testing.T) {
	t.Run("invalid_target marks connection reauth", func(t *testing.T) {
		e := newTestEnv(t)
		state := e.connect(t)
		if _, err := e.svc.Callback(context.Background(), CallbackRequest{UserID: "usr_1", State: state, Code: "code_ok", Iss: e.evu.srv.URL}); err != nil {
			t.Fatal(err)
		}
		for _, c := range e.org.conns {
			c.AccessExpiresAt = testNow.Add(-time.Minute)
		}
		e.evu.refreshError = "invalid_target"
		_, err := e.svc.Report(context.Background(), ReportRequest{
			OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", Card: "overview", DataDomain: "example.com",
		})
		if !errors.Is(err, ErrReauthRequired) {
			t.Fatalf("report err = %v, want ErrReauthRequired", err)
		}
		for _, c := range e.org.conns {
			if c.Status != core.AnalyticsConnectionReauth || c.ProblemCode != problemInvalidTarget {
				t.Fatalf("connection = %+v, want status=%s problem=%s", c, core.AnalyticsConnectionReauth, problemInvalidTarget)
			}
		}
	})

	t.Run("other oauth error preserves code in unavailable error", func(t *testing.T) {
		e := newTestEnv(t)
		state := e.connect(t)
		if _, err := e.svc.Callback(context.Background(), CallbackRequest{UserID: "usr_1", State: state, Code: "code_ok", Iss: e.evu.srv.URL}); err != nil {
			t.Fatal(err)
		}
		for _, c := range e.org.conns {
			c.AccessExpiresAt = testNow.Add(-time.Minute)
		}
		e.evu.refreshError = "invalid_client"
		_, err := e.svc.Report(context.Background(), ReportRequest{
			OrgID: "org_1", ServiceID: "svc_1", EnvironmentID: "env_1", Card: "overview", DataDomain: "example.com",
		})
		if !errors.Is(err, ErrProviderUnavailable) {
			t.Fatalf("report err = %v, want ErrProviderUnavailable", err)
		}
		if !strings.Contains(err.Error(), `oauth_error="invalid_client"`) {
			t.Fatalf("err = %q, want oauth_error diagnostic", err.Error())
		}
	})
}
