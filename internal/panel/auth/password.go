// Package auth handles passwords, sessions, CSRF, login rate limiting and the HTTP middleware
// that loads the caller and their org membership.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"

	"golang.org/x/crypto/argon2"
)

// Params are argon2id cost parameters. Memory is in KiB.
type Params struct {
	Memory  uint32
	Time    uint32
	Threads uint8
	SaltLen uint32
	KeyLen  uint32
}

// DefaultParams follow the RFC 9106 second recommendation (64 MiB, t=3). Tests may lower
// them; hashes record their own parameters so verification is unaffected.
var DefaultParams = Params{Memory: 64 * 1024, Time: 3, Threads: 2, SaltLen: 16, KeyLen: 32}

// MaxPasswordLen bounds input so hashing cost stays predictable.
const MaxPasswordLen = 1024

var errBadHash = errors.New("auth: malformed password hash")

var b64 = base64.RawStdEncoding

// Every argon2id computation allocates its whole memory cost (64 MiB by default) at once, and
// the panel's steady heap is a few MiB. Unbounded, a burst of parallel logins multiplied that
// (6 at once took the panel from 45 MiB to 415 MiB RSS), and because the panel allocates so
// little otherwise, the garbage stayed resident until the next forced GC and scavenge, minutes
// later. So hashes run one at a time, and each returns its memory to the OS right away.
var (
	hashSlot = make(chan struct{}, 1)
	// Seams for tests.
	idKey      = argon2.IDKey
	freeMemory = debug.FreeOSMemory
)

// deriveKey runs argon2id under hashSlot. Concurrent callers queue; a hash takes tens of
// milliseconds, and the login limiter bounds how many one client can queue.
func deriveKey(password, salt []byte, p Params, keyLen uint32) []byte {
	hashSlot <- struct{}{}
	defer func() { <-hashSlot }()
	key := idKey(password, salt, p.Time, p.Memory, p.Threads, keyLen)
	// The work area is garbage now; a forced GC of the small heap costs a few ms.
	freeMemory()
	return key
}

// HashPassword returns a PHC-formatted argon2id hash.
func HashPassword(password string) (string, error) {
	p := DefaultParams
	salt := make([]byte, p.SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: salt: %w", err)
	}
	key := deriveKey([]byte(password), salt, p, p.KeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.Memory, p.Time, p.Threads,
		b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

// VerifyPassword reports whether password matches the encoded hash, in constant time.
func VerifyPassword(encoded, password string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, errBadHash
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false, errBadHash
	}
	var p Params
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.Memory, &p.Time, &p.Threads); err != nil {
		return false, errBadHash
	}
	// Refuse absurd parameters from a tampered row rather than burn the CPU.
	if p.Memory == 0 || p.Memory > 1<<21 || p.Time == 0 || p.Time > 64 || p.Threads == 0 {
		return false, errBadHash
	}
	salt, err := b64.DecodeString(parts[4])
	if err != nil {
		return false, errBadHash
	}
	want, err := b64.DecodeString(parts[5])
	if err != nil || len(want) == 0 || len(want) > 128 {
		return false, errBadHash
	}
	got := deriveKey([]byte(password), salt, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

var (
	dummyOnce sync.Once
	dummyHash string
)

// DummyVerify spends the same time as a real verification. Call it when the user does not
// exist so login timing does not reveal which emails are registered.
func DummyVerify(password string) {
	// The cost depends only on the parameters, so the dummy needs no real hash (computing one
	// was a second 64 MiB argon2 run on the first unknown email).
	dummyOnce.Do(func() {
		p := DefaultParams
		dummyHash = fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.Memory, p.Time, p.Threads,
			b64.EncodeToString(make([]byte, p.SaltLen)), b64.EncodeToString(make([]byte, p.KeyLen)))
	})
	_, _ = VerifyPassword(dummyHash, password)
}
