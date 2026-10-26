// Package gatetoken is the token format shared by the panel gate (signs) and the agent edge
// proxy (verifies): preview access after a panel login ("gate") and share links ("share").
//
//	v1.<base64url(JSON claims)>.<base64url(Ed25519 signature)>
//
// The signature covers "berth-gate-v1\x00" followed by the claims segment, so a signature made
// for anything else with the same key can never verify as a token. Claims carry the signing
// key id (kid) so edges can hold the current and the previous key during a rotation.
package gatetoken

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Token types.
const (
	TypeGate  = "gate"  // one hostname, one user, after a panel login
	TypeShare = "share" // one environment, anyone holding the link
)

// MaxLen bounds what Parse looks at (cookies and query parameters are attacker input).
const MaxLen = 2048

// Skew is the clock difference tolerated between the panel and an edge for iat.
const Skew = time.Minute

const (
	prefix = "v1."
	domain = "berth-gate-v1\x00"
)

// Claims are the token contents.
type Claims struct {
	Type  string `json:"typ"`
	KeyID string `json:"kid"`
	Host  string `json:"host,omitempty"` // gate tokens: the hostname it was issued for
	Org   string `json:"org"`
	Env   string `json:"env"`
	Sub   string `json:"sub,omitempty"`   // user id (gate), creator (share)
	Email string `json:"email,omitempty"` // gate only
	IAT   int64  `json:"iat"`
	Exp   int64  `json:"exp"`
	JTI   string `json:"jti"`
	// Nonce (gate) echoes the state the edge set in a cookie before it sent the browser to the
	// panel; the callback refuses a token whose nonce does not match (login CSRF).
	Nonce string `json:"nonce,omitempty"`
}

// Errors from Verify. Callers answer all of them the same way (log in again).
var (
	ErrMalformed = errors.New("malformed token")
	ErrSignature = errors.New("bad token signature")
	ErrExpired   = errors.New("token expired")
)

// KeyID names a public key: the first 8 bytes of its SHA-256, hex.
func KeyID(pub ed25519.PublicKey) string {
	h := sha256.Sum256(pub)
	return hex.EncodeToString(h[:8])
}

// Sign returns the token for c, signed with priv. c.KeyID is set from priv.
func Sign(priv ed25519.PrivateKey, c Claims) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", errors.New("gatetoken: invalid private key")
	}
	c.KeyID = KeyID(priv.Public().(ed25519.PublicKey))
	body, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("gatetoken: %w", err)
	}
	seg := base64.RawURLEncoding.EncodeToString(body)
	sig := ed25519.Sign(priv, []byte(domain+seg))
	return prefix + seg + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// Keys maps key ids to public keys.
type Keys map[string]ed25519.PublicKey

// NewKeys indexes public keys by id, skipping ones of the wrong size.
func NewKeys(pubs ...[]byte) Keys {
	k := Keys{}
	for _, p := range pubs {
		if len(p) == ed25519.PublicKeySize {
			pk := ed25519.PublicKey(append([]byte(nil), p...))
			k[KeyID(pk)] = pk
		}
	}
	return k
}

// Verify checks format, signature (with the key named by kid) and time. It does not check the
// host, environment or revocation; the caller does.
func Verify(tok string, keys Keys, now time.Time) (*Claims, error) {
	if len(tok) > MaxLen || !strings.HasPrefix(tok, prefix) {
		return nil, ErrMalformed
	}
	seg, sigB64, ok := strings.Cut(tok[len(prefix):], ".")
	if !ok || seg == "" || strings.Contains(sigB64, ".") {
		return nil, ErrMalformed
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, ErrMalformed
	}
	body, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return nil, ErrMalformed
	}
	var c Claims
	if err := json.Unmarshal(body, &c); err != nil {
		return nil, ErrMalformed
	}
	pub, ok := keys[c.KeyID]
	if !ok || !ed25519.Verify(pub, []byte(domain+seg), sig) {
		return nil, ErrSignature
	}
	if c.Type != TypeGate && c.Type != TypeShare {
		return nil, ErrMalformed
	}
	if c.Type == TypeGate && c.Host == "" {
		return nil, ErrMalformed
	}
	if c.Org == "" || c.Env == "" || c.JTI == "" {
		return nil, ErrMalformed
	}
	t := now.Unix()
	if c.Exp <= t || c.IAT > now.Add(Skew).Unix() || c.Exp <= c.IAT {
		return nil, ErrExpired
	}
	return &c, nil
}

// SafeRedirect keeps only a same-origin path ("/..."), so callback and authorize can never be
// turned into an open redirect.
func SafeRedirect(rd string) string {
	if rd == "" || len(rd) > 2048 || rd[0] != '/' || strings.HasPrefix(rd, "//") || strings.HasPrefix(rd, "/\\") {
		return "/"
	}
	for _, c := range rd {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return "/"
		}
	}
	u, err := url.Parse(rd)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return "/"
	}
	return rd
}
