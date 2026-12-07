// Package sandboxtoken implements stateless Ed25519 per-sandbox scoped tokens shared by
// berth-panel (signs) and worker berth-agent data planes (verifies locally without panel round-trips).
//
// Format:
//
//	bst_v1.<base64url(JSON claims)>.<base64url(Ed25519 signature)>
//
// Domain separation prefix "berth-sbx-v1\x00" ensures signatures can never cross-verify with
// gatetoken ("berth-gate-v1\x00") or any other Berth signature domain.
package sandboxtoken

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// Prefix identifies every Berth per-sandbox scoped token.
	Prefix = "bst_v1."
	domain = "berth-sbx-v1\x00"

	// TokenType is the fixed typ claim inside sandbox tokens.
	TokenType = "sbx"

	// MaxLen caps attacker-supplied Authorization/query token sizes before parsing.
	MaxLen = 4096

	// Skew is tolerated clock skew between panel and worker nodes for iat checks.
	Skew = time.Minute

	// DefaultTTL and bounds for issued per-sandbox scoped tokens.
	DefaultTTL = 15 * time.Minute
	MinTTL     = time.Minute
	MaxTTL     = 4 * time.Hour
)

// Fine-grained capabilities grantable to a single-sandbox token.
const (
	CapExec        = "exec"
	CapFilesRead   = "files:read"
	CapFilesWrite  = "files:write"
	CapPTY         = "pty"
	CapProcesses   = "processes"
	CapWatch       = "watch"
	CapInterpreter = "interpreter"
	CapStats       = "stats"
)

// AllCapabilities is the canonical list of valid per-sandbox capabilities.
var AllCapabilities = []string{
	CapExec,
	CapFilesRead,
	CapFilesWrite,
	CapPTY,
	CapProcesses,
	CapWatch,
	CapInterpreter,
	CapStats,
}

// ValidCapability reports whether c is a recognized sandbox token capability.
func ValidCapability(c string) bool {
	return slices.Contains(AllCapabilities, c)
}

// NormalizeCapabilities validates, deduplicates, and sorts a capability list.
func NormalizeCapabilities(caps []string) ([]string, error) {
	if len(caps) == 0 {
		return nil, errors.New("at least one capability is required")
	}
	out := make([]string, 0, len(caps))
	for _, raw := range caps {
		c := strings.ToLower(strings.TrimSpace(raw))
		if !ValidCapability(c) {
			return nil, fmt.Errorf("unknown sandbox capability %q", raw)
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out, nil
}

// Claims holds the signed payload of one per-sandbox scoped token.
type Claims struct {
	Type           string   `json:"typ"`
	KeyID          string   `json:"kid"`
	Org            string   `json:"org"`
	Sandbox        string   `json:"sbx"`
	Node           string   `json:"node,omitempty"`
	Capabilities   []string `json:"caps"`
	Epoch          int      `json:"epoch"`
	Sub            string   `json:"sub,omitempty"`
	ExternalUserID string   `json:"ext,omitempty"`
	IAT            int64    `json:"iat"`
	Exp            int64    `json:"exp"`
	JTI            string   `json:"jti"`
}

// HasCapability reports whether c grants cap.
func (c *Claims) HasCapability(cap string) bool {
	if c == nil {
		return false
	}
	return slices.Contains(c.Capabilities, cap)
}

var (
	ErrMalformed = errors.New("malformed sandbox token")
	ErrSignature = errors.New("invalid sandbox token signature")
	ErrExpired   = errors.New("sandbox token expired")
	ErrRevoked   = errors.New("sandbox token revoked")
)

// KeyID names an Ed25519 public key by the first 8 bytes of its SHA-256 hex digest.
func KeyID(pub ed25519.PublicKey) string {
	h := sha256.Sum256(pub)
	return hex.EncodeToString(h[:8])
}

// Keys maps key IDs to Ed25519 public keys for verification during key rotation.
type Keys map[string]ed25519.PublicKey

// NewKeys builds a verification key map from raw 32-byte public keys.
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

// Sign encodes and signs c with priv. c.Type and c.KeyID are populated automatically.
func Sign(priv ed25519.PrivateKey, c Claims) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", errors.New("sandboxtoken: invalid private key")
	}
	caps, err := NormalizeCapabilities(c.Capabilities)
	if err != nil {
		return "", fmt.Errorf("sandboxtoken: %w", err)
	}
	if c.Org == "" || c.Sandbox == "" || c.JTI == "" {
		return "", errors.New("sandboxtoken: org, sandbox, and jti are required")
	}
	if c.Epoch < 1 {
		c.Epoch = 1
	}
	if c.Exp <= c.IAT {
		return "", errors.New("sandboxtoken: exp must be after iat")
	}
	c.Type = TokenType
	c.KeyID = KeyID(priv.Public().(ed25519.PublicKey))
	c.Capabilities = caps

	body, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("sandboxtoken: %w", err)
	}
	seg := base64.RawURLEncoding.EncodeToString(body)
	sig := ed25519.Sign(priv, []byte(domain+seg))
	return Prefix + seg + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// Verify parses tok, validates its Ed25519 signature against keys, and enforces time bounds.
