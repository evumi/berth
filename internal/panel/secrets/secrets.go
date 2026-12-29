// Package secrets owns every encryption key and is the only place variable values are
// decrypted. Errors never contain plaintext or key material.
//
// Key hierarchy: a 32-byte KEK on disk (outside the DB) wraps one AES-256 DEK per org; DEKs
// encrypt variable values. Certificate private keys are encrypted with the KEK directly.
package secrets

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
	"golang.org/x/sync/singleflight"
)

// KEKVersion is recorded on wrapped DEKs so a later KEK rotation can find old wraps.
const KEKVersion = 1

const keySize = 32

// ErrDecrypt is returned when a ciphertext does not authenticate (wrong key, wrong AAD, or
// tampering). It deliberately carries no detail.
var ErrDecrypt = errors.New("secrets: decryption failed")

// LoadOrCreateKEK reads the 32-byte key at path, creating it (0600, parent dir 0700) if it does
// not exist. It refuses a key file readable or writable by group or others.
func LoadOrCreateKEK(path string) ([]byte, error) {
	st, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("master key dir: %w", err)
		}
		key := make([]byte, keySize)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("master key: %w", err)
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, fmt.Errorf("create master key: %w", err)
		}
		if _, err := f.Write(key); err != nil {
			f.Close()
			os.Remove(path)
			return nil, fmt.Errorf("write master key: %w", err)
		}
		if err := f.Sync(); err != nil {
			f.Close()
			return nil, fmt.Errorf("sync master key: %w", err)
		}
		if err := f.Close(); err != nil {
			return nil, fmt.Errorf("close master key: %w", err)
		}
		return key, nil
	}
	if err != nil {
		return nil, fmt.Errorf("master key: %w", err)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("master key %s is not a regular file", path)
	}
	if perm := st.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("master key %s has permissions %#o; it must not be accessible by group or others (chmod 600)", path, perm)
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read master key: %w", err)
	}
	if len(key) != keySize {
		return nil, fmt.Errorf("master key %s has %d bytes, want %d", path, len(key), keySize)
	}
	return key, nil
}

// KeySource looks up an org's wrapped DEK. store.SystemStore satisfies it.
type KeySource interface {
	OrgKey(ctx context.Context, orgID string) (*core.OrgKey, error)
}

// Box holds the KEK and caches unwrapped DEKs. It is safe for concurrent use.
type Box struct {
	kek  cipher.AEAD
	keys KeySource
	// macKey is derived from the KEK for keyed hashes of low-volume secrets (recovery codes),
	// so the KEK itself is used for nothing but sealing.
	macKey          []byte
	recoveryCodeKey []byte

	mu    sync.RWMutex
	deks  map[string]cipher.AEAD
	dekSF singleflight.Group
}

// New builds a Box from a 32-byte KEK. keys may be nil for cert-key, NewOrgKey,
// or VerifyOrgKey operations.
func New(kek []byte, keys KeySource) (*Box, error) {
	if len(kek) != keySize {
		return nil, fmt.Errorf("secrets: KEK must be %d bytes", keySize)
	}
	a, err := newAEAD(kek)
	if err != nil {
		return nil, err
	}
	m := hmac.New(sha256.New, kek)
	m.Write([]byte("berth-derived-mac-key-v1"))
	macKey := m.Sum(nil)
	rm := hmac.New(sha256.New, macKey)
	rm.Write([]byte("recovery-code"))
	return &Box{
		kek:             a,
		keys:            keys,
		macKey:          macKey,
		recoveryCodeKey: rm.Sum(nil),
		deks:            map[string]cipher.AEAD{},
	}, nil
}

// RecoveryCodeKey is the HMAC key two-factor recovery codes are stored under: derived from the
// KEK, so the database alone cannot confirm a guessed code, and stable across restarts.
func (b *Box) RecoveryCodeKey() []byte {
	out := make([]byte, len(b.recoveryCodeKey))
	copy(out, b.recoveryCodeKey)
	return out
}

