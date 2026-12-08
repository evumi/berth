package analytics

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	enrollToken    = "bcfg_test"
	enrollOrgID    = "org_1"
	enrollEnvID    = "env_1"
	enrollProject  = "prj_1"
	enrollSvcID    = "svc_1"
	enrollHostName = "analytics.example.com"
	enrollAppURL   = "https://analytics.example.com"
	enrollInstance = "evi_1"
)

// instanceFake is an Evumi instance behind Berth's ingress: it serves the discovery document with
// an enrollment proof signed by key.
type instanceFake struct {
	key      *ecdsa.PrivateKey
	appURL   string
	skew     time.Duration
	badNonce bool
}

func (f *instanceFake) origin() string {
	if f.appURL != "" {
		return f.appURL
	}
	return enrollAppURL
}

func (f *instanceFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	origin := f.origin()
	switch r.URL.Path {
	case "/.well-known/evumi":
		nonce := r.URL.Query().Get("enrollment_nonce")
		if f.badNonce {
			nonce = "other"
		}
		writeJSON(w, map[string]any{
			"instance_id": enrollInstance, "issuer": origin, "app_url": origin,
			"sdk_api": map[string]any{"base": origin + "/api/sdk/v1", "versions": []string{"1.0"}},
			"oauth": map[string]any{
				"authorization_server": origin + "/as",
				"resource":             origin + "/api/sdk",
				"scopes":               []string{"reports:read"},
			},
			"enrollment_proof": f.proof(nonce, testNow.Add(f.skew)),
		})
	case "/as":
		writeJSON(w, map[string]any{
			"issuer": origin, "authorization_endpoint": origin + "/as/authorize",
			"token_endpoint": origin + "/as/token", "revocation_endpoint": origin + "/as/revoke",
		})
	default:
		http.NotFound(w, r)
	}
}

func (f *instanceFake) proof(nonce string, iat time.Time) string {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: f.key}, nil)
	if err != nil {
		panic(err)
	}
	claims, _ := json.Marshal(map[string]any{"nonce": nonce, "instance_id": enrollInstance, "app_url": f.origin(), "iat": iat.Unix()})
	obj, err := signer.Sign(claims)
	if err != nil {
		panic(err)
	}
	s, err := obj.CompactSerialize()
	if err != nil {
		panic(err)
	}
	return s
}

// handlerClient serves requests in process, standing in for the ingress.
type handlerClient struct{ h http.Handler }

func (c handlerClient) Do(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, r)
	return rec.Result(), nil
}

type enrollOrg struct {
	store.OrgStore
	env       *core.Environment
	services  []core.Service
	domains   []core.Domain
	providers map[string]*core.AnalyticsProvider
	conns     map[string]*core.AnalyticsConnection
}

func (o *enrollOrg) Environment(_ context.Context, id string) (*core.Environment, error) {
	if o.env == nil || o.env.ID != id {
		return nil, core.ErrNotFound
	}
	return o.env, nil
}

func (o *enrollOrg) Services(context.Context, string) ([]core.Service, error) { return o.services, nil }

func (o *enrollOrg) Domains(context.Context, string, string) ([]core.Domain, error) {
	return o.domains, nil
}

func (o *enrollOrg) AnalyticsProviders(context.Context) ([]core.AnalyticsProvider, error) {
	var out []core.AnalyticsProvider
	for _, p := range o.providers {
		out = append(out, *p)
	}
	return out, nil
}

func (o *enrollOrg) UpsertAnalyticsProvider(_ context.Context, p *core.AnalyticsProvider) error {
	for id, q := range o.providers {
		if q.InstanceID == p.InstanceID {
			p.ID = id
		}
	}
	cp := *p
	o.providers[p.ID] = &cp
	return nil
}

func (o *enrollOrg) UpdateAnalyticsProvider(_ context.Context, p *core.AnalyticsProvider) error {
	if _, ok := o.providers[p.ID]; !ok {
		return core.ErrNotFound
	}
	cp := *p
	o.providers[p.ID] = &cp
	return nil
}

func (o *enrollOrg) AnalyticsConnections(context.Context) ([]core.AnalyticsConnection, error) {
	var out []core.AnalyticsConnection
	for _, c := range o.conns {
		out = append(out, *c)
	}
	return out, nil
}

func (o *enrollOrg) SetAnalyticsConnectionState(_ context.Context, id, status, problem string) error {
	c, ok := o.conns[id]
	if !ok {
		return core.ErrNotFound
	}
	c.Status, c.ProblemCode = status, problem
	return nil
}

type enrollSystem struct {
	store.SystemStore
	tokens map[string]*store.ConfigToken
}

func (s *enrollSystem) ConfigTokenByHash(_ context.Context, hash []byte, _ time.Time) (*store.ConfigToken, error) {
	t, ok := s.tokens[string(hash)]
	if !ok {
		return nil, core.ErrNotFound
	}
	return t, nil
}

func (s *enrollSystem) ListOrgs(context.Context) ([]core.Org, error) {
	return []core.Org{{ID: enrollOrgID, Name: "Acme"}}, nil
}

