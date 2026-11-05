package analytics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

const externalClientAuth = "client_secret_basic"

// discovery is the subset of /.well-known/evumi that Berth relies on.
type discovery struct {
	InstanceID string `json:"instance_id"`
	Issuer     string `json:"issuer"`
	AppURL     string `json:"app_url"`
	SDKAPI     struct {
		Base     string   `json:"base"`
		Versions []string `json:"versions"`
	} `json:"sdk_api"`
	OAuth struct {
		AuthorizationServer string   `json:"authorization_server"`
		Resource            string   `json:"resource"`
		Scopes              []string `json:"scopes"`
		Registration        struct {
			Dynamic                  bool     `json:"dynamic"`
			TokenEndpointAuthMethods []string `json:"token_endpoint_auth_methods"`
		} `json:"registration"`
	} `json:"oauth"`
}

// asMetadata is the RFC 8414 document at discovery.oauth.authorization_server.
type asMetadata struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	RegistrationEndpoint  string `json:"registration_endpoint"`
	RevocationEndpoint    string `json:"revocation_endpoint"`
}

// providerMeta is the cached, secret-free metadata stored in metadata_json.
type providerMeta struct {
	Issuer                string    `json:"issuer"`
	AuthorizationEndpoint string    `json:"authorization_endpoint"`
	TokenEndpoint         string    `json:"token_endpoint"`
	RegistrationEndpoint  string    `json:"registration_endpoint,omitempty"`
	RevocationEndpoint    string    `json:"revocation_endpoint,omitempty"`
	SDKBase               string    `json:"sdk_base"`
	Resource              string    `json:"resource"`
	FetchedAt             time.Time `json:"fetched_at"`
}

func providerMetaOf(p *core.AnalyticsProvider) (providerMeta, error) {
	var m providerMeta
	if err := json.Unmarshal([]byte(p.MetadataJSON), &m); err != nil || m.TokenEndpoint == "" {
		return m, fmt.Errorf("analytics provider %s has no usable metadata: %w", p.ID, ErrProviderUnavailable)
	}
	return m, nil
}

// discover fetches and checks a provider's discovery document and authorization server metadata.
func (s *Service) discover(ctx context.Context, origin string) (discovery, asMetadata, error) {
	var doc discovery
	var as asMetadata
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.getJSON(ctx, s.cfg.Outbound, origin+"/.well-known/evumi", &doc); err != nil {
		return doc, as, fmt.Errorf("evumi discovery: %w", ErrProviderUnavailable)
	}
	if doc.InstanceID == "" {
		return doc, as, fmt.Errorf("evumi discovery has no instance id: %w", ErrProviderUnavailable)
	}
	appOrigin, err := normalizeOrigin(doc.AppURL)
	if err != nil || appOrigin != origin {
		return doc, as, fmt.Errorf("evumi app_url does not match the address: %w", ErrProviderUnavailable)
	}
	if !slices.ContainsFunc(doc.SDKAPI.Versions, func(v string) bool { return strings.HasPrefix(v, "1.") }) {
		return doc, as, ErrUnsupportedVersion
	}
	if err := s.getJSON(ctx, s.cfg.Outbound, doc.OAuth.AuthorizationServer, &as); err != nil {
		return doc, as, fmt.Errorf("evumi authorization server: %w", ErrProviderUnavailable)
	}
	if as.Issuer != doc.Issuer || as.AuthorizationEndpoint == "" || as.TokenEndpoint == "" {
		return doc, as, fmt.Errorf("evumi authorization server does not match discovery: %w", ErrProviderUnavailable)
	}
	if err := endpointsOnOrigin(origin, doc, as); err != nil {
		return doc, as, fmt.Errorf("%w: %w", err, ErrProviderUnavailable)
	}
	return doc, as, nil
}

// endpointsOnOrigin refuses metadata that sends tokens, client credentials or report calls to
// another origin than the instance's app_url: a discovery document must not redirect them.
func endpointsOnOrigin(origin string, doc discovery, as asMetadata) error {
	for _, e := range []struct {
		name, url string
		required  bool
	}{
		{"issuer", doc.Issuer, true},
		{"authorization_server", doc.OAuth.AuthorizationServer, true},
		{"authorization_endpoint", as.AuthorizationEndpoint, true},
		{"token_endpoint", as.TokenEndpoint, true},
		{"sdk_api.base", doc.SDKAPI.Base, true},
		{"registration_endpoint", as.RegistrationEndpoint, false},
		{"revocation_endpoint", as.RevocationEndpoint, false},
	} {
		if e.url == "" && !e.required {
			continue
		}
		if o, err := normalizeOrigin(e.url); err != nil || o != origin {
			return fmt.Errorf("evumi %s is not on the instance origin", e.name)
		}
	}
	return nil
}

func (s *Service) getJSON(ctx context.Context, c HTTPClient, u string, out any) error {
	if c == nil {
		return ErrProviderUnavailable
	}
	status, b, err := do(ctx, c, http.MethodGet, u, http.Header{"Accept": {"application/json"}}, nil, discoveryLimit)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("status %d", status)
	}
	return json.Unmarshal(b, out)
}

