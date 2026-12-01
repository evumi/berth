package databases

// libSQL (Turso's open-source server, sqld). Unlike the other engines it has no user/password:
// clients send a JWT signed with an Ed25519 key whose public half the server is given in
// SQLD_AUTH_JWT_KEY. Berth generates one key pair per environment, gives the server the public
// key, stores a long-lived full-access token as LIBSQL_AUTH_TOKEN (the "password" of this kind)
// and keeps the private key sealed with the org DEK in database_signing_keys, never in a
// variable, so the panel can mint tokens later (each backup gets a short-lived read-only one).

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Variables of a libSQL database service and of the services linked to it.
const (
	LibSQLURLKey   = "LIBSQL_URL"
	LibSQLTokenKey = "LIBSQL_AUTH_TOKEN"
	// libsqlPublicKeyVar is read by sqld (base64url Ed25519 public key).
	libsqlPublicKeyVar = "SQLD_AUTH_JWT_KEY"
	// libsqlNodeVar = standalone: no gRPC replication listener (port 5001) on the network.
	libsqlNodeVar = "SQLD_NODE"
)

// KeyPurpose is the SealOrgSecret purpose of database signing keys; the id is
// "<service id>/<environment id>", so a sealed key cannot be moved to another database.
const KeyPurpose = "database-key"

// backupTokenTTL bounds the read-only token a backup carries (the agent's backup limit is 6 h).
const backupTokenTTL = 7 * time.Hour

var b64 = base64.RawURLEncoding

// newLibSQLCredentials generates a key pair and a full-access token.
func newLibSQLCredentials(now time.Time) Credentials {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic("databases: crypto/rand failed: " + err.Error())
	}
	return Credentials{Password: MintToken(priv, "rw", now, 0), key: priv}
}

// MintToken returns a JWT (EdDSA) that sqld accepts: access "rw" (full) or "ro" (read only),
// issued at now, expiring after ttl (0: never).
func MintToken(priv ed25519.PrivateKey, access string, now time.Time, ttl time.Duration) string {
	claims := map[string]any{"a": access, "iat": now.Unix()}
	if ttl > 0 {
		claims["exp"] = now.Add(ttl).Unix()
	}
	body, _ := json.Marshal(claims)
	signing := b64.EncodeToString([]byte(`{"alg":"EdDSA","typ":"JWT"}`)) + "." + b64.EncodeToString(body)
	return signing + "." + b64.EncodeToString(ed25519.Sign(priv, []byte(signing)))
}

// VerifyToken checks a token's signature against a base64url public key and returns its claims
// (tests, and a sanity check after generation).
func VerifyToken(publicKey, token string) (map[string]any, error) {
	pub, err := b64.DecodeString(publicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return nil, errors.New("invalid public key")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed token")
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil || !ed25519.Verify(ed25519.PublicKey(pub), []byte(parts[0]+"."+parts[1]), sig) {
		return nil, errors.New("bad signature")
	}
	raw, err := b64.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("malformed claims")
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, errors.New("malformed claims")
	}
	return claims, nil
}

func publicKeyOf(priv ed25519.PrivateKey) string {
	return b64.EncodeToString(priv.Public().(ed25519.PublicKey))
}

// libsqlServiceVariables are what the server reads: no private key, ever.
func libsqlServiceVariables(c Credentials) map[string]string {
	if c.key == nil {
		return nil
	}
	return map[string]string{libsqlNodeVar: "standalone", libsqlPublicKeyVar: publicKeyOf(c.key), LibSQLTokenKey: c.Password}
}

// KeySealer seals and opens org secrets (*secrets.Box satisfies it).
type KeySealer interface {
	SealOrgSecret(ctx context.Context, orgID, purpose, id string, value []byte) (cipherText, nonce []byte, err error)
	OpenOrgSecret(ctx context.Context, orgID, purpose, id string, cipherText, nonce []byte) ([]byte, error)
}

func keyID(serviceID, envID string) string { return serviceID + "/" + envID }