type enrollStore struct {
	org *enrollOrg
	sys *enrollSystem
}

func (f enrollStore) Org(id string) store.OrgStore {
	if id == enrollOrgID {
		return f.org
	}
	return &enrollOrg{}
}

func (f enrollStore) System() store.SystemStore { return f.sys }

type enrollFixture struct {
	svc  *Service
	org  *enrollOrg
	inst *instanceFake
}

func newEnrollFixture(t *testing.T) *enrollFixture {
	t.Helper()
	inst := &instanceFake{key: newP256()}
	org := &enrollOrg{
		env:       &core.Environment{ID: enrollEnvID, ProjectID: enrollProject, Kind: core.EnvProduction},
		services:  []core.Service{{ID: enrollSvcID, ProjectID: enrollProject, Name: "analytics", Integration: "evumi"}},
		domains:   []core.Domain{{ID: "dom_1", ServiceID: enrollSvcID, EnvironmentID: enrollEnvID, Hostname: enrollHostName}},
		providers: map[string]*core.AnalyticsProvider{},
		conns:     map[string]*core.AnalyticsConnection{},
	}
	sys := &enrollSystem{tokens: map[string]*store.ConfigToken{
		string(configdoc.HashToken(enrollToken)):    {OrgID: enrollOrgID, ProjectID: enrollProject, EnvironmentID: enrollEnvID},
		string(configdoc.HashToken("bcfg_foreign")): {OrgID: "org_2", ProjectID: enrollProject, EnvironmentID: enrollEnvID},
	}}
	svc := New(Config{
		Store:   enrollStore{org: org, sys: sys},
		Box:     fakeBox{},
		Panel:   fakePanel{},
		Ingress: handlerClient{h: inst},
		Now:     func() time.Time { return testNow },
	})
	return &enrollFixture{svc: svc, org: org, inst: inst}
}

func newP256() *ecdsa.PrivateKey {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	return k
}

func jwkJSON(key any) json.RawMessage {
	b, err := jose.JSONWebKey{Key: key, Algorithm: "ES256", Use: "sig"}.MarshalJSON()
	if err != nil {
		panic(err)
	}
	return b
}

func (f *enrollFixture) request(t *testing.T) EnrollRequest {
	t.Helper()
	return EnrollRequest{Contract: enrollContract, InstanceID: enrollInstance, AppURL: enrollAppURL, InstanceKey: jwkJSON(&f.inst.key.PublicKey)}
}

func TestEnrollRegistersManagedProvider(t *testing.T) {
	f := newEnrollFixture(t)
	resp, err := f.svc.Enroll(context.Background(), enrollToken, f.request(t))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Client.ClientID != "berth-org_1-evi_1" || resp.Client.TokenEndpointAuthMethod != enrollClientAuth {
		t.Fatalf("client = %+v", resp.Client)
	}
	if resp.Client.RedirectURIs[0] != "https://panel.example"+panelCallbackPath || resp.Client.JWKSURI != "https://panel.example"+jwksPath {
		t.Fatalf("redirect or jwks = %+v", resp.Client)
	}
	if resp.Host.Account.Name != "Acme" || resp.RefreshAfter != enrollRefreshAfter {
		t.Fatalf("host = %+v refresh = %d", resp.Host, resp.RefreshAfter)
	}
	p := f.org.providers[resp.ProviderID]
	if p == nil || p.Kind != core.AnalyticsManaged || p.ServiceID != enrollSvcID || p.Status != core.AnalyticsProviderActive {
		t.Fatalf("provider = %+v", p)
	}
	if _, err := providerMetaOf(p); err != nil {
		t.Fatalf("metadata: %v", err)
	}
}

