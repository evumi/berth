package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	enrollContract     = 1
	enrollDeadline     = 20 * time.Second
	enrollRefreshAfter = 21600
	enrollNonceBytes   = 32
	enrollIntegration  = "evumi"
	enrollClientAuth   = "private_key_jwt"
	enrollHostKind     = "berth"
	problemInstance      = "instance_changed"
	problemOriginChanged = "origin_changed"
	// An instance that enrolled this recently still owns its service; another instance ID is
	// refused rather than replacing it.
	enrollLiveWindow = 2 * enrollRefreshAfter * time.Second
)

// EnrollError is a refusal of an enrollment request; the API layer maps it to Status and Code.
type EnrollError struct {
	Status  int
	Code    string
	Message string
}

func (e *EnrollError) Error() string { return e.Message }

var (
	ErrEnrollUnauthorized = &EnrollError{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "the config token is not valid"}
	ErrNotProduction      = &EnrollError{Status: http.StatusForbidden, Code: "not_production", Message: "enrollment is only accepted from production environments"}
	ErrNotIntegration     = &EnrollError{Status: http.StatusForbidden, Code: "not_integration", Message: "the project has no Evumi integration service"}
	ErrInstanceUnverified = &EnrollError{Status: http.StatusConflict, Code: "instance_unverified", Message: "the Evumi instance could not be verified at this address"}
	ErrInstanceConflict   = &EnrollError{Status: http.StatusConflict, Code: "instance_conflict", Message: "another Evumi instance of this organization holds the service"}
	ErrDeregistered       = &EnrollError{Status: http.StatusGone, Code: "deregistered", Message: "the provider was removed from Berth"}
)

// EnrollRequest is the body Evumi posts to the enrollment endpoint.
type EnrollRequest struct {
	Contract    int             `json:"contract"`
	InstanceID  string          `json:"instance_id"`
	AppURL      string          `json:"app_url"`
	InstanceKey json.RawMessage `json:"instance_key"`
}

type EnrollResponse struct {
	Contract     int          `json:"contract"`
	ProviderID   string       `json:"provider_id"`
	Client       EnrollClient `json:"client"`
	Host         EnrollHost   `json:"host"`
	RefreshAfter int          `json:"refresh_after"`
}

type EnrollClient struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	JWKSURI                 string   `json:"jwks_uri"`
	Scopes                  []string `json:"scopes"`
}

type EnrollHost struct {
	Kind     string        `json:"kind"`
	PanelURL string        `json:"panel_url"`
	Account  EnrollAccount `json:"account"`
}

type EnrollAccount struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Enroll registers the Evumi instance at req.AppURL as the managed provider of the integration
// service that the config token's project holds in its production environment. It grants no data
// access: each team is still authorized on Evumi's consent page.
func (s *Service) Enroll(ctx context.Context, token string, req EnrollRequest) (EnrollResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, enrollDeadline)
	defer cancel()
	now := s.now()
	ct, err := s.cfg.Store.System().ConfigTokenByHash(ctx, configdoc.HashToken(token), now)
	if errors.Is(err, core.ErrNotFound) {
		return EnrollResponse{}, ErrEnrollUnauthorized
	}
	if err != nil {
		return EnrollResponse{}, err
	}
	org := s.cfg.Store.Org(ct.OrgID)
	env, err := org.Environment(ctx, ct.EnvironmentID)
	if errors.Is(err, core.ErrNotFound) {
		return EnrollResponse{}, ErrEnrollUnauthorized
	}
	if err != nil {
		return EnrollResponse{}, err
	}
	if env.ProjectID != ct.ProjectID || env.Status.RemovesData() {
		return EnrollResponse{}, ErrEnrollUnauthorized
	}
	if env.Kind != core.EnvProduction {
		return EnrollResponse{}, ErrNotProduction
	}
	svc, err := integrationService(ctx, org, ct.ProjectID)
	if err != nil {
		return EnrollResponse{}, err
	}
	origin, host, err := enrollOrigin(req.AppURL)
	if err != nil {
		return EnrollResponse{}, err
	}
	if req.Contract != enrollContract || req.InstanceID == "" {
		return EnrollResponse{}, fmt.Errorf("enrollment request: %w", core.ErrInvalid)
	}
	key, err := parseInstanceKey(req.InstanceKey)
	if err != nil {
		return EnrollResponse{}, err
	}
	if err := requireDomain(ctx, org, svc.ID, env.ID, host); err != nil {
		return EnrollResponse{}, err
	}
	acct, err := orgRecord(ctx, s.cfg.Store.System(), ct.OrgID)
	if err != nil {
		return EnrollResponse{}, err
	}
	panel := s.panelURL()
	if panel == "" {
		return EnrollResponse{}, errors.New("analytics: the panel URL is not set")
	}
	nonce, err := randomToken(enrollNonceBytes)
	if err != nil {
		return EnrollResponse{}, err
	}
	doc, err := s.fetchWellKnown(ctx, origin, nonce)
	if err != nil {
		return EnrollResponse{}, err
	}
	if err := checkWellKnown(doc.discovery, req.InstanceID, origin); err != nil {
		return EnrollResponse{}, err
	}
	if err := verifyEnrollmentProof(doc.EnrollmentProof, nonce, req.InstanceID, origin, key, now); err != nil {
		return EnrollResponse{}, err
	}
	meta, err := s.enrollMetadata(ctx, doc.discovery, origin)
	if err != nil {
		return EnrollResponse{}, err
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return EnrollResponse{}, fmt.Errorf("analytics provider metadata: %w", err)
	}
	prov := &core.AnalyticsProvider{
		ID:           ids.New(ids.AnalyticsProvider),
		OrgID:        ct.OrgID,
		Kind:         core.AnalyticsManaged,
		AppURL:       origin,
		InstanceID:   req.InstanceID,
		Name:         svc.Name,
		ProjectID:    ct.ProjectID,
		ServiceID:    svc.ID,
		ClientID:     "berth-" + ct.OrgID + "-" + req.InstanceID,
		ClientAuth:   enrollClientAuth,
		MetadataJSON: string(metaJSON),
		Status:       core.AnalyticsProviderActive,
		EnrolledAt:   now,
		LastSeenAt:   now,
	}
	if err := upsertEnrolled(ctx, org, prov, now); err != nil {
		return EnrollResponse{}, err
	}
	return EnrollResponse{
		Contract:   enrollContract,
		ProviderID: prov.ID,
		Client: EnrollClient{
			ClientID:                prov.ClientID,
			ClientName:              "Berth · " + acct.Name,
			RedirectURIs:            []string{panel + panelCallbackPath},
			TokenEndpointAuthMethod: enrollClientAuth,
			JWKSURI:                 panel + jwksPath,
			Scopes:                  []string{scopeReports, scopeSites, scopeOffline},
		},
		Host:         EnrollHost{Kind: enrollHostKind, PanelURL: panel, Account: EnrollAccount{ID: acct.ID, Name: acct.Name}},
		RefreshAfter: enrollRefreshAfter,
	}, nil
}