// Open loads or creates the KEK at path and returns a Box.
func Open(path string, keys KeySource) (*Box, error) {
	kek, err := LoadOrCreateKEK(path)
	if err != nil {
		return nil, err
	}
	return New(kek, keys)
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("secrets: cipher: %w", err)
	}
	return cipher.NewGCM(b)
}

// seal returns nonce, ciphertext.
func seal(a cipher.AEAD, plaintext, aad []byte) ([]byte, []byte, error) {
	nonce := make([]byte, a.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, fmt.Errorf("secrets: nonce: %w", err)
	}
	return nonce, a.Seal(nil, nonce, plaintext, aad), nil
}

func open(a cipher.AEAD, nonce, ct, aad []byte) ([]byte, error) {
	if len(nonce) != a.NonceSize() {
		return nil, ErrDecrypt
	}
	pt, err := a.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, ErrDecrypt
	}
	return pt, nil
}

func dekAAD(orgID string) []byte { return []byte("berth-dek|" + orgID) }

// NewOrgKey generates a DEK for orgID and returns it wrapped by the KEK, ready for
// SystemStore.CreateOrg. The org id is the AAD, so a wrapped key copied to another org fails.
// The caller must therefore pick the org id before calling.
func (b *Box) NewOrgKey(orgID string) (*core.OrgKey, error) {
	if orgID == "" {
		return nil, fmt.Errorf("secrets: org id required: %w", core.ErrInvalid)
	}
	dek := make([]byte, keySize)
	if _, err := rand.Read(dek); err != nil {
		return nil, fmt.Errorf("secrets: dek: %w", err)
	}
	nonce, ct, err := seal(b.kek, dek, dekAAD(orgID))
	if err != nil {
		return nil, err
	}
	// Stored as nonce || ciphertext.
	return &core.OrgKey{OrgID: orgID, WrappedDEK: append(nonce, ct...), KEKVersion: KEKVersion, CreatedAt: time.Now().UTC()}, nil
}

const dekLoadTimeout = 15 * time.Second

func (b *Box) dek(ctx context.Context, orgID string) (cipher.AEAD, error) {
	b.mu.RLock()
	a, ok := b.deks[orgID]
	b.mu.RUnlock()
	if ok {
		return a, nil
	}
	if b.keys == nil {
		return nil, errors.New("secrets: no key source configured")
	}
	// The load is shared, so it must not end with the request that happened to start it.
	ch := b.dekSF.DoChan(orgID, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dekLoadTimeout)
		defer cancel()
		b.mu.RLock()
		if cached, ok := b.deks[orgID]; ok {
			b.mu.RUnlock()
			return cached, nil
		}
		b.mu.RUnlock()
		k, err := b.keys.OrgKey(ctx, orgID)
		if err != nil {
			return nil, fmt.Errorf("secrets: org key: %w", err)
		}
		ns := b.kek.NonceSize()
		if k.OrgID != orgID || len(k.WrappedDEK) <= ns {
			return nil, ErrDecrypt
		}
		dek, err := open(b.kek, k.WrappedDEK[:ns], k.WrappedDEK[ns:], dekAAD(orgID))
		if err != nil {
			return nil, err
		}
		aead, err := newAEAD(dek)
		if err != nil {
			return nil, err
		}
		b.mu.Lock()
		b.deks[orgID] = aead
		b.mu.Unlock()
		return aead, nil
	})
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("secrets: org key: %w", ctx.Err())
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(cipher.AEAD), nil
	}
}

// VariableAAD binds a ciphertext to its row: org|project|environment|service|key.
func VariableAAD(v *core.Variable) []byte {
	return []byte(strings.Join([]string{v.OrgID, v.ProjectID, v.EnvironmentID, v.ServiceID, v.Key}, "|"))
}