// storeKey seals c's private key for (db, env).
func (m *Manager) storeKey(ctx context.Context, os store.OrgStore, serviceID, envID string, c Credentials) error {
	if c.key == nil {
		return fmt.Errorf("libsql credentials without a signing key: %w", core.ErrInvalid)
	}
	ct, nonce, err := m.Secrets.SealOrgSecret(ctx, os.OrgID(), KeyPurpose, keyID(serviceID, envID), c.key.Seed())
	if err != nil {
		return err
	}
	return os.PutDatabaseKey(ctx, &store.DatabaseKey{ServiceID: serviceID, EnvironmentID: envID, PublicKey: publicKeyOf(c.key),
		KeyCipher: ct, KeyNonce: nonce, CreatedAt: m.now()})
}

// signingKey opens the stored private key of (db, env); core.ErrNotFound when none is stored.
func (m *Manager) signingKey(ctx context.Context, os store.OrgStore, serviceID, envID string) (ed25519.PrivateKey, *store.DatabaseKey, error) {
	return OpenSigningKey(ctx, m.Secrets, os, serviceID, envID)
}

// repairLibSQL puts back the server variables of an already provisioned environment when they
// were deleted: without SQLD_AUTH_JWT_KEY sqld would accept every client. A value the user
// changed is left alone (an invalid key makes sqld refuse to start, which fails closed).
func (m *Manager) repairLibSQL(ctx context.Context, os store.OrgStore, db *core.Service, env *core.Environment, vars []core.Variable) error {
	missing := map[string]string{}
	if !hasVar(vars, db.ID, libsqlNodeVar) {
		missing[libsqlNodeVar] = "standalone"
	}
	if !hasVar(vars, db.ID, libsqlPublicKeyVar) {
		k, err := os.DatabaseKey(ctx, db.ID, env.ID)
		if errors.Is(err, core.ErrNotFound) {
			return fmt.Errorf("libSQL database %s has no %s in %s and no stored key to restore it from: %w", db.Name, libsqlPublicKeyVar, env.Name, core.ErrInvalid)
		}
		if err != nil {
			return err
		}
		missing[libsqlPublicKeyVar] = k.PublicKey
	}
	if len(missing) == 0 {
		return nil
	}
	return m.setVars(ctx, os, env, db.ID, missing, "")
}

// libsqlBackupEnv is a fresh read-only token for one backup, or the stored full token for a
// database whose key is not in the panel.
func (m *Manager) libsqlBackupEnv(ctx context.Context, os store.OrgStore, db *core.Service, envID string, c Credentials) (map[string]string, error) {
	priv, _, err := m.signingKey(ctx, os, db.ID, envID)
	switch {
	case err == nil:
		return map[string]string{"BERTH_DB_TOKEN": MintToken(priv, "ro", m.now(), backupTokenTTL)}, nil
	case errors.Is(err, core.ErrNotFound):
		return DumpEnv("libsql", c), nil
	default:
		return nil, err
	}
}

// libsqlRestoreEnv mints a short-lived read-write token for one restore, or returns the stored
// full token for a database whose signing key is not in the panel.
func (m *Manager) libsqlRestoreEnv(ctx context.Context, os store.OrgStore, db *core.Service, envID string, c Credentials) (map[string]string, error) {
	priv, _, err := m.signingKey(ctx, os, db.ID, envID)
	switch {
	case err == nil:
		return map[string]string{"BERTH_DB_TOKEN": MintToken(priv, "rw", m.now(), backupTokenTTL)}, nil
	case errors.Is(err, core.ErrNotFound):
		return DumpEnv("libsql", c), nil
	default:
		return nil, err
	}
}

// BrowseToken never falls back to an administrator token.
func (m *Manager) BrowseToken(ctx context.Context, os store.OrgStore, db *core.Service, envID string) (string, error) {
	return m.QueryToken(ctx, os, db, envID, false)
}

// QueryToken is scoped to this database and expires after one minute.
func (m *Manager) QueryToken(ctx context.Context, os store.OrgStore, db *core.Service, envID string, write bool) (string, error) {
	if db.Source.DatabaseKind != "libsql" {
		return "", ErrNotDatabase
	}
	env, err := os.Environment(ctx, envID)
	if err != nil {
		return "", err
	}
	if env.ProjectID != db.ProjectID {
		return "", core.ErrNotFound
	}
	priv, _, err := m.signingKey(ctx, os, db.ID, envID)
	if err != nil {
		return "", err
	}
	access := "ro"
	if write {
		access = "rw"
	}
	return MintToken(priv, access, m.now(), time.Minute), nil
}