// upsertEnrolled stores the managed provider. A provider of the same service with another instance
// ID has been replaced: when it is still live the enrollment is refused; when it has gone quiet its
// row takes the new instance (keeping its ID) and its connections need authorization again, since
// their tokens belong to the old instance.
func upsertEnrolled(ctx context.Context, org store.OrgStore, prov *core.AnalyticsProvider, now time.Time) error {
	providers, err := org.AnalyticsProviders(ctx)
	if err != nil {
		return err
	}
	var same, other *core.AnalyticsProvider
	for i := range providers {
		p := &providers[i]
		switch {
		case p.InstanceID == prov.InstanceID:
			same = p
		case p.Kind == core.AnalyticsManaged && p.ServiceID == prov.ServiceID && p.Status != core.AnalyticsProviderDeregistered:
			other = p
		}
	}
	if same != nil && same.Status == core.AnalyticsProviderDeregistered {
		return ErrDeregistered
	}
	originChanged := same != nil && (same.Kind != prov.Kind || providerOriginChanged(same, prov))
	if other != nil {
		if now.Sub(other.LastSeenAt) < enrollLiveWindow {
			return ErrInstanceConflict
		}
		if err := markConnectionsReauth(ctx, org, other.ID, problemInstance); err != nil {
			return err
		}
		if same == nil {
			prov.ID = other.ID
			return org.UpdateAnalyticsProvider(ctx, prov)
		}
	}
	// Mark existing connections before mutating the provider row so a retry after a transient
	// failure still sees the previous origin/kind and stays idempotent.
	if originChanged {
		if err := markConnectionsReauth(ctx, org, same.ID, problemOriginChanged); err != nil {
			return err
		}
	}
	return org.UpsertAnalyticsProvider(ctx, prov)
}

// providerOriginChanged reports whether a managed instance moved to a different origin, issuer or
// OAuth resource; existing refresh tokens were bound to the old target and must be re-authorized.
func providerOriginChanged(prev, next *core.AnalyticsProvider) bool {
	if prev.AppURL != "" && !strings.EqualFold(prev.AppURL, next.AppURL) {
		return true
	}
	pm, perr := providerMetaOf(prev)
	nm, nerr := providerMetaOf(next)
	if perr != nil || nerr != nil {
		return false
	}
	return (pm.Issuer != "" && nm.Issuer != "" && pm.Issuer != nm.Issuer) ||
		(pm.Resource != "" && nm.Resource != "" && pm.Resource != nm.Resource)
}

func markConnectionsReauth(ctx context.Context, org store.OrgStore, providerID, problem string) error {
	conns, err := org.AnalyticsConnections(ctx)
	if err != nil {
		return err
	}
	for _, c := range conns {
		if c.ProviderID != providerID || c.Status != core.AnalyticsConnectionActive {
			continue
		}
		if err := org.SetAnalyticsConnectionState(ctx, c.ID, core.AnalyticsConnectionReauth, problem); err != nil {
			return err
		}
	}
	return nil
}

func integrationService(ctx context.Context, org store.OrgStore, projectID string) (*core.Service, error) {
	svcs, err := org.Services(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range svcs {
		if svcs[i].Integration == enrollIntegration {
			return &svcs[i], nil
		}
	}
	return nil, ErrNotIntegration
}

func requireDomain(ctx context.Context, org store.OrgStore, serviceID, environmentID, host string) error {
	domains, err := org.Domains(ctx, serviceID, environmentID)
	if err != nil {
		return err
	}
	for _, d := range domains {
		if strings.EqualFold(d.Hostname, host) {
			return nil
		}
	}
	return fmt.Errorf("app_url is not a domain of the service in this environment: %w", ErrInstanceUnverified)
}

func orgRecord(ctx context.Context, sys store.SystemStore, orgID string) (core.Org, error) {
	orgs, err := sys.ListOrgs(ctx)
	if err != nil {
		return core.Org{}, err
	}
	for _, o := range orgs {
		if o.ID == orgID {
			return o, nil
		}
	}
	return core.Org{}, core.ErrNotFound
}