// EncryptVariable sets v.Ciphertext, v.Nonce and v.Last4 from value. v.OrgID, ProjectID,
// EnvironmentID, ServiceID and Key must already be final: they form the AAD.
func (b *Box) EncryptVariable(ctx context.Context, v *core.Variable, value []byte) error {
	if v.OrgID == "" || v.ProjectID == "" || v.EnvironmentID == "" || v.Key == "" {
		return fmt.Errorf("secrets: variable %s: org, project, environment and key required: %w", v.Key, core.ErrInvalid)
	}
	a, err := b.dek(ctx, v.OrgID)
	if err != nil {
		return err
	}
	nonce, ct, err := seal(a, value, VariableAAD(v))
	if err != nil {
		return err
	}
	v.Nonce, v.Ciphertext, v.Last4 = nonce, ct, Last4(string(value))
	return nil
}

// DecryptVariable returns the plaintext. Keep its use inside this package's Resolve paths and
// server-side copies; nothing else should need it.
func (b *Box) DecryptVariable(ctx context.Context, v *core.Variable) ([]byte, error) {
	a, err := b.dek(ctx, v.OrgID)
	if err != nil {
		return nil, err
	}
	pt, err := open(a, v.Nonce, v.Ciphertext, VariableAAD(v))
	if err != nil {
		return nil, fmt.Errorf("variable %s (%s): %w", v.Key, v.ID, err)
	}
	return pt, nil
}

// SealOrgSecret encrypts an org secret that is not a variable (notification targets, the
// backup target's secret key) with the org DEK. The AAD is domain-separated from variables,
// so a ciphertext can never be swapped with a variable row or another (purpose, id).
func (b *Box) SealOrgSecret(ctx context.Context, orgID, purpose, id string, value []byte) (cipherText, nonce []byte, err error) {
	if orgID == "" || purpose == "" || id == "" {
		return nil, nil, fmt.Errorf("secrets: org secret needs org, purpose and id: %w", core.ErrInvalid)
	}
	a, err := b.dek(ctx, orgID)
	if err != nil {
		return nil, nil, err
	}
	nonce, cipherText, err = seal(a, value, orgSecretAAD(orgID, purpose, id))
	return cipherText, nonce, err
}

// OpenOrgSecret decrypts what SealOrgSecret produced for the same (org, purpose, id).
func (b *Box) OpenOrgSecret(ctx context.Context, orgID, purpose, id string, cipherText, nonce []byte) ([]byte, error) {
	a, err := b.dek(ctx, orgID)
	if err != nil {
		return nil, err
	}
	pt, err := open(a, nonce, cipherText, orgSecretAAD(orgID, purpose, id))
	if err != nil {
		return nil, fmt.Errorf("org secret %s/%s: %w", purpose, id, err)
	}
	return pt, nil
}

func orgSecretAAD(orgID, purpose, id string) []byte {
	return []byte("berth-org-secret-v1|" + orgID + "|" + purpose + "|" + id)
}

// Reencrypt moves a variable's value to dst (a row with a different env/service/key) without
// the plaintext ever leaving this package. dst's identity fields must be final.
func (b *Box) Reencrypt(ctx context.Context, src, dst *core.Variable) error {
	pt, err := b.DecryptVariable(ctx, src)
	if err != nil {
		return err
	}
	defer clear(pt)
	return b.EncryptVariable(ctx, dst, pt)
}

// Last4 returns the visible tail of a value: the last 4 characters when it has 20 or more,
// the last 2 when it has 12 to 19, nothing when shorter, so a hint never reveals a large share
// of a short secret (clients show "••••" for an empty last4).
func Last4(value string) string {
	n := utf8.RuneCountInString(value)
	var show int
	switch {
	case n >= 20:
		show = 4
	case n >= 12:
		show = 2
	default:
		return ""
	}
	r := []rune(value)
	return string(r[n-show:])
}

