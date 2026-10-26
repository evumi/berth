package gatetoken

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func key(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func pub(k ed25519.PrivateKey) []byte { return k.Public().(ed25519.PublicKey) }

func TestSignVerify(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cur, prev, other := key(t), key(t), key(t)
	keys := NewKeys(pub(cur), pub(prev))
	base := Claims{Type: TypeGate, Host: "web-pr-1.acme.preview.example.com", Org: "o1", Env: "e1", Sub: "u1",
		Email: "a@example.com", IAT: now.Unix(), Exp: now.Add(12 * time.Hour).Unix(), JTI: "j1"}

	sign := func(k ed25519.PrivateKey, c Claims) string {
		s, err := Sign(k, c)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	tampered := func() string {
		s := sign(cur, base)
		parts := strings.Split(s, ".")
		var c Claims
		b, _ := base64.RawURLEncoding.DecodeString(parts[1])
		_ = json.Unmarshal(b, &c)
		c.Host = "evil.example.com"
		b, _ = json.Marshal(c)
		return parts[0] + "." + base64.RawURLEncoding.EncodeToString(b) + "." + parts[2]
	}
	expired := base
	expired.Exp = now.Add(-time.Second).Unix()
	future := base
	future.IAT = now.Add(2 * time.Minute).Unix()
	bad := base
	bad.Type = "admin"
	noHost := base
	noHost.Host = ""
	share := base
	share.Type, share.Host, share.Email = TypeShare, "", ""

	cases := []struct {
		name string
		tok  string
		want error
	}{
		{"current key", sign(cur, base), nil},
		{"previous key (rotation)", sign(prev, base), nil},
		{"share", sign(cur, share), nil},
		{"unknown key", sign(other, base), ErrSignature},
		{"tampered claims", tampered(), ErrSignature},
		{"expired", sign(cur, expired), ErrExpired},
		{"issued in the future", sign(cur, future), ErrExpired},
		{"unknown type", sign(cur, bad), ErrMalformed},
		{"gate without host", sign(cur, noHost), ErrMalformed},
		{"empty", "", ErrMalformed},
		{"no prefix", strings.TrimPrefix(sign(cur, base), "v1."), ErrMalformed},
		{"extra segment", sign(cur, base) + ".x", ErrMalformed},
		{"too long", "v1." + strings.Repeat("a", MaxLen), ErrMalformed},
		{"garbage", "v1.!!!.???", ErrMalformed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Verify(tc.tok, keys, now)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if tc.want == nil && (c.Org != "o1" || c.KeyID == "") {
				t.Fatalf("claims = %+v", c)
			}
		})
	}
}

func TestSignatureDomainSeparated(t *testing.T) {
	// A raw Ed25519 signature over the claims segment alone (no domain prefix) must not verify.
	k := key(t)
	c := Claims{Type: TypeGate, Host: "h", Org: "o", Env: "e", JTI: "j", IAT: 1, Exp: 1 << 40, KeyID: KeyID(pub(k))}
	b, _ := json.Marshal(c)
	seg := base64.RawURLEncoding.EncodeToString(b)
	tok := "v1." + seg + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(k, []byte(seg)))
	if _, err := Verify(tok, NewKeys(pub(k)), time.Unix(2, 0)); !errors.Is(err, ErrSignature) {
		t.Fatalf("err = %v", err)
	}
}
