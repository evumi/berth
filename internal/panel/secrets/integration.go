package secrets

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/evumi/berth/internal/core"
)

const (
	integrationSettingKey   = "integration_signing_keys"
	integrationKeyLifetime  = 90 * 24 * time.Hour
	integrationAssertionTTL = 5 * time.Minute
)

// SettingStore is the system key-value store the integration keys persist in.
// store.SystemStore satisfies it.
type SettingStore interface {
	SystemSetting(ctx context.Context, key string) ([]byte, error)
	PutSystemSetting(ctx context.Context, key string, value []byte) error
}

type integrationKey struct {
	kid       string
	notBefore time.Time
	priv      *ecdsa.PrivateKey
}

type storedIntegrationKey struct {
	KID       string    `json:"kid"`
	NotBefore time.Time `json:"not_before"`
	Nonce     []byte    `json:"nonce"`
	CT        []byte    `json:"ct"`
}

type storedIntegrationState struct {
	Current storedIntegrationKey `json:"current"`
	Next    storedIntegrationKey `json:"next"`
}

// IntegrationSigner signs Berth's integration tokens (Evumi private_key_jwt assertions) with a
// system ES256 key set. The current key signs; the next key is published in the JWKS ahead of
// time so verifiers can fetch it before it becomes current. Each key is active for
// integrationKeyLifetime. Private keys are sealed with the KEK and stored in the system settings.
type IntegrationSigner struct {
	box      *Box
	settings SettingStore
	now      func() time.Time

	mu            sync.Mutex
	current, next integrationKey
}

// IntegrationSigner loads the integration key set from settings, or creates it on first use.
// now is the clock; nil means time.Now.
func (b *Box) IntegrationSigner(ctx context.Context, settings SettingStore, now func() time.Time) (*IntegrationSigner, error) {
	if now == nil {
		now = time.Now
	}
	s := &IntegrationSigner{box: b, settings: settings, now: now}
	raw, err := settings.SystemSetting(ctx, integrationSettingKey)
	if errors.Is(err, core.ErrNotFound) {
		t := now().UTC()
		cur, err := newIntegrationKey(t)
		if err != nil {
			return nil, err
		}
		nxt, err := newIntegrationKey(t.Add(integrationKeyLifetime))
		if err != nil {
			return nil, err
		}
		if err := s.save(ctx, cur, nxt); err != nil {
			return nil, err
		}
		s.current, s.next = cur, nxt
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("integration signing keys: %w", err)
	}
	var st storedIntegrationState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("integration signing keys: %w", err)
	}
	if s.current, err = b.openIntegrationKey(st.Current); err != nil {
		return nil, err
	}
	if s.next, err = b.openIntegrationKey(st.Next); err != nil {
		return nil, err
	}
	return s, nil
}

// Sign returns a compact JWS over claims, signed by the current key (alg ES256, kid of that key).
func (s *IntegrationSigner) Sign(ctx context.Context, claims any) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.rotateLocked(ctx); err != nil {
		return "", err
	}
	signer, err := jose.NewSigner(jose.SigningKey{
		Algorithm: jose.ES256,
		Key:       jose.JSONWebKey{Key: s.current.priv, KeyID: s.current.kid},
	}, nil)
	if err != nil {
		return "", fmt.Errorf("integration signer: %w", err)
	}
	tok, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		return "", fmt.Errorf("integration sign: %w", err)
	}
	return tok, nil
}

// JWKS returns the public key set {"keys": [current, next]} as JSON. It holds no private material.
func (s *IntegrationSigner) JWKS(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.rotateLocked(ctx); err != nil {
		return nil, err
	}
	set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{publicJWK(s.current), publicJWK(s.next)}}
	return json.Marshal(set)
}