// Resolve decrypts the variables a service sees at run time. Precedence, lowest first: org
// variables that apply to the service (scope and environment class, core.OrgVariable.AppliesTo),
// then env-wide variables, then the service's own (service > environment > org). A
// ${{ org.NAME }} reference inside an environment or service value is replaced by that org
// variable when it applies to the service. redact lists private resolved non-empty values and
// every org value that reached the result, sorted longest first, for log redaction (the agent
// adds encodings). This is the only bulk decrypting call.
func (b *Box) Resolve(ctx context.Context, os store.OrgStore, envID, serviceID string) (env map[string]string, redact []string, err error) {
	return b.resolve(ctx, os, envID, serviceID, false)
}

var buildKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ResolveBuild is Resolve restricted to build_time variables, for BuildKit secret mounts.
func (b *Box) ResolveBuild(ctx context.Context, os store.OrgStore, envID, serviceID string) (env map[string]string, redact []string, err error) {
	return b.resolve(ctx, os, envID, serviceID, true)
}

func (b *Box) resolve(ctx context.Context, os store.OrgStore, envID, serviceID string, buildOnly bool) (map[string]string, []string, error) {
	e, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, nil, err
	}
	var svc *core.Service
	if serviceID != "" {
		if svc, err = os.Service(ctx, serviceID); err != nil {
			return nil, nil, err
		}
		if svc.ProjectID != e.ProjectID {
			return nil, nil, fmt.Errorf("service %s: %w", serviceID, core.ErrNotFound)
		}
	}
	vars, err := os.Variables(ctx, envID)
	if err != nil {
		return nil, nil, err
	}
	org, err := b.loadOrgLayer(ctx, os, e, svc)
	if err != nil {
		return nil, nil, err
	}
	env := map[string]string{}
	for key, v := range org.vars {
		if buildOnly && !v.BuildTime {
			continue
		}
		val, _, err := org.value(ctx, key)
		if err != nil {
			return nil, nil, err
		}
		env[key] = val
	}
	// Two passes so service-specific values override env-wide ones regardless of order.
	for pass := range 2 {
		for i := range vars {
			v := &vars[i]
			if buildOnly && !v.BuildTime {
				continue
			}
			if (pass == 0 && v.ServiceID != "") || (pass == 1 && (v.ServiceID == "" || v.ServiceID != serviceID)) {
				continue
			}
			pt, err := b.DecryptVariable(ctx, v)
			if err != nil {
				return nil, nil, err
			}
			val, err := org.expand(ctx, string(pt), buildOnly)
			clear(pt)
			if err != nil {
				return nil, nil, err
			}
			env[v.Key] = val
		}
	}
	if buildOnly {
		// Dotted and dashed names are valid variables but not build secret or env names.
		for key := range env {
			if !buildKeyRe.MatchString(key) {
				delete(env, key)
			}
		}
	}
	seen := map[string]bool{}
	redact := make([]string, 0, len(env))
	add := func(key, val string) {
		if val != "" && !core.PublicLogVariable(key, val) && !seen[val] {
			seen[val] = true
			redact = append(redact, val)
		}
	}
	for key, val := range env {
		add(key, val)
	}
	// An org value referenced inside a longer value is redacted on its own as well.
	for key := range org.used {
		add(key, org.vals[key])
	}
	sort.Slice(redact, func(i, j int) bool {
		if len(redact[i]) != len(redact[j]) {
			return len(redact[i]) > len(redact[j])
		}
		return redact[i] < redact[j]
	})
	return env, redact, nil
}

// StorageSettingKeys are the non-secret settings that decide where an embedded DuckDB database
// lives. ResolveSettings decrypts these and nothing else.
var StorageSettingKeys = []string{
	"DUCKDB_DATA_DIR", "DUCKDB_STORAGE", "DUCKDB_S3_BUCKET", "DUCKDB_S3_ENDPOINT",
	"DUCKDB_S3_REGION", "DUCKDB_S3_PREFIX", "DUCKDB_S3_USE_SSL",
}

