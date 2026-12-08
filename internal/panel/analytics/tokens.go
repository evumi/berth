package analytics

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

const (
	clientAssertionType = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"
	defaultAccessTTL    = time.Hour
	staleRefreshAge     = 7 * 24 * time.Hour
)

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
}

// exchange posts form to the token endpoint with the provider's client authentication. A
// protocol error comes back in tokenResponse.Error; the error result is for transport and
// malformed responses only.
func (s *Service) exchange(ctx context.Context, orgID string, prov *core.AnalyticsProvider, meta providerMeta, form url.Values) (tokenResponse, error) {
	var out tokenResponse
	status, b, err := s.clientPost(ctx, orgID, prov, meta.TokenEndpoint, form)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return out, fmt.Errorf("evumi token response (status %d): %w (%v)", status, ErrProviderUnavailable, err)
	}
	if out.Error == "" && (status != http.StatusOK || out.AccessToken == "") {
		return out, fmt.Errorf("evumi token endpoint: status %d: %w", status, ErrProviderUnavailable)
	}
	return out, nil
}

// clientPost posts form to an Evumi endpoint, authenticated as the provider's client. It returns
// the status and the body; only transport failures are errors.
func (s *Service) clientPost(ctx context.Context, orgID string, prov *core.AnalyticsProvider, endpoint string, form url.Values) (int, []byte, error) {
	client, err := s.clientFor(prov)
	if err != nil {
		return 0, nil, err
	}
	hdr := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Accept": {"application/json"}}
	switch prov.ClientAuth {
	case "private_key_jwt":
		if s.cfg.Signer == nil {
			return 0, nil, fmt.Errorf("analytics signer is not configured: %w", ErrProviderUnavailable)
		}
		assertion, err := s.cfg.Signer.ClientAssertion(ctx, prov.ClientID, endpoint, s.now())
		if err != nil {
			return 0, nil, fmt.Errorf("analytics client assertion: %w (%v)", ErrProviderUnavailable, err)
		}
		form.Set("client_id", prov.ClientID)
		form.Set("client_assertion_type", clientAssertionType)
		form.Set("client_assertion", assertion)
	default:
		secret, err := s.open(ctx, orgID, purposeClient, prov.ID, prov.ClientSecretCipher, prov.ClientSecretNonce)
		if err != nil {
			return 0, nil, fmt.Errorf("analytics client secret: %w (%v)", ErrProviderUnavailable, err)
		}
		basic := url.QueryEscape(prov.ClientID) + ":" + url.QueryEscape(secret)
		hdr.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(basic)))
	}
	status, b, err := do(ctx, client, http.MethodPost, endpoint, hdr, strings.NewReader(form.Encode()), discoveryLimit)
	if err != nil {
		return 0, nil, fmt.Errorf("evumi endpoint: %w (%v)", ErrProviderUnavailable, err)
	}
	return status, b, nil
}

