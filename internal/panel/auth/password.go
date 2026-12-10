// Package auth handles passwords, sessions, CSRF, login rate limiting and the HTTP middleware
// that loads the caller and their org membership.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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

// DefaultParams follow the OWASP Password Storage Cheat Sheet low-memory equivalent Argon2id
// tier (7 MiB, t=5, p=1). Compared with 64 MiB (t=3, p=2), each concurrent verification uses
// ~9x less memory and avoids per-hash goroutine fan-out, letting concurrent logins run
// immediately without any application-layer lock or queue while keeping Argon2id's memory-hard
// resistance against GPU/ASIC cracking. Existing hashes carry their own parameters in PHC form
// and verify unchanged; NeedsRehash lets login transparently migrate legacy 64 MiB hashes.
var DefaultParams = Params{Memory: 7 * 1024, Time: 5, Threads: 1, SaltLen: 16, KeyLen: 32}

// MaxPasswordLen bounds input so hashing cost stays predictable.
const MaxPasswordLen = 1024

var (
	errBadHash = errors.New("auth: malformed password hash")
	// ErrHashCanceled wraps ctx.Err() when the caller's context already ended before password
	// hashing/verification started.
	ErrHashCanceled = errors.New("auth: password hash canceled")
)

var b64 = base64.RawStdEncoding

// Password hashes run concurrently without an application-level mutex or queue so independent
// users never wait on each other during login. Once all in-flight hashes finish, a single
// debounced FreeOSMemory returns the transient Argon2id work areas to the OS so steady-state
// panel RSS stays lean without stalling concurrent logins with back-to-back STW GCs.
var (
	activeHashes atomic.Int32
	reclaimMu    sync.Mutex
	reclaimTimer *time.Timer
	reclaimDelay = 250 * time.Millisecond
	// Seams for tests.
	idKey      = argon2.IDKey
	freeMemory = debug.FreeOSMemory
)

func scheduleMemoryRelease() {
	reclaimMu.Lock()
	delay := reclaimDelay
	if delay <= 0 {
		fn := freeMemory
		reclaimMu.Unlock()
		if activeHashes.Load() == 0 && fn != nil {
			fn()
		}
		return
	}
	if reclaimTimer != nil {
		reclaimTimer.Reset(delay)
		reclaimMu.Unlock()
		return
	}
	reclaimTimer = time.AfterFunc(delay, func() {
		reclaimMu.Lock()
		fn := freeMemory
		reclaimMu.Unlock()
		if activeHashes.Load() == 0 && fn != nil {
			fn()
		}
	})
	reclaimMu.Unlock()
}

func stopMemoryRelease() {
	reclaimMu.Lock()
	if reclaimTimer != nil {
		reclaimTimer.Stop()
		reclaimTimer = nil
	}
	reclaimMu.Unlock()
}

// deriveKeyContext runs argon2id immediately and lock-free while respecting pre-start context
// cancellation.
func deriveKeyContext(ctx context.Context, password, salt []byte, p Params, keyLen uint32) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrHashCanceled, err)
	}
	activeHashes.Add(1)
	defer func() {
		if activeHashes.Add(-1) == 0 {
			scheduleMemoryRelease()
		}
	}()
	return idKey(password, salt, p.Time, p.Memory, p.Threads, keyLen), nil
}

// HashPassword returns a PHC-formatted argon2id hash.
func HashPassword(password string) (string, error) {
	return HashPasswordContext(context.Background(), password)
}

// HashPasswordContext returns a PHC-formatted argon2id hash using DefaultParams.
func HashPasswordContext(ctx context.Context, password string) (string, error) {
	return HashPasswordWithParams(ctx, password, DefaultParams)
}

// HashPasswordWithParams returns a PHC-formatted argon2id hash using explicit parameters.
func HashPasswordWithParams(ctx context.Context, password string, p Params) (string, error) {
	salt := make([]byte, p.SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: salt: %w", err)
	}
	key, err := deriveKeyContext(ctx, []byte(password), salt, p, p.KeyLen)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.Memory, p.Time, p.Threads,
		b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

func parseArgon2Hash(encoded string) (Params, []byte, []byte, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return Params{}, nil, nil, errBadHash
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return Params{}, nil, nil, errBadHash
	}
	var p Params
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.Memory, &p.Time, &p.Threads); err != nil {
		return Params{}, nil, nil, errBadHash
	}
	// Refuse absurd parameters from a tampered row rather than burn CPU/RAM.
	if p.Memory == 0 || p.Memory > 1<<21 || p.Time == 0 || p.Time > 64 || p.Threads == 0 {
		return Params{}, nil, nil, errBadHash
	}
	salt, err := b64.DecodeString(parts[4])
	if err != nil {
		return Params{}, nil, nil, errBadHash
	}
	want, err := b64.DecodeString(parts[5])
	if err != nil || len(want) == 0 || len(want) > 128 {
		return Params{}, nil, nil, errBadHash
	}
	p.SaltLen = uint32(len(salt))
	p.KeyLen = uint32(len(want))
	return p, salt, want, nil
}

// NeedsRehash reports whether a valid encoded hash uses parameters different from DefaultParams
// (for example, a legacy 64 MiB hash that should transparently migrate on the next login).
func NeedsRehash(encoded string) bool {
	p, _, _, err := parseArgon2Hash(encoded)
	if err != nil {
		return false
	}
	d := DefaultParams
	return p.Memory != d.Memory || p.Time != d.Time || p.Threads != d.Threads ||
		p.SaltLen != d.SaltLen || p.KeyLen != d.KeyLen
}

// VerifyPassword reports whether password matches the encoded hash, in constant time.
func VerifyPassword(encoded, password string) (bool, error) {
	return VerifyPasswordContext(context.Background(), encoded, password)
}

// VerifyPasswordContext reports whether password matches the encoded hash, in constant time,
// running concurrently with other callers without any global lock or queue.
func VerifyPasswordContext(ctx context.Context, encoded, password string) (bool, error) {
	p, salt, want, err := parseArgon2Hash(encoded)
	if err != nil {
		return false, err
	}
	got, err := deriveKeyContext(ctx, []byte(password), salt, p, uint32(len(want)))
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// dummyHashFor returns a deterministic dummy PHC hash with p's cost parameters so DummyVerify
// spends the same time as a real check without precomputing an extra hash on startup.
func dummyHashFor(p Params) string {
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.Memory, p.Time, p.Threads,
		b64.EncodeToString(make([]byte, p.SaltLen)), b64.EncodeToString(make([]byte, p.KeyLen)))
}

// DummyVerify spends the same time as a real verification. Call it when the user does not
// exist so login timing does not reveal which emails are registered.
func DummyVerify(password string) {
	_ = DummyVerifyContext(context.Background(), password)
}

// DummyVerifyContext is the context-aware form of DummyVerify. It returns ErrHashCanceled
// (wrapping ctx.Err()) if ctx already ended before verification starts.
func DummyVerifyContext(ctx context.Context, password string) error {
	_, err := VerifyPasswordContext(ctx, dummyHashFor(DefaultParams), password)
	return err
}
