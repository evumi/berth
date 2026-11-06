package analytics

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// ConnectRequest starts an authorization for one production environment of a service.
// DataDomain is the site hint chosen by the caller from the environment's domains.
type ConnectRequest struct {
	OrgID         string
	OrgName       string
	UserID        string
	ServiceID     string
	EnvironmentID string
	ProviderID    string
	URL           string
	Scopes        []string
	ReturnTo      string
	DataDomain    string
	// Timezone (IANA, validated) is used if the callback creates the site.
	Timezone string
}

var allowedScopes = []string{scopeReports, scopeSites}

// Connect returns the Evumi authorization URL for the request and stores the transaction that
// the callback will consume.
func (s *Service) Connect(ctx context.Context, req ConnectRequest) (string, error) {
	if !isLocalPath(req.ReturnTo) {
		return "", fmt.Errorf("return address must be a relative path: %w", core.ErrInvalid)
	}
	if s.panelURL() == "" {
		return "", errors.New("analytics: the panel URL is not set")
	}
	org := s.cfg.Store.Org(req.OrgID)
	if _, err := tracked(ctx, org, req.ServiceID, req.EnvironmentID); err != nil {
		return "", err
	}
	scopes, err := requestedScopes(req.Scopes)
	if err != nil {
		return "", err
	}
	prov, err := s.connectProvider(ctx, req)
	if err != nil {
		return "", err
	}
	if prov.Status != core.AnalyticsProviderActive {
		return "", fmt.Errorf("analytics provider %s is %s: %w", prov.ID, prov.Status, ErrProviderUnavailable)
	}
	meta, err := providerMetaOf(prov)
	if err != nil {
		return "", err
	}
	state, err := randomToken(32)
	if err != nil {
		return "", err
	}
	verifier, err := randomToken(32)
	if err != nil {
		return "", err
	}
	hash := stateHash(state)
	ct, nonce, err := s.seal(ctx, req.OrgID, purposePKCE, hashID(hash), verifier)
	if err != nil {
		return "", err
	}
	tx := &core.AnalyticsAuthTx{
		StateHash:     hash,
		OrgID:         req.OrgID,
		UserID:        req.UserID,
		ServiceID:     req.ServiceID,
		EnvironmentID: req.EnvironmentID,
		ProviderID:    prov.ID,
		PKCECipher:    ct,
		PKCENonce:     nonce,
		Scopes:        strings.Join(scopes, " "),
		DataDomain:    req.DataDomain,
		Timezone:      req.Timezone,
		ReturnTo:      req.ReturnTo,
		ExpiresAt:     s.now().Add(authTxTTL),
	}
	if err := s.cfg.Store.System().CreateAnalyticsAuthTx(ctx, tx); err != nil {
		return "", err
	}
	return s.authorizeURL(meta, prov, state, verifier, tx)
}

func (s *Service) connectProvider(ctx context.Context, req ConnectRequest) (*core.AnalyticsProvider, error) {
	org := s.cfg.Store.Org(req.OrgID)
	if req.ProviderID != "" {
		return org.AnalyticsProvider(ctx, req.ProviderID)
	}
	return s.providerForURL(ctx, req.OrgID, req.OrgName, req.URL)
}

func (s *Service) authorizeURL(meta providerMeta, prov *core.AnalyticsProvider, state, verifier string, tx *core.AnalyticsAuthTx) (string, error) {
	u, err := url.Parse(meta.AuthorizationEndpoint)
	if err != nil {
		return "", fmt.Errorf("evumi authorization endpoint: %w", ErrProviderUnavailable)
	}
	sum := sha256.Sum256([]byte(verifier))
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", prov.ClientID)
	q.Set("redirect_uri", s.panelURL()+panelCallbackPath)
	q.Set("scope", tx.Scopes)
	q.Set("state", state)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	q.Set("code_challenge_method", "S256")
	q.Set("resource", meta.Resource)
	// Evumi links the code to a per-domain grant only on its consent page; a remembered consent
	// would skip it and issue a token with no grant, which /grant then rejects.
	q.Set("prompt", "consent")
	if tx.DataDomain != "" {
		q.Set("evumi_site_hint", tx.DataDomain)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func requestedScopes(in []string) ([]string, error) {
	if len(in) == 0 {
		in = []string{scopeReports, scopeSites}
	}
	out := []string{scopeOffline}
	for _, sc := range in {
		if !slices.Contains(allowedScopes, sc) {
			return nil, fmt.Errorf("unknown analytics scope %q: %w", sc, core.ErrInvalid)
		}
		if !slices.Contains(out, sc) {
			out = append(out, sc)
		}
	}
	return out, nil
}

// isLocalPath accepts a same-origin absolute path and rejects protocol-relative and backslash forms.
func isLocalPath(p string) bool {
	return strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//") && !strings.Contains(p, "\\")
}

func stateHash(state string) []byte {
	sum := sha256.Sum256([]byte(state))
	return sum[:]
}

// hashID names a transaction's sealed secrets by its state hash, which the callback can recompute.
func hashID(h []byte) string { return hex.EncodeToString(h) }