// Callers additionally check org/sandbox/node binding, required capability, and revocation.
func Verify(tok string, keys Keys, now time.Time) (*Claims, error) {
	if len(tok) > MaxLen || !strings.HasPrefix(tok, Prefix) {
		return nil, ErrMalformed
	}
	seg, sigB64, ok := strings.Cut(tok[len(Prefix):], ".")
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
	if c.Type != TokenType || c.Org == "" || c.Sandbox == "" || c.JTI == "" || c.Epoch < 1 {
		return nil, ErrMalformed
	}
	if _, err := NormalizeCapabilities(c.Capabilities); err != nil {
		return nil, ErrMalformed
	}
	t := now.Unix()
	if c.Exp <= t || c.IAT > now.Add(Skew).Unix() || c.Exp <= c.IAT {
		return nil, ErrExpired
	}
	return &c, nil
}

// KeyRing manages the panel's Ed25519 signing key for sandbox tokens with zero-downtime rotation.
type KeyRing struct {
	dir  string
	mu   sync.RWMutex
	cur  ed25519.PrivateKey
	prev ed25519.PublicKey
}

const (
	seedFile = "signing.key"
	prevFile = "previous.pub"
)

// NewEphemeralKeyRing creates an in-memory KeyRing (used by tests or when no data dir is set).
func NewEphemeralKeyRing() (*KeyRing, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("sandboxtoken: generate key: %w", err)
	}
	return &KeyRing{cur: priv}, nil
}

// LoadKeyRing loads or initializes the Ed25519 key ring in dir (0700).
func LoadKeyRing(dir string) (*KeyRing, error) {
	if dir == "" {
		return NewEphemeralKeyRing()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("sandboxtoken keys: %w", err)
	}
	k := &KeyRing{dir: dir}
	seed, err := os.ReadFile(filepath.Join(dir, seedFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := k.rotateLocked(false); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, fmt.Errorf("sandboxtoken keys: %w", err)
	case len(seed) != ed25519.SeedSize:
		return nil, fmt.Errorf("sandboxtoken keys: %s is not a %d-byte seed", seedFile, ed25519.SeedSize)
	default:
		k.cur = ed25519.NewKeyFromSeed(seed)
	}
	if b, err := os.ReadFile(filepath.Join(dir, prevFile)); err == nil && len(b) == ed25519.PublicKeySize {
		k.prev = ed25519.PublicKey(b)
	}
	return k, nil
}

// Rotate creates a new current signing key while keeping the previous public key valid.
func (k *KeyRing) Rotate() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.rotateLocked(true)
}

func (k *KeyRing) rotateLocked(keepPrev bool) error {
	var oldPub ed25519.PublicKey
	if keepPrev && len(k.cur) == ed25519.PrivateKeySize {
		oldPub = append(ed25519.PublicKey(nil), k.cur.Public().(ed25519.PublicKey)...)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("sandboxtoken keys: %w", err)
	}
	if k.dir != "" {
		if err := writeKeyFile(filepath.Join(k.dir, seedFile), priv.Seed()); err != nil {
			return err
		}
		if len(oldPub) == ed25519.PublicKeySize {
			if err := writeKeyFile(filepath.Join(k.dir, prevFile), oldPub); err != nil {
				return err
			}
		}
	}
	k.cur = priv
	if keepPrev {
		k.prev = oldPub
	}
	return nil
}

func writeKeyFile(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("sandboxtoken keys: write %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("sandboxtoken keys: rename %s: %w", path, err)
	}
	return nil
}

// Signer returns a copy of the current Ed25519 private key.
func (k *KeyRing) Signer() ed25519.PrivateKey {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return append(ed25519.PrivateKey(nil), k.cur...)
}

// PublicKeys returns the current (and optional previous) raw 32-byte Ed25519 public keys.
func (k *KeyRing) PublicKeys() [][]byte {
	k.mu.RLock()
	defer k.mu.RUnlock()
	out := make([][]byte, 0, 2)
	if len(k.cur) == ed25519.PrivateKeySize {
		pub := k.cur.Public().(ed25519.PublicKey)
		out = append(out, append([]byte(nil), pub...))
	}
	if len(k.prev) == ed25519.PublicKeySize {
		out = append(out, append([]byte(nil), k.prev...))
	}
	return out
}

// Keys returns the verification key map for the current and previous public keys.
func (k *KeyRing) Keys() Keys {
	return NewKeys(k.PublicKeys()...)
}

