package secrets

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/evumi/berth/internal/core"
)

type integClock struct{ t time.Time }

func (c *integClock) Now() time.Time          { return c.t }
func (c *integClock) advance(d time.Duration) { c.t = c.t.Add(d) }

type integSettings struct{ m map[string][]byte }

func newIntegSettings() *integSettings { return &integSettings{m: map[string][]byte{}} }

func (s *integSettings) SystemSetting(_ context.Context, key string) ([]byte, error) {
	if v, ok := s.m[key]; ok {
		return v, nil
	}
	return nil, core.ErrNotFound
}

func (s *integSettings) PutSystemSetting(_ context.Context, key string, value []byte) error {
	s.m[key] = append([]byte(nil), value...)
	return nil
}

func testBox(t *testing.T, kekByte byte) *Box {
	t.Helper()
	b, err := New(bytes.Repeat([]byte{kekByte}, keySize), nil)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func jwksKeys(t *testing.T, raw []byte) []jose.JSONWebKey {
	t.Helper()
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(raw, &set); err != nil {
		t.Fatal(err)
	}
	return set.Keys
}

func jwksKIDs(t *testing.T, raw []byte) []string {
	t.Helper()
	var kids []string
	for _, k := range jwksKeys(t, raw) {
		kids = append(kids, k.KeyID)
	}
	return kids
}

func newSigner(t *testing.T, b *Box, st *integSettings, clk *integClock) *IntegrationSigner {
	t.Helper()
	s, err := b.IntegrationSigner(context.Background(), st, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestIntegrationKeysPersistAndNeedTheKEK(t *testing.T) {
	ctx := context.Background()
	clk := &integClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	st := newIntegSettings()
	b := testBox(t, 9)

	s := newSigner(t, b, st, clk)
	before, err := s.JWKS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := s.Sign(ctx, map[string]any{"sub": "x"})
	if err != nil {
		t.Fatal(err)
	}

	reloaded := newSigner(t, b, st, clk)
	after, err := reloaded.JWKS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("JWKS changed across reload:\n%s\n%s", before, after)
	}
	if _, err := jwt.ParseSigned(tok, []jose.SignatureAlgorithm{jose.ES256}); err != nil {
		t.Fatal(err)
	}

	stored := st.m[integrationSettingKey]
	for _, k := range []*ecdsa.PrivateKey{s.current.priv, s.next.priv} {
		der, err := x509.MarshalECPrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		scalar, err := k.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		// Check the fixed-width scalar and its minimal form (no leading zero bytes).
		if bytes.Contains(stored, der) || bytes.Contains(stored, scalar) || bytes.Contains(stored, bytes.TrimLeft(scalar, "\x00")) {
			t.Fatal("stored settings contain a plaintext private key")
		}
	}

	wrong := testBox(t, 8)
	_, err = wrong.IntegrationSigner(ctx, st, clk.Now)
	if !errors.Is(err, ErrDecrypt) {
		t.Fatalf("load with another KEK: %v, want ErrDecrypt", err)
	}
	scalar, scalarErr := s.current.priv.Bytes()
	if scalarErr != nil {
		t.Fatal(scalarErr)
	}
	fixed := hex.EncodeToString(scalar)
	if strings.Contains(err.Error(), fixed) || strings.Contains(err.Error(), strings.TrimLeft(fixed, "0")) {
		t.Fatal("error leaks key material")
	}
}

func TestJWKSPublishesCurrentAndNextWithoutPrivateMaterial(t *testing.T) {
	ctx := context.Background()
	clk := &integClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	s := newSigner(t, testBox(t, 1), newIntegSettings(), clk)

	raw, err := s.JWKS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var generic struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	if len(generic.Keys) != 2 {
		t.Fatalf("keys = %d, want 2", len(generic.Keys))
	}
	for _, k := range generic.Keys {
		if _, ok := k["d"]; ok {
			t.Fatal("JWKS publishes a private scalar")
		}
		want := map[string]string{"kty": "EC", "crv": "P-256", "use": "sig", "alg": "ES256"}
		for field, v := range want {
			if k[field] != v {
				t.Errorf("%s = %v, want %s", field, k[field], v)
			}
		}
		for _, field := range []string{"kid", "x", "y"} {
			if s, _ := k[field].(string); s == "" {
				t.Errorf("%s missing", field)
			}
		}
	}
	if kids := jwksKIDs(t, raw); kids[0] == kids[1] {
		t.Fatal("current and next share a kid")
	}
}

func TestClientAssertionVerifiesAgainstJWKS(t *testing.T) {
	ctx := context.Background()
	clk := &integClock{t: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
	s := newSigner(t, testBox(t, 2), newIntegSettings(), clk)

	now := clk.Now()
	tok, err := s.ClientAssertion(ctx, "berth-client", "https://evumi.example/token", now)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := jwt.ParseSigned(tok, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	if got := parsed.Headers[0].Algorithm; got != string(jose.ES256) {
		t.Fatalf("alg = %s", got)
	}
	kid := parsed.Headers[0].KeyID
	raw, err := s.JWKS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keys := jwksKeys(t, raw)
	var pub jose.JSONWebKey
	for _, k := range keys {
		if k.KeyID == kid {
			pub = k
		}
	}
	if pub.Key == nil {
		t.Fatalf("kid %s not in JWKS", kid)
	}
	var c jwt.Claims
	if err := parsed.Claims(pub.Key, &c); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if c.Issuer != "berth-client" || c.Subject != "berth-client" {
		t.Errorf("iss/sub = %s/%s", c.Issuer, c.Subject)
	}
	if len(c.Audience) != 1 || c.Audience[0] != "https://evumi.example/token" {
		t.Errorf("aud = %v", c.Audience)
	}
	if c.ID == "" {
		t.Error("jti empty")
	}
	if got := c.Expiry.Time().Sub(now); got != 5*time.Minute {
		t.Errorf("exp - now = %v, want 5m", got)
	}
	if got := c.IssuedAt.Time().Unix(); got != now.Unix() {
		t.Errorf("iat = %d, want %d", got, now.Unix())
	}
	tok2, err := s.ClientAssertion(ctx, "berth-client", "https://evumi.example/token", now)
	if err != nil {
		t.Fatal(err)
	}
	if tok2 == tok {
		t.Error("assertions are identical; jti is not random")
	}
}

func TestIntegrationKeysRotateAfterNinetyDays(t *testing.T) {
	ctx := context.Background()
	day := 24 * time.Hour
	clk := &integClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	st := newIntegSettings()
	b := testBox(t, 3)
	s := newSigner(t, b, st, clk)

	raw, err := s.JWKS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	k0 := jwksKIDs(t, raw)
	c0, n0 := k0[0], k0[1]

	clk.advance(89 * day)
	raw, _ = s.JWKS(ctx)
	if got := jwksKIDs(t, raw); got[0] != c0 || got[1] != n0 {
		t.Fatalf("rotated before 90 days: %v", got)
	}

	clk.advance(1 * day)
	raw, err = s.JWKS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := jwksKIDs(t, raw)
	if got[0] != n0 {
		t.Fatalf("current after 90 days = %s, want previous next %s", got[0], n0)
	}
	if got[1] == n0 || got[1] == c0 {
		t.Fatalf("new next kid %s reuses an old key", got[1])
	}
	n1 := got[1]

	tok, err := s.Sign(ctx, jwt.Claims{Subject: "after-rotation"})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := jwt.ParseSigned(tok, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Headers[0].KeyID != n0 {
		t.Fatalf("signed with kid %s, want %s", parsed.Headers[0].KeyID, n0)
	}

	reloaded := newSigner(t, b, st, clk)
	raw2, err := reloaded.JWKS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, raw2) {
		t.Fatal("rotated state not persisted")
	}

	clk.advance(200 * day)
	raw, err = s.JWKS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got = jwksKIDs(t, raw)
	if got[0] == n0 || got[0] == n1 {
		t.Fatalf("catch-up did not advance past two rotations: %v", got)
	}
}

func TestIntegrationSignerClockIsInjected(t *testing.T) {
	ctx := context.Background()
	clk := &integClock{t: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
	s := newSigner(t, testBox(t, 4), newIntegSettings(), clk)
	before := s.current.kid
	clk.advance(91 * 24 * time.Hour)
	if _, err := s.Sign(ctx, jwt.Claims{}); err != nil {
		t.Fatal(err)
	}
	if s.current.kid == before {
		t.Fatal("injected clock did not drive rotation")
	}
}