// token returns a usable access token for the connection. It refreshes when the token is close
// to expiry or when force is set. Concurrent callers for one connection share one refresh.
func (s *Service) token(ctx context.Context, orgID, connID string, force bool) (string, error) {
	v, err, _ := s.flight.Do(orgID+"|"+connID, func() (any, error) {
		return s.refreshIfNeeded(context.WithoutCancel(ctx), orgID, connID, force)
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

// refreshIfNeeded reloads the connection first, so a caller that waited on another refresh
// reuses its result instead of spending the rotated refresh token again.
func (s *Service) refreshIfNeeded(ctx context.Context, orgID, connID string, force bool) (string, error) {
	os := s.cfg.Store.Org(orgID)
	conn, err := os.AnalyticsConnection(ctx, connID)
	if err != nil {
		return "", err
	}
	if conn.Status != core.AnalyticsConnectionActive {
		return "", ErrReauthRequired
	}
	if !force && len(conn.AccessCipher) > 0 && s.now().Before(conn.AccessExpiresAt.Add(-refreshSkew)) {
		return s.open(ctx, orgID, purposeAccess, connID, conn.AccessCipher, conn.AccessNonce)
	}
	prov, err := os.AnalyticsProvider(ctx, conn.ProviderID)
	if err != nil {
		return "", err
	}
	meta, err := providerMetaOf(prov)
	if err != nil {
		return "", err
	}
	refresh, err := s.open(ctx, orgID, purposeRefresh, connID, conn.RefreshCipher, conn.RefreshNonce)
	if err != nil {
		return "", fmt.Errorf("analytics refresh token: %w (%v)", ErrProviderUnavailable, err)
	}
	out, err := s.exchange(ctx, orgID, prov, meta, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
		"resource":      {meta.Resource},
	})
	if err != nil {
		return "", err
	}
	if out.Error == problemInvalidGrant || out.Error == problemInvalidTarget || out.Error == problemUnauthorized {
		if err := os.SetAnalyticsConnectionState(ctx, connID, core.AnalyticsConnectionReauth, out.Error); err != nil {
			return "", err
		}
		return "", ErrReauthRequired
	}
	if out.Error != "" || out.RefreshToken == "" {
		return "", fmt.Errorf("evumi refresh response (oauth_error=%q, has_refresh=%v): %w", snippet([]byte(out.Error)), out.RefreshToken != "", ErrProviderUnavailable)
	}
	// The rotated refresh token is persisted in the same write as the access token, before the
	// access token is returned for use.
	if conn.RefreshCipher, conn.RefreshNonce, err = s.seal(ctx, orgID, purposeRefresh, connID, out.RefreshToken); err != nil {
		return "", err
	}
	if conn.AccessCipher, conn.AccessNonce, err = s.seal(ctx, orgID, purposeAccess, connID, out.AccessToken); err != nil {
		return "", err
	}
	conn.AccessExpiresAt = s.now().Add(expiresIn(out.ExpiresIn))
	conn.RefreshedAt = s.now()
	if err := os.SetAnalyticsConnectionTokens(ctx, conn); err != nil {
		return "", err
	}
	return out.AccessToken, nil
}

// RefreshStale refreshes active connections whose refresh token was last used more than seven
// days ago, keeping Evumi's idle window from lapsing. Failures are recorded on the connection.
func (s *Service) RefreshStale(ctx context.Context) error {
	orgs, err := s.cfg.Store.System().ListOrgs(ctx)
	if err != nil {
		return err
	}
	cutoff := s.now().Add(-staleRefreshAge)
	var errs []error
	for _, o := range orgs {
		conns, err := s.cfg.Store.Org(o.ID).AnalyticsConnections(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, c := range conns {
			if c.Status != core.AnalyticsConnectionActive || !c.RefreshedAt.Before(cutoff) {
				continue
			}
			if _, err := s.token(ctx, o.ID, c.ID, true); err != nil && !errors.Is(err, ErrReauthRequired) {
				errs = append(errs, fmt.Errorf("refresh connection %s: %w", c.ID, err))
			}
		}
	}
	return errors.Join(errs...)
}

// markReauth records that a connection needs the user to connect again.
func (s *Service) markReauth(ctx context.Context, orgID, connID, problem string) error {
	return s.cfg.Store.Org(orgID).SetAnalyticsConnectionState(ctx, connID, core.AnalyticsConnectionReauth, problem)
}

func (s *Service) open(ctx context.Context, orgID, purpose, id string, ct, nonce []byte) (string, error) {
	pt, err := s.cfg.Box.OpenOrgSecret(ctx, orgID, purpose, id, ct, nonce)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", purpose, err)
	}
	return string(pt), nil
}

func (s *Service) seal(ctx context.Context, orgID, purpose, id, value string) (ct, nonce []byte, err error) {
	ct, nonce, err = s.cfg.Box.SealOrgSecret(ctx, orgID, purpose, id, []byte(value))
	if err != nil {
		return nil, nil, fmt.Errorf("seal %s: %w", purpose, err)
	}
	return ct, nonce, nil
}

func expiresIn(sec int64) time.Duration {
	if sec <= 0 {
		return defaultAccessTTL
	}
	return time.Duration(sec) * time.Second
}