// ResolveSettings is Resolve restricted to StorageSettingKeys, so the panel can check that a
// DuckDB configuration keeps the data where a running service has it. The values never leave
// the panel: callers compare them and report keys, not values.
func (b *Box) ResolveSettings(ctx context.Context, os store.OrgStore, envID, serviceID string) (map[string]string, error) {
	return b.resolveKeys(ctx, os, envID, serviceID, StorageSettingKeys...)
}

func (b *Box) resolveKeys(ctx context.Context, os store.OrgStore, envID, serviceID string, names ...string) (map[string]string, error) {
	keys := map[string]bool{}
	for _, k := range names {
		keys[k] = true
	}
	e, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if svc.ProjectID != e.ProjectID {
		return nil, fmt.Errorf("service %s: %w", serviceID, core.ErrNotFound)
	}
	vars, err := os.Variables(ctx, envID)
	if err != nil {
		return nil, err
	}
	org, err := b.loadOrgLayer(ctx, os, e, svc)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for key := range org.vars {
		if keys[key] {
			if out[key], _, err = org.value(ctx, key); err != nil {
				return nil, err
			}
		}
	}
	for pass := range 2 {
		for i := range vars {
			v := &vars[i]
			if !keys[v.Key] || (pass == 0 && v.ServiceID != "") || (pass == 1 && v.ServiceID != serviceID) {
				continue
			}
			pt, err := b.DecryptVariable(ctx, v)
			if err != nil {
				return nil, err
			}
			val, err := org.expand(ctx, string(pt), false)
			clear(pt)
			if err != nil {
				return nil, err
			}
			out[v.Key] = val
		}
	}
	return out, nil
}

