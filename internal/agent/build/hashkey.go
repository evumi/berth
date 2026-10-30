package build

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// hashKeyFile holds the node's random secrets-hash key under Config.StateDir.
const hashKeyFile = "build-hash.key"

// loadHashKey reads the node's secrets-hash key from dir, creating it on first use. A key that
// stays put keeps Railpack's secret layers cached across agent restarts; losing it only costs
// one rebuild of those layers. Each node has its own key, as each has its own build cache.
func loadHashKey(dir string) ([]byte, error) {
	path := filepath.Join(dir, hashKeyFile)
	b, err := os.ReadFile(path)
	if err == nil && len(b) == 32 {
		return b, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("build: read %s: %w", path, err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".build-hash-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(key); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return nil, err
	}
	return key, nil
}

// orgHashKey derives the org's secrets-hash key, so one org's hashes say nothing about another's.
func (b *Builder) orgHashKey(orgID string) []byte {
	h := hmac.New(sha256.New, b.hashKey)
	h.Write([]byte("berth secrets-hash\x00" + orgID))
	return h.Sum(nil)
}