// ClientAssertion returns a private_key_jwt client assertion for clientID: iss and sub are the
// client id, aud is the token endpoint, jti is random, valid for five minutes from now.
func (s *IntegrationSigner) ClientAssertion(ctx context.Context, clientID, audience string, now time.Time) (string, error) {
	if clientID == "" || audience == "" {
		return "", fmt.Errorf("client assertion needs a client id and an audience: %w", core.ErrInvalid)
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", fmt.Errorf("client assertion id: %w", err)
	}
	return s.Sign(ctx, jwt.Claims{
		Issuer:   clientID,
		Subject:  clientID,
		Audience: jwt.Audience{audience},
		ID:       base64.RawURLEncoding.EncodeToString(id[:]),
		IssuedAt: jwt.NewNumericDate(now),
		Expiry:   jwt.NewNumericDate(now.Add(integrationAssertionTTL)),
	})
}

// rotateLocked advances the key set while the current key has reached its lifetime. The new
// state is persisted before it replaces the in-memory state, so a failed write changes nothing.
func (s *IntegrationSigner) rotateLocked(ctx context.Context) error {
	now := s.now()
	cur, nxt := s.current, s.next
	rotated := false
	for !now.Before(cur.notBefore.Add(integrationKeyLifetime)) {
		cur = nxt
		k, err := newIntegrationKey(cur.notBefore.Add(integrationKeyLifetime))
		if err != nil {
			return err
		}
		nxt = k
		rotated = true
	}
	if !rotated {
		return nil
	}
	if err := s.save(ctx, cur, nxt); err != nil {
		return err
	}
	s.current, s.next = cur, nxt
	return nil
}

func (s *IntegrationSigner) save(ctx context.Context, cur, nxt integrationKey) error {
	c, err := s.box.sealIntegrationKey(cur)
	if err != nil {
		return err
	}
	n, err := s.box.sealIntegrationKey(nxt)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(storedIntegrationState{Current: c, Next: n})
	if err != nil {
		return fmt.Errorf("integration signing keys: %w", err)
	}
	if err := s.settings.PutSystemSetting(ctx, integrationSettingKey, raw); err != nil {
		return fmt.Errorf("integration signing keys: %w", err)
	}
	return nil
}

func newIntegrationKey(notBefore time.Time) (integrationKey, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return integrationKey{}, fmt.Errorf("integration key: %w", err)
	}
	kid, err := integrationKID(&priv.PublicKey)
	if err != nil {
		return integrationKey{}, err
	}
	return integrationKey{kid: kid, notBefore: notBefore.UTC(), priv: priv}, nil
}

func integrationKID(pub *ecdsa.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("integration key id: %w", err)
	}
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:8]), nil
}

func integrationKeyAAD(kid string) []byte { return []byte("berth-integration-key|" + kid) }

func (b *Box) sealIntegrationKey(k integrationKey) (storedIntegrationKey, error) {
	der, err := x509.MarshalECPrivateKey(k.priv)
	if err != nil {
		return storedIntegrationKey{}, fmt.Errorf("integration key: %w", err)
	}
	defer clear(der)
	nonce, ct, err := seal(b.kek, der, integrationKeyAAD(k.kid))
	if err != nil {
		return storedIntegrationKey{}, err
	}
	return storedIntegrationKey{KID: k.kid, NotBefore: k.notBefore, Nonce: nonce, CT: ct}, nil
}

func (b *Box) openIntegrationKey(sk storedIntegrationKey) (integrationKey, error) {
	der, err := open(b.kek, sk.Nonce, sk.CT, integrationKeyAAD(sk.KID))
	if err != nil {
		return integrationKey{}, fmt.Errorf("integration signing key %s: %w", sk.KID, err)
	}
	defer clear(der)
	priv, err := x509.ParseECPrivateKey(der)
	if err != nil {
		return integrationKey{}, fmt.Errorf("integration signing key %s: %w", sk.KID, ErrDecrypt)
	}
	kid, err := integrationKID(&priv.PublicKey)
	if err != nil {
		return integrationKey{}, err
	}
	if kid != sk.KID || priv.Curve != elliptic.P256() {
		return integrationKey{}, fmt.Errorf("integration signing key %s: %w", sk.KID, ErrDecrypt)
	}
	return integrationKey{kid: sk.KID, notBefore: sk.NotBefore.UTC(), priv: priv}, nil
}

func publicJWK(k integrationKey) jose.JSONWebKey {
	return jose.JSONWebKey{Key: &k.priv.PublicKey, KeyID: k.kid, Algorithm: string(jose.ES256), Use: "sig"}
}