func TestEnrollRefusals(t *testing.T) {
	cases := []struct {
		name   string
		token  string
		setup  func(f *enrollFixture, req *EnrollRequest)
		target error
	}{
		{name: "unknown token", token: "bcfg_nope", target: ErrEnrollUnauthorized},
		{name: "token of another org", token: "bcfg_foreign", target: ErrEnrollUnauthorized},
		{name: "preview environment", setup: func(f *enrollFixture, _ *EnrollRequest) { f.org.env.Kind = core.EnvPreview }, target: ErrNotProduction},
		{name: "no integration service", setup: func(f *enrollFixture, _ *EnrollRequest) { f.org.services[0].Integration = "" }, target: ErrNotIntegration},
		{name: "host is not a domain", setup: func(_ *enrollFixture, r *EnrollRequest) { r.AppURL = "https://other.example.com" }, target: ErrInstanceUnverified},
		{name: "plain http", setup: func(_ *enrollFixture, r *EnrollRequest) { r.AppURL = "http://analytics.example.com" }, target: core.ErrInvalid},
		{name: "non-default port", setup: func(_ *enrollFixture, r *EnrollRequest) { r.AppURL = "https://analytics.example.com:8443" }, target: core.ErrInvalid},
		{name: "private instance key", setup: func(f *enrollFixture, r *EnrollRequest) { r.InstanceKey = jwkJSON(f.inst.key) }, target: core.ErrInvalid},
		{name: "proof signed by another key", setup: func(_ *enrollFixture, r *EnrollRequest) { r.InstanceKey = jwkJSON(&newP256().PublicKey) }, target: ErrInstanceUnverified},
		{name: "proof for another nonce", setup: func(f *enrollFixture, _ *EnrollRequest) { f.inst.badNonce = true }, target: ErrInstanceUnverified},
		{name: "stale proof", setup: func(f *enrollFixture, _ *EnrollRequest) { f.inst.skew = -2 * time.Minute }, target: ErrInstanceUnverified},
		{name: "proof from the future", setup: func(f *enrollFixture, _ *EnrollRequest) { f.inst.skew = 30 * time.Second }, target: ErrInstanceUnverified},
		{name: "deregistered instance", setup: func(f *enrollFixture, _ *EnrollRequest) {
			f.org.providers["anp_1"] = &core.AnalyticsProvider{ID: "anp_1", Kind: core.AnalyticsManaged, InstanceID: enrollInstance, ServiceID: enrollSvcID, Status: core.AnalyticsProviderDeregistered}
		}, target: ErrDeregistered},
		{name: "live instance holds the service", setup: func(f *enrollFixture, _ *EnrollRequest) {
			f.org.providers["anp_0"] = &core.AnalyticsProvider{ID: "anp_0", Kind: core.AnalyticsManaged, InstanceID: "evi_0", ServiceID: enrollSvcID, Status: core.AnalyticsProviderActive, LastSeenAt: testNow.Add(-time.Hour)}
		}, target: ErrInstanceConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEnrollFixture(t)
			req := f.request(t)
			if tc.setup != nil {
				tc.setup(f, &req)
			}
			token := enrollToken
			if tc.token != "" {
				token = tc.token
			}
			_, err := f.svc.Enroll(context.Background(), token, req)
			if !errors.Is(err, tc.target) {
				t.Fatalf("err = %v, want %v", err, tc.target)
			}
		})
	}
}

func TestEnrollReplacesQuietInstance(t *testing.T) {
	f := newEnrollFixture(t)
	f.org.providers["anp_old"] = &core.AnalyticsProvider{
		ID: "anp_old", OrgID: enrollOrgID, Kind: core.AnalyticsManaged, InstanceID: "evi_0", ServiceID: enrollSvcID,
		Status: core.AnalyticsProviderActive, LastSeenAt: testNow.Add(-24 * time.Hour),
	}
	f.org.conns["anc_1"] = &core.AnalyticsConnection{ID: "anc_1", ProviderID: "anp_old", Status: core.AnalyticsConnectionActive}
	resp, err := f.svc.Enroll(context.Background(), enrollToken, f.request(t))
	if err != nil {
		t.Fatal(err)
	}
	if resp.ProviderID != "anp_old" {
		t.Fatalf("provider id = %s, want the replaced row anp_old", resp.ProviderID)
	}
	if p := f.org.providers["anp_old"]; p.InstanceID != enrollInstance || p.ClientID != "berth-org_1-evi_1" {
		t.Fatalf("replaced provider = %+v", p)
	}
	if c := f.org.conns["anc_1"]; c.Status != core.AnalyticsConnectionReauth {
		t.Fatalf("connection status = %s, want reauth_required", c.Status)
	}
}

func TestEnrollMarksConnectionsReauthWhenOriginChanges(t *testing.T) {
	f := newEnrollFixture(t)
	resp, err := f.svc.Enroll(context.Background(), enrollToken, f.request(t))
	if err != nil {
		t.Fatal(err)
	}
	f.org.conns["anc_1"] = &core.AnalyticsConnection{
		ID: "anc_1", ProviderID: resp.ProviderID, Status: core.AnalyticsConnectionActive,
	}

	// Re-enrolling at the same origin leaves active connections intact.
	if _, err := f.svc.Enroll(context.Background(), enrollToken, f.request(t)); err != nil {
		t.Fatal(err)
	}
	if c := f.org.conns["anc_1"]; c.Status != core.AnalyticsConnectionActive {
		t.Fatalf("same-origin re-enroll status = %s, want active", c.Status)
	}

	// Moving the same managed instance to a new domain invalidates tokens bound to the old origin.
	const newHost = "evumi.example.net"
	const newOrigin = "https://" + newHost
	f.org.domains = append(f.org.domains, core.Domain{ID: "dom_2", ServiceID: enrollSvcID, EnvironmentID: enrollEnvID, Hostname: newHost})
	f.inst.appURL = newOrigin
	req := f.request(t)
	req.AppURL = newOrigin
	if _, err := f.svc.Enroll(context.Background(), enrollToken, req); err != nil {
		t.Fatal(err)
	}
	if p := f.org.providers[resp.ProviderID]; p == nil || p.AppURL != newOrigin {
		t.Fatalf("updated provider = %+v, want app_url %s", p, newOrigin)
	}
	if c := f.org.conns["anc_1"]; c.Status != core.AnalyticsConnectionReauth || c.ProblemCode != problemOriginChanged {
		t.Fatalf("connection = %+v, want status=%s problem=%s", c, core.AnalyticsConnectionReauth, problemOriginChanged)
	}
}