// providerForURL reuses the provider of an origin or registers a new external one.
func (s *Service) providerForURL(ctx context.Context, orgID, orgName, raw string) (*core.AnalyticsProvider, error) {
	origin, err := normalizeOrigin(raw)
	if err != nil {
		return nil, err
	}
	org := s.cfg.Store.Org(orgID)
	existing, err := org.AnalyticsProviderByURL(ctx, origin)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, core.ErrNotFound) {
		return nil, err
	}
	doc, as, err := s.discover(ctx, origin)
	if err != nil {
		return nil, err
	}
	providers, err := org.AnalyticsProviders(ctx)
	if err != nil {
		return nil, err
	}
	p := &core.AnalyticsProvider{
		ID:         ids.New(ids.AnalyticsProvider),
		OrgID:      orgID,
		Kind:       core.AnalyticsExternal,
		AppURL:     origin,
		InstanceID: doc.InstanceID,
		Name:       strings.TrimPrefix(origin, "https://"),
		Status:     core.AnalyticsProviderActive,
	}
	// The client secret is sealed under the provider ID, so an existing row for this instance
	// keeps its ID: the upsert would otherwise keep the old one and the secret would not open.
	// Only an external row of the same origin is reused: anyone can publish another instance's
	// public ID, and rewriting a managed or foreign row would send its tokens to this origin.
	for _, q := range providers {
		if q.InstanceID != doc.InstanceID {
			continue
		}
		if q.Kind != core.AnalyticsExternal || q.AppURL != origin {
			return nil, fmt.Errorf("evumi instance %s is already connected from another address: %w", doc.InstanceID, ErrProviderConflict)
		}
		p.ID = q.ID
	}
	if err := s.register(ctx, orgID, orgName, doc, as, p); err != nil {
		return nil, err
	}
	meta, err := json.Marshal(providerMeta{
		Issuer:                doc.Issuer,
		AuthorizationEndpoint: as.AuthorizationEndpoint,
		TokenEndpoint:         as.TokenEndpoint,
		RegistrationEndpoint:  as.RegistrationEndpoint,
		RevocationEndpoint:    as.RevocationEndpoint,
		SDKBase:               doc.SDKAPI.Base,
		Resource:              doc.OAuth.Resource,
		FetchedAt:             s.now(),
	})
	if err != nil {
		return nil, fmt.Errorf("analytics provider metadata: %w", err)
	}
	p.MetadataJSON = string(meta)
	p.EnrolledAt = s.now()
	if err := org.UpsertAnalyticsProvider(ctx, p); errors.Is(err, core.ErrConflict) {
		return nil, fmt.Errorf("evumi instance %s: %w", doc.InstanceID, ErrProviderConflict)
	} else if err != nil {
		return nil, err
	}
	return p, nil
}

// register performs RFC 7591 dynamic registration and fills in the client ID, the auth method
// and the sealed secret. External clients always use client_secret_basic: Evumi accepts a
// private_key_jwt jwks_uri only from trusted origins, which an external instance's panel is not.
func (s *Service) register(ctx context.Context, orgID, orgName string, doc discovery, as asMetadata, p *core.AnalyticsProvider) error {
	if !doc.OAuth.Registration.Dynamic || as.RegistrationEndpoint == "" {
		return fmt.Errorf("evumi does not accept dynamic registration: %w", ErrProviderUnavailable)
	}
	panel := s.panelURL()
	if panel == "" {
		return errors.New("analytics: the panel URL is not set")
	}
	req := map[string]any{
		"client_name":                "Berth · " + orgName,
		"redirect_uris":              []string{panel + panelCallbackPath},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"scope":                      strings.Join([]string{scopeReports, scopeSites, scopeOffline}, " "),
		"software_id":                "evumi-analytics-host",
		"token_endpoint_auth_method": externalClientAuth,
	}
	if m := doc.OAuth.Registration.TokenEndpointAuthMethods; len(m) > 0 && !slices.Contains(m, externalClientAuth) {
		return fmt.Errorf("evumi does not accept %s clients: %w", externalClientAuth, ErrProviderUnavailable)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("analytics registration: %w", err)
	}
	status, b, err := do(ctx, s.cfg.Outbound, http.MethodPost, as.RegistrationEndpoint,
		http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}}, bytes.NewReader(body), discoveryLimit)
	if err != nil {
		return fmt.Errorf("evumi registration: %w", ErrProviderUnavailable)
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return fmt.Errorf("evumi registration: status %d: %w", status, ErrProviderUnavailable)
	}
	var out struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.Unmarshal(b, &out); err != nil || out.ClientID == "" {
		return fmt.Errorf("evumi registration response: %w", ErrProviderUnavailable)
	}
	p.ClientID, p.ClientAuth = out.ClientID, externalClientAuth
	if out.ClientSecret == "" {
		return fmt.Errorf("evumi registration returned no client secret: %w", ErrProviderUnavailable)
	}
	ct, nonce, err := s.cfg.Box.SealOrgSecret(ctx, orgID, purposeClient, p.ID, []byte(out.ClientSecret))
	if err != nil {
		return fmt.Errorf("seal analytics client secret: %w", err)
	}
	p.ClientSecretCipher, p.ClientSecretNonce = ct, nonce
	return nil
}

func (s *Service) panelURL() string {
	if s.cfg.Panel == nil {
		return ""
	}
	return strings.TrimSuffix(s.cfg.Panel.Public(), "/")
}
