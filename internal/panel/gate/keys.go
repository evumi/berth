package gate

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// KeyRing holds the gate signing key. Files under dir (0700):
//
//	signing.key   32-byte Ed25519 seed of the current key (0600)
//	previous.pub  32-byte public key of the key before the last rotation (0600), optional
//
// Edges get both public keys, so tokens signed before a rotation keep working until they
// expire (at most TokenTTL for gate tokens; share links signed with the previous key stop
// working at the next rotation).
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

// LoadKeyRing reads the keys in dir, creating a signing key when there is none.
func LoadKeyRing(dir string) (*KeyRing, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("gate keys: %w", err)
	}
	k := &KeyRing{dir: dir}
	seed, err := os.ReadFile(filepath.Join(dir, seedFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := k.rotateLocked(false); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, fmt.Errorf("gate keys: %w", err)
	case len(seed) != ed25519.SeedSize:
		return nil, fmt.Errorf("gate keys: %s is not a %d-byte seed", seedFile, ed25519.SeedSize)
	default:
		k.cur = ed25519.NewKeyFromSeed(seed)
	}
	if b, err := os.ReadFile(filepath.Join(dir, prevFile)); err == nil && len(b) == ed25519.PublicKeySize {
		k.prev = ed25519.PublicKey(b)
	}
	return k, nil
}

// Rotate makes a new signing key current and keeps the old public key as previous (the one
// before that is dropped).
func (k *KeyRing) Rotate() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.rotateLocked(true)
}

func (k *KeyRing) rotateLocked(keepPrev bool) error {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("gate keys: %w", err)
	}
	if keepPrev && k.cur != nil {
		pub := k.cur.Public().(ed25519.PublicKey)
		if err := writeFile(k.dir, prevFile, pub); err != nil {
			return err
		}
		k.prev = pub
	}
	if err := writeFile(k.dir, seedFile, priv.Seed()); err != nil {
		return err
	}
	k.cur = priv
	return nil
}

// Signer is the current private key.
func (k *KeyRing) Signer() ed25519.PrivateKey {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.cur
}

// PublicKeys are the current and, during a rotation, the previous public key.
func (k *KeyRing) PublicKeys() [][]byte {
	k.mu.RLock()
	defer k.mu.RUnlock()
	out := [][]byte{append([]byte(nil), k.cur.Public().(ed25519.PublicKey)...)}
	if k.prev != nil {
		out = append(out, append([]byte(nil), k.prev...))
	}
	return out
}

// DeriveHMACKey deterministically derives a 32-byte HMAC key from the current signing key seed
// scoped to purpose. Returns nil if the key ring has no signing key.
func (k *KeyRing) DeriveHMACKey(purpose string) []byte {
	if k == nil {
		return nil
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	if len(k.cur) != ed25519.PrivateKeySize {
		return nil
	}
	mac := hmac.New(sha256.New, k.cur.Seed())
	_, _ = mac.Write([]byte(purpose))
	return mac.Sum(nil)
}

func writeFile(dir, name string, b []byte) error {
	tmp, err := os.CreateTemp(dir, ".tmp-"+name+"-*")
	if err != nil {
		return fmt.Errorf("gate keys: %w", err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(b)
		if err == nil {
			err = tmp.Sync()
		}
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp.Name(), filepath.Join(dir, name))
		}
		if err != nil {
			return fmt.Errorf("gate keys: %w", err)
		}
		return nil
	}
	tmp.Close()
	return fmt.Errorf("gate keys: chmod %s", name)
}
