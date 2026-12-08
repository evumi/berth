// Package analytics is Berth's OAuth client for Evumi, the analytics service. It resolves Evumi
// instances, runs the authorization-code flow with PKCE, keeps the connection tokens fresh and
// proxies Report API v1 cards for bound services. See docs/evumi-analytics/BERTH-INTEGRATION.md.
package analytics

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/store"
)

// Store is the part of store.Store the flow uses: tenant data through Org, system tables
// (auth transactions, memberships, signing settings) through System.
type Store interface {
	Org(orgID string) store.OrgStore
	System() store.SystemStore
}

// Box seals and opens org secrets that are not variables.
type Box interface {
	SealOrgSecret(ctx context.Context, orgID, purpose, id string, value []byte) (cipherText, nonce []byte, err error)
	OpenOrgSecret(ctx context.Context, orgID, purpose, id string, cipherText, nonce []byte) ([]byte, error)
}

// Signer makes private_key_jwt client assertions. secrets.IntegrationSigner satisfies it.
type Signer interface {
	ClientAssertion(ctx context.Context, clientID, audience string, now time.Time) (string, error)
}

// HTTPClient performs requests. Outbound is the SSRF guard (outbound.Client with NoRedirects);
// Ingress reaches managed instances through Berth's own ingress and may be nil until that exists.
type HTTPClient interface {
	Do(*http.Request) (*http.Response, error)
}

// Panel reports the public panel URL, used for redirect URIs and the JWKS location.
type Panel interface {
	Public() string
}

type Config struct {
	Store    Store
	Box      Box
	Signer   Signer
	Panel    Panel
	Outbound HTTPClient
	Ingress  HTTPClient
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

type Service struct {
	cfg     Config
	flight  singleflight.Group
	reports *reportGate
	collect sync.Mutex

	statusMu sync.Mutex
	statuses map[string]dataStatusEntry
}

func New(cfg Config) *Service {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{cfg: cfg, reports: newReportGate(cfg.Now), statuses: map[string]dataStatusEntry{}}
}

// Errors the API layer maps to HTTP codes with errors.Is.
var (
	ErrNotBound            = errors.New("analytics_not_bound")
	ErrReauthRequired      = errors.New("analytics_reauth_required")
	ErrProviderUnavailable = errors.New("analytics_provider_unavailable")
	ErrUnsupportedVersion  = errors.New("analytics_unsupported_version")
	ErrUnknownCard         = fmt.Errorf("unknown report card: %w", core.ErrNotFound)
	ErrRateLimited         = errors.New("rate_limited")
	// ErrProviderConflict means another provider row of the org already holds the instance ID
	// (a managed instance, or one at another address); it is never rewritten from discovery.
	ErrProviderConflict = errors.New("analytics_provider_conflict")
	// ErrStateInvalid means the callback names no usable transaction, so there is no return
	// address to redirect to.
	ErrStateInvalid = errors.New("analytics authorization state is unknown, used or expired")
)

const (
	panelCallbackPath = "/api/v1/analytics/oauth/callback"
	jwksPath          = "/api/v1/integrations/jwks.json"
	authTxTTL         = 10 * time.Minute
	refreshSkew       = time.Minute
	discoveryLimit    = 64 << 10
	reportBodyLimit   = 32 << 10
	reportRespLimit   = 2 << 20
	reportTimeout     = 15 * time.Second

	purposeClient  = "analytics-client"
	purposePKCE    = "analytics-pkce"
	purposeRefresh = "analytics-refresh"
	purposeAccess  = "analytics-access"

	problemInvalidGrant  = "invalid_grant"
	problemInvalidTarget = "invalid_target"
	problemUnauthorized  = "unauthorized"
)

// Scopes the OAuth request may ask for. offline_access is always added so Evumi issues a
// refresh token.
const (
	scopeReports = "reports:read"
	scopeSites   = "sites:write"
	scopeOffline = "offline_access"
)

// do performs one request and returns the status and the body, capped at limit bytes.
func do(ctx context.Context, c HTTPClient, method, u string, hdr http.Header, body io.Reader, limit int64) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return 0, nil, err
	}
	maps.Copy(req.Header, hdr)
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := outbound.ReadLimited(resp.Body, limit)
	return resp.StatusCode, b, err
}

// normalizeOrigin reduces a user-entered address to https://host[:port]. Only HTTPS is accepted.
func normalizeOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("evumi address must be an https URL: %w", core.ErrInvalid)
	}
	host := strings.ToLower(u.Hostname())
	if p := u.Port(); p != "" && p != "443" {
		host += ":" + p
	}
	return "https://" + host, nil
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (s *Service) now() time.Time { return s.cfg.Now().UTC() }

// clientFor picks the transport for a provider: managed instances through the ingress,
// external ones through the SSRF guard.
func (s *Service) clientFor(p *core.AnalyticsProvider) (HTTPClient, error) {
	if p.Kind == core.AnalyticsManaged {
		if s.cfg.Ingress == nil {
			return nil, fmt.Errorf("managed analytics provider %s: %w", p.ID, ErrProviderUnavailable)
		}
		return s.cfg.Ingress, nil
	}
	return s.cfg.Outbound, nil
}
