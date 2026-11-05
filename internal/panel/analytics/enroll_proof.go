package analytics

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/evumi/berth/internal/core"
)

const (
	proofMaxAge = 60 * time.Second
	proofSkew   = 5 * time.Second
)

// wellKnown is the discovery document with the enrollment proof for the requested nonce.
type wellKnown struct {
	discovery
	EnrollmentProof string `json:"enrollment_proof"`
}

type proofClaims struct {
	Nonce      string `json:"nonce"`
	InstanceID string `json:"instance_id"`
	AppURL     string `json:"app_url"`
	IAT        int64  `json:"iat"`
}

// enrollOrigin returns the normalized origin and its host. Ports other than 443 are refused,
// because the ingress serves every domain on the default port only.
func enrollOrigin(raw string) (origin, host string, err error) {
	origin, err = normalizeOrigin(raw)
	if err != nil {
		return "", "", err
	}
	u, err := url.Parse(origin)
	if err != nil || u.Port() != "" {
		return "", "", fmt.Errorf("evumi app_url must use the default https port: %w", core.ErrInvalid)
	}
	return origin, u.Hostname(), nil
}

// parseInstanceKey accepts only a public P-256 key, the one ES256 proofs are checked against.
func parseInstanceKey(raw json.RawMessage) (*ecdsa.PublicKey, error) {
	var jwk jose.JSONWebKey
	if err := json.Unmarshal(raw, &jwk); err != nil {
		return nil, fmt.Errorf("instance_key is not a JWK: %w", core.ErrInvalid)
	}
	pub, ok := jwk.Key.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, fmt.Errorf("instance_key must be a public P-256 key: %w", core.ErrInvalid)
	}
	return pub, nil
}

// fetchWellKnown reads the instance's discovery document through Berth's own ingress, so the
// request reaches the domain's service the way a browser's would.
func (s *Service) fetchWellKnown(ctx context.Context, origin, nonce string) (wellKnown, error) {
	if s.cfg.Ingress == nil {
		return wellKnown{}, fmt.Errorf("analytics ingress is not configured: %w", ErrProviderUnavailable)
	}
	u := origin + "/.well-known/evumi?enrollment_nonce=" + url.QueryEscape(nonce)
	status, b, err := do(ctx, s.cfg.Ingress, http.MethodGet, u, http.Header{"Accept": {"application/json"}}, nil, discoveryLimit)
	if err != nil {
		return wellKnown{}, fmt.Errorf("evumi discovery through ingress: %w", ErrProviderUnavailable)
	}
	if status != http.StatusOK {
		return wellKnown{}, fmt.Errorf("evumi discovery through ingress: status %d: %w", status, ErrInstanceUnverified)
	}
	var doc wellKnown
	if err := json.Unmarshal(b, &doc); err != nil {
		return wellKnown{}, fmt.Errorf("evumi discovery: %w", ErrInstanceUnverified)
	}
	return doc, nil
}

func checkWellKnown(doc discovery, instanceID, origin string) error {
	if doc.InstanceID != instanceID {
		return fmt.Errorf("evumi discovery names another instance: %w", ErrInstanceUnverified)
	}
	appOrigin, err := normalizeOrigin(doc.AppURL)
	if err != nil || appOrigin != origin {
		return fmt.Errorf("evumi app_url does not match the address: %w", ErrInstanceUnverified)
	}
	if !slices.ContainsFunc(doc.SDKAPI.Versions, func(v string) bool { return strings.HasPrefix(v, "1.") }) {
		return ErrUnsupportedVersion
	}
	return nil
}

// verifyEnrollmentProof checks the ES256 proof signed by the instance key: the nonce, instance and
// origin must be the ones this request asked for, and the proof must be fresh.
func verifyEnrollmentProof(proof, nonce, instanceID, origin string, key *ecdsa.PublicKey, now time.Time) error {
	jws, err := jose.ParseSigned(proof, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return fmt.Errorf("enrollment proof: %w", ErrInstanceUnverified)
	}
	payload, err := jws.Verify(key)
	if err != nil {
		return fmt.Errorf("enrollment proof signature: %w", ErrInstanceUnverified)
	}
	var c proofClaims
	if err := json.Unmarshal(payload, &c); err != nil {
		return fmt.Errorf("enrollment proof claims: %w", ErrInstanceUnverified)
	}
	issued := time.Unix(c.IAT, 0)
	age := now.Sub(issued)
	if c.Nonce != nonce || c.InstanceID != instanceID || c.AppURL != origin || age > proofMaxAge || age < -proofSkew {
		return fmt.Errorf("enrollment proof does not match the request: %w", ErrInstanceUnverified)
	}
	return nil
}

// enrollMetadata reads the authorization server metadata through the ingress and keeps the same
// secret-free fields that external providers cache.
func (s *Service) enrollMetadata(ctx context.Context, doc discovery, origin string) (providerMeta, error) {
	asOrigin, err := normalizeOrigin(doc.OAuth.AuthorizationServer)
	if err != nil || asOrigin != origin {
		return providerMeta{}, fmt.Errorf("evumi authorization server is not on the instance: %w", ErrInstanceUnverified)
	}
	var as asMetadata
	if err := s.getJSON(ctx, s.cfg.Ingress, doc.OAuth.AuthorizationServer, &as); err != nil {
		return providerMeta{}, fmt.Errorf("evumi authorization server: %w", ErrProviderUnavailable)
	}
	if as.Issuer != doc.Issuer || as.AuthorizationEndpoint == "" || as.TokenEndpoint == "" {
		return providerMeta{}, fmt.Errorf("evumi authorization server does not match discovery: %w", ErrProviderUnavailable)
	}
	if err := endpointsOnOrigin(origin, doc, as); err != nil {
		return providerMeta{}, fmt.Errorf("%w: %w", err, ErrInstanceUnverified)
	}
	return providerMeta{
		Issuer:                doc.Issuer,
		AuthorizationEndpoint: as.AuthorizationEndpoint,
		TokenEndpoint:         as.TokenEndpoint,
		RegistrationEndpoint:  as.RegistrationEndpoint,
		RevocationEndpoint:    as.RevocationEndpoint,
		SDKBase:               doc.SDKAPI.Base,
		Resource:              doc.OAuth.Resource,
		FetchedAt:             s.now(),
	}, nil
}
