package oauth

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/go-jose/go-jose/v4"
	"github.com/zitadel/oidc/v3/pkg/op"
)

// Token formats. Only SHA-256 of a token is stored (auth.HashToken of the whole string).
const (
	AccessPrefix  = "bto_"
	RefreshPrefix = "btr_"
)

func derive(master []byte, label string) []byte {
	m := hmac.New(sha256.New, master)
	m.Write([]byte(label))
	return m.Sum(nil)
}

// signingKey signs ID tokens. It is derived from the master key, so it survives restarts and
// rotates with the master key.
type signingKey struct {
	id   string
	priv ed25519.PrivateKey
}

func newSigningKey(master []byte) *signingKey {
	priv := ed25519.NewKeyFromSeed(derive(master, "berth-oauth-signing-v1"))
	sum := sha256.Sum256(priv.Public().(ed25519.PublicKey))
	return &signingKey{id: hex.EncodeToString(sum[:8]), priv: priv}
}

func (k *signingKey) SignatureAlgorithm() jose.SignatureAlgorithm { return jose.EdDSA }
func (k *signingKey) Key() any                                    { return k.priv }
func (k *signingKey) ID() string                                  { return k.id }

type publicKey struct{ k *signingKey }

func (p publicKey) ID() string                         { return p.k.id }
func (p publicKey) Algorithm() jose.SignatureAlgorithm { return jose.EdDSA }
func (p publicKey) Use() string                        { return "sig" }
func (p publicKey) Key() any                           { return p.k.priv.Public() }

// tokenCrypto is op's Crypto. op calls Encrypt("<tokenID>:<subject>") to mint a bearer access
// token and Encrypt(<auth request id>) to mint an authorization code. Access tokens become
// "bto_<tokenID>": the token ID is itself 256 random bits and the database keeps only its
// hash, so there is nothing to decrypt and revoking is a delete. Codes stay AES-GCM.
type tokenCrypto struct{ aes op.Crypto }

func newTokenCrypto(master []byte) *tokenCrypto {
	var k [32]byte
	copy(k[:], derive(master, "berth-oauth-code-v1"))
	return &tokenCrypto{aes: op.NewAES256GCMCrypto(k, "")}
}

func (c *tokenCrypto) Encrypt(s string) (string, error) {
	if id, _, ok := strings.Cut(s, ":"); ok {
		return AccessPrefix + id, nil
	}
	return c.aes.Encrypt(s)
}

// Decrypt returns "<tokenID>:" for an access token; the subject comes from the database,
// never from the token.
func (c *tokenCrypto) Decrypt(s string) (string, error) {
	if id, ok := strings.CutPrefix(s, AccessPrefix); ok {
		if id == "" || strings.Contains(id, ":") {
			return "", errors.New("malformed access token")
		}
		return id + ":", nil
	}
	return c.aes.Decrypt(s)
}
