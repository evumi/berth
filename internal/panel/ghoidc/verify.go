// Package ghoidc verifies GitHub Actions OIDC tokens. Callers must authorize the
// returned workflow/repository claims and consume jti atomically to prevent replay.
package ghoidc

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const (
	cacheTTL        = time.Hour
	refreshInterval = time.Minute
	clockSkew       = time.Minute
	maxLifetime     = 10 * time.Minute
	fetchTimeout    = 5 * time.Second
	maxJWKSBytes    = 1 << 20
	maxTokenBytes   = 64 << 10
)

// Config contains trusted configuration, never values derived from a token.
// Production callers must select a trusted HTTPS JWKSURL. HTTP is supported for
// local tests. Neither issuer discovery nor token-supplied key URLs are followed.
// Now must be safe for concurrent calls; nil uses time.Now.
type Config struct {
	Issuer  string
	JWKSURL string
	Client  *http.Client
	Now     func() time.Time
}

// Claims are authenticated only after Verify succeeds. GitHub IDs are strings
// to preserve their full precision. Optional claims remain empty when absent.
type Claims struct {
	jwt.Claims
	Repository        string `json:"repository"`
	RepositoryID      string `json:"repository_id"`
	RepositoryOwnerID string `json:"repository_owner_id"`
	WorkflowRef       string `json:"workflow_ref"`
	JobWorkflowRef    string `json:"job_workflow_ref"`
	EventName         string `json:"event_name"`
	Ref               string `json:"ref"`
	SHA               string `json:"sha"`
	Actor             string `json:"actor"`
	// Environment is the job's deployment environment, "" when it has none.
	Environment       string `json:"environment"`
	RunID             string `json:"run_id"`
	RunAttempt        string `json:"run_attempt"`
	RunnerEnvironment string `json:"runner_environment"`
}

// Verifier is safe for concurrent use. Its cache is bounded by the JWKS response
// size; unknown key IDs never create cache entries.
type Verifier struct {
	issuer, jwksURL string
	client          *http.Client
	now             func() time.Time
	gate            chan struct{}
	keys            map[string]*rsa.PublicKey
	expires         time.Time
	lastAttempt     time.Time
	attempted       bool
}

func New(cfg Config) (*Verifier, error) {
	if strings.TrimSpace(cfg.Issuer) == "" {
		return nil, errors.New("ghoidc: issuer is required")
	}
	u, err := url.Parse(cfg.JWKSURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" {
		return nil, errors.New("ghoidc: invalid trusted JWKS URL")
	}
	client := http.Client{}
	if cfg.Client != nil {
		client = *cfg.Client
	}
	// A redirect must not turn the trusted endpoint into another source of keys.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Verifier{issuer: cfg.Issuer, jwksURL: cfg.JWKSURL, client: &client, now: cfg.Now, gate: make(chan struct{}, 1)}, nil
}

// Verify requires an exact issuer, exactly one matching audience, jti and all
// three time claims. It permits 60 seconds of clock skew, but no extension of the
// ten-minute issued lifetime. It does not implement callback authorization or
// replay storage. Errors never contain the token or its claims.
func (v *Verifier) Verify(ctx context.Context, rawToken, expectedAudience string) (*Claims, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if expectedAudience == "" || len(rawToken) > maxTokenBytes || strings.Count(rawToken, ".") != 2 {
		return nil, errors.New("ghoidc: invalid token or audience")
	}
	token, err := jwt.ParseSigned(rawToken, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil || len(token.Headers) != 1 || token.Headers[0].Algorithm != string(jose.RS256) || token.Headers[0].KeyID == "" {
		return nil, errors.New("ghoidc: invalid signing header")
	}
	key, err := v.key(ctx, token.Headers[0].KeyID)
	if err != nil {
		return nil, err
	}
	var claims Claims
	if err := token.Claims(key, &claims); err != nil {
		return nil, errors.New("ghoidc: invalid signature or claims")
	}
	if claims.Issuer != v.issuer || len(claims.Audience) != 1 || claims.Audience[0] != expectedAudience {
		return nil, errors.New("ghoidc: issuer or audience mismatch")
	}
	if strings.TrimSpace(claims.ID) == "" || claims.Expiry == nil || claims.NotBefore == nil || claims.IssuedAt == nil {
		return nil, errors.New("ghoidc: missing required claims")
	}
	now := v.now()
	exp, nbf, iat := claims.Expiry.Time(), claims.NotBefore.Time(), claims.IssuedAt.Time()
	if !exp.After(iat) || exp.Sub(iat) > maxLifetime || nbf.After(exp) ||
		!now.Before(exp.Add(clockSkew)) || nbf.After(now.Add(clockSkew)) || iat.After(now.Add(clockSkew)) {
		return nil, errors.New("ghoidc: invalid token times")
	}
	return &claims, nil
}

func (v *Verifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	// A channel lock lets callers abandon a queued refresh when their context ends.
	select {
	case v.gate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-v.gate }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := v.now()
	if key := v.keys[kid]; key != nil && now.Before(v.expires) {
		return key, nil
	}
	// Count failed attempts too, including cold-cache fetches, to bound requests
	// during outages or a flood of random kids. Never use an expired key on failure.
	if v.attempted && now.Sub(v.lastAttempt) < refreshInterval {
		return nil, errors.New("ghoidc: signing key unavailable (refresh throttled)")
	}
	v.lastAttempt, v.attempted = now, true
	keys, err := v.fetch(ctx)
	if err != nil {
		return nil, err
	}
	v.keys, v.expires = keys, v.now().Add(cacheTTL)
	if key := keys[kid]; key != nil {
		return key, nil
	}
	return nil, errors.New("ghoidc: unknown signing key")
}

func (v *Verifier) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.jwksURL, nil)
	if err != nil {
		return nil, errors.New("ghoidc: cannot create JWKS request")
	}
	resp, err := v.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("ghoidc: JWKS fetch: %w", ctx.Err())
		}
		return nil, errors.New("ghoidc: JWKS fetch failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ghoidc: JWKS HTTP status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBytes+1))
	if err != nil {
		return nil, errors.New("ghoidc: cannot read JWKS")
	}
	if len(body) > maxJWKSBytes {
		return nil, errors.New("ghoidc: JWKS response too large")
	}
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, errors.New("ghoidc: invalid JWKS")
	}
	keys := make(map[string]*rsa.PublicKey)
	for _, key := range set.Keys {
		public, ok := key.Key.(*rsa.PublicKey)
		if !ok || key.KeyID == "" || !key.Valid() || public.N.BitLen() < 2048 ||
			(key.Use != "" && key.Use != "sig") || (key.Algorithm != "" && key.Algorithm != string(jose.RS256)) {
			continue
		}
		if _, exists := keys[key.KeyID]; exists {
			return nil, errors.New("ghoidc: duplicate JWKS key ID")
		}
		keys[key.KeyID] = public
	}
	if len(keys) == 0 {
		return nil, errors.New("ghoidc: no usable signing keys")
	}
	return keys, nil
}