// RevocationList tracks per-sandbox minimum valid token epochs and individually revoked JTIs.
// Both panel and worker data planes maintain an instance synchronized over SyncSandboxAuth.
type RevocationList struct {
	mu     sync.RWMutex
	epochs map[string]int   // sandbox_id -> minimum accepted epoch
	jtis   map[string]int64 // jti -> expiry unix timestamp
}

// NewRevocationList returns an empty RevocationList.
func NewRevocationList() *RevocationList {
	return &RevocationList{
		epochs: map[string]int{},
		jtis:   map[string]int64{},
	}
}

// SetEpoch sets the minimum valid token epoch for sandboxID (monotonically non-decreasing).
func (r *RevocationList) SetEpoch(sandboxID string, epoch int) {
	if r == nil || sandboxID == "" || epoch < 1 {
		return
	}
	r.mu.Lock()
	if epoch > r.epochs[sandboxID] {
		r.epochs[sandboxID] = epoch
	}
	r.mu.Unlock()
}

// ForgetSandbox removes the epoch record for a destroyed sandbox to keep memory bounded.
func (r *RevocationList) ForgetSandbox(sandboxID string) {
	if r == nil || sandboxID == "" {
		return
	}
	r.mu.Lock()
	delete(r.epochs, sandboxID)
	r.mu.Unlock()
}

// RevokeJTI marks jti revoked until expiresUnix.
func (r *RevocationList) RevokeJTI(jti string, expiresUnix int64) {
	if r == nil || jti == "" {
		return
	}
	r.mu.Lock()
	if cur, ok := r.jtis[jti]; !ok || expiresUnix > cur {
		r.jtis[jti] = expiresUnix
	}
	r.mu.Unlock()
}

// Merge folds persisted epochs and unexpired revoked JTIs into r without discarding newer entries.
func (r *RevocationList) Merge(epochs map[string]int, jtis map[string]int64, now time.Time) {
	if r == nil {
		return
	}
	nowUnix := now.Unix()
	r.mu.Lock()
	for id, ep := range epochs {
		if id != "" && ep > r.epochs[id] {
			r.epochs[id] = ep
		}
	}
	for jti, exp := range jtis {
		if jti != "" && exp > nowUnix {
			if cur, ok := r.jtis[jti]; !ok || exp > cur {
				r.jtis[jti] = exp
			}
		}
	}
	r.mu.Unlock()
}

// ActiveJTICount returns the number of unexpired revoked JTIs tracked in r.
func (r *RevocationList) ActiveJTICount(now time.Time) int {
	if r == nil {
		return 0
	}
	nowUnix := now.Unix()
	r.mu.Lock()
	defer r.mu.Unlock()
	for jti, exp := range r.jtis {
		if exp <= nowUnix {
			delete(r.jtis, jti)
		}
	}
	return len(r.jtis)
}

// Replace atomically replaces epochs and revoked JTIs from a panel SyncSandboxAuth snapshot.
func (r *RevocationList) Replace(epochs map[string]int, jtis map[string]int64, now time.Time) {
	if r == nil {
		return
	}
	nowUnix := now.Unix()
	nextEpochs := make(map[string]int, len(epochs))
	for id, ep := range epochs {
		if id != "" && ep > 0 {
			nextEpochs[id] = ep
		}
	}
	nextJTIs := make(map[string]int64, len(jtis))
	for jti, exp := range jtis {
		if jti != "" && exp > nowUnix {
			nextJTIs[jti] = exp
		}
	}
	r.mu.Lock()
	r.epochs = nextEpochs
	r.jtis = nextJTIs
	r.mu.Unlock()
}

// Snapshot returns copies of active epochs and unexpired revoked JTIs for syncing to workers.
func (r *RevocationList) Snapshot(now time.Time) (epochs map[string]int, jtis map[string]int64) {
	if r == nil {
		return nil, nil
	}
	nowUnix := now.Unix()
	r.mu.Lock()
	defer r.mu.Unlock()
	for jti, exp := range r.jtis {
		if exp <= nowUnix {
			delete(r.jtis, jti)
		}
	}
	epochs = make(map[string]int, len(r.epochs))
	for id, ep := range r.epochs {
		epochs[id] = ep
	}
	jtis = make(map[string]int64, len(r.jtis))
	for jti, exp := range r.jtis {
		jtis[jti] = exp
	}
	return epochs, jtis
}

// Check returns ErrRevoked if c has been revoked by JTI or superseded by a newer sandbox epoch.
func (r *RevocationList) Check(c *Claims, now time.Time) error {
	if r == nil || c == nil {
		return nil
	}
	r.mu.RLock()
	minEpoch := r.epochs[c.Sandbox]
	exp, revokedJTI := r.jtis[c.JTI]
	r.mu.RUnlock()
	if minEpoch > 0 && c.Epoch < minEpoch {
		return ErrRevoked
	}
	if revokedJTI && (exp == 0 || exp > now.Unix()-int64(Skew/time.Second)) {
		return ErrRevoked
	}
	return nil
}