// RevealDatabaseCredentials is the one narrow exception to write-only variables (AGENTS.md
// rule 3): it decrypts the credential variables of a database service (the keys the databases
// package generates for its engine, databases.CredentialKeys) in envID, so a member can connect
// to the database from outside. Only the service's own variables with those keys are read;
// every other variable stays write-only. The values are current: a key the user replaced is
// still the database credential. A service that is not a database is core.ErrInvalid; one
// outside os's org is core.ErrNotFound. The caller audits the reveal.
func (b *Box) RevealDatabaseCredentials(ctx context.Context, os store.OrgStore, envID, serviceID string) (map[string]string, error) {
	svc, err := os.Service(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if svc.Platform != "" && svc.Platform != core.PlatformD2 {
		return nil, fmt.Errorf("service %s: %w", serviceID, core.ErrNotFound)
	}
	if svc.Source.Type != core.SourceDatabase || !svc.CreatedAsDatabase() {
		// CreatedAsDatabase: a service whose source was changed into a database (refused by the
		// API, checked again here) never reveals the variables it had as an app.
		return nil, fmt.Errorf("service %s is not a database: %w", serviceID, core.ErrInvalid)
	}
	e, err := os.Environment(ctx, envID)
	if err != nil {
		return nil, err
	}
	if e.ProjectID != svc.ProjectID {
		return nil, fmt.Errorf("environment %s: %w", envID, core.ErrNotFound)
	}
	want := map[string]bool{}
	for _, k := range databases.CredentialKeys(svc.Source.DatabaseKind) {
		want[k] = true
	}
	vars, err := os.Variables(ctx, envID)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for i := range vars {
		v := &vars[i]
		if v.ServiceID != svc.ID || !want[v.Key] {
			continue
		}
		pt, err := b.DecryptVariable(ctx, v)
		if err != nil {
			return nil, err
		}
		out[v.Key] = string(pt)
		clear(pt)
	}
	return out, nil
}

// RevealVariable decrypts one explicitly requested user variable. The caller enforces role,
// CSRF, rate limits and auditing; scope and platform-service checks are repeated here.
func (b *Box) RevealVariable(ctx context.Context, os store.OrgStore, envID, variableID string) (string, error) {
	e, err := os.Environment(ctx, envID)
	if err != nil {
		return "", err
	}
	v, err := os.Variable(ctx, variableID)
	if err != nil {
		return "", err
	}
	if v.OrgID != os.OrgID() || v.EnvironmentID != e.ID || v.ProjectID != e.ProjectID {
		return "", core.ErrNotFound
	}
	if v.ServiceID != "" {
		svc, err := os.Service(ctx, v.ServiceID)
		if err != nil {
			return "", err
		}
		if svc.Platform != "" || svc.ProjectID != e.ProjectID {
			return "", core.ErrNotFound
		}
	}
	pt, err := b.DecryptVariable(ctx, v)
	if err != nil {
		return "", err
	}
	defer clear(pt)
	return string(pt), nil
}

// SealUserSecret encrypts a per-user secret that is not tied to an org (a TOTP shared secret)
// with the KEK. The AAD binds it to (purpose, user id) and is domain-separated from every
// other kind of ciphertext, so a stored value cannot be swapped between users or purposes.
func (b *Box) SealUserSecret(userID, purpose string, value []byte) (cipherText, nonce []byte, err error) {
	if userID == "" || purpose == "" {
		return nil, nil, fmt.Errorf("secrets: user secret needs a user and a purpose: %w", core.ErrInvalid)
	}
	nonce, cipherText, err = seal(b.kek, value, userSecretAAD(userID, purpose))
	return cipherText, nonce, err
}

// OpenUserSecret decrypts what SealUserSecret produced for the same (user, purpose).
func (b *Box) OpenUserSecret(userID, purpose string, cipherText, nonce []byte) ([]byte, error) {
	pt, err := open(b.kek, nonce, cipherText, userSecretAAD(userID, purpose))
	if err != nil {
		return nil, fmt.Errorf("user secret %s: %w", purpose, err)
	}
	return pt, nil
}

func userSecretAAD(userID, purpose string) []byte {
	return []byte("berth-user-secret-v1|" + purpose + "|" + userID)
}

func certAAD(certID string) []byte { return []byte("berth-cert|" + certID) }

// SealCertKey encrypts a certificate private key with the KEK, bound to the certificate id.
func (b *Box) SealCertKey(certID string, keyPEM []byte) (cipherText, nonce []byte, err error) {
	if certID == "" {
		return nil, nil, fmt.Errorf("secrets: certificate id required: %w", core.ErrInvalid)
	}
	nonce, cipherText, err = seal(b.kek, keyPEM, certAAD(certID))
	return cipherText, nonce, err
}

// OpenCertKey decrypts a key sealed by SealCertKey.
func (b *Box) OpenCertKey(certID string, cipherText, nonce []byte) ([]byte, error) {
	pt, err := open(b.kek, nonce, cipherText, certAAD(certID))
	if err != nil {
		return nil, fmt.Errorf("certificate %s key: %w", certID, err)
	}
	return pt, nil
}

func systemSecretAAD(purpose, id string) []byte {
	return []byte("berth-system-secret-v1|" + purpose + "|" + id)
}

// SealSystemSecret encrypts a platform-level secret with the KEK, bound to (purpose, id).
func (b *Box) SealSystemSecret(purpose, id string, value []byte) (cipherText, nonce []byte, err error) {
	if purpose == "" || id == "" {
		return nil, nil, fmt.Errorf("secrets: system secret needs purpose and id: %w", core.ErrInvalid)
	}
	nonce, cipherText, err = seal(b.kek, value, systemSecretAAD(purpose, id))
	return cipherText, nonce, err
}

// OpenSystemSecret decrypts a secret sealed by SealSystemSecret for the same (purpose, id).
func (b *Box) OpenSystemSecret(purpose, id string, cipherText, nonce []byte) ([]byte, error) {
	pt, err := open(b.kek, nonce, cipherText, systemSecretAAD(purpose, id))
	if err != nil {
		return nil, fmt.Errorf("system secret %s/%s: %w", purpose, id, err)
	}
	return pt, nil
}
