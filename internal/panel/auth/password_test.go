package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"
)

func TestHashesRunConcurrentlyWithoutQueue(t *testing.T) {
	origKey, origFree, origDelay := idKey, freeMemory, reclaimDelay
	t.Cleanup(func() {
		stopMemoryRelease()
		idKey, freeMemory, reclaimDelay = origKey, origFree, origDelay
	})
	stopMemoryRelease()
	reclaimDelay = 0

	// Generate a real hash before installing the concurrency barrier hook.
	h, err := HashPasswordWithParams(context.Background(), "correct horse", Params{Memory: 1024, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32})
	if err != nil {
		t.Fatal(err)
	}

	const workers = 8
	var running, maxRunning, calls, frees atomic.Int32
	allEntered := make(chan struct{})
	var closeOnce sync.Once

	idKey = func(password, salt []byte, time_, memory uint32, threads uint8, keyLen uint32) []byte {
		calls.Add(1)
		n := running.Add(1)
		for {
			m := maxRunning.Load()
			if n <= m || maxRunning.CompareAndSwap(m, n) {
				break
			}
		}
		if n == workers {
			closeOnce.Do(func() { close(allEntered) })
		}
		// Every goroutine blocks inside idKey until ALL workers have entered simultaneously.
		// Any application-layer mutex or semaphore smaller than workers would time out here.
		select {
		case <-allEntered:
		case <-time.After(2 * time.Second):
			t.Errorf("timed out waiting for %d concurrent verifications to overlap (max seen=%d)", workers, maxRunning.Load())
		}
		running.Add(-1)
		return argon2.IDKey(password, salt, 1, 1024, 1, keyLen)
	}
	freeMemory = func() { frees.Add(1) }

	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			switch i % 3 {
			case 0:
				if ok, err := VerifyPassword(h, "correct horse"); err != nil || !ok {
					t.Errorf("verify: %v %v", ok, err)
				}
			case 1:
				if _, err := HashPassword("other"); err != nil {
					t.Error(err)
				}
			default:
				DummyVerify("guess")
			}
		})
	}
	wg.Wait()
	if got := maxRunning.Load(); got != workers {
		t.Fatalf("max concurrent argon2 runs = %d, want %d (overlapping)", got, workers)
	}
	if calls.Load() != workers {
		t.Fatalf("%d runs, want %d", calls.Load(), workers)
	}
	if frees.Load() == 0 {
		t.Fatal("expected memory release after concurrent burst drained")
	}
}

func TestDummyVerifyRunsOneHash(t *testing.T) {
	origKey, origFree, origDelay := idKey, freeMemory, reclaimDelay
	t.Cleanup(func() {
		stopMemoryRelease()
		idKey, freeMemory, reclaimDelay = origKey, origFree, origDelay
	})
	stopMemoryRelease()
	reclaimDelay = 0
	var calls atomic.Int32
	idKey = func(password, salt []byte, time_, memory uint32, threads uint8, keyLen uint32) []byte {
		calls.Add(1)
		return argon2.IDKey(password, salt, 1, 1024, 1, keyLen)
	}
	freeMemory = func() {}

	DummyVerify("guess")
	DummyVerify("guess")
	if got := calls.Load(); got != 2 {
		t.Fatalf("two dummy verifications ran %d argon2 runs, want 2", got)
	}
	p := DefaultParams
	dummy := dummyHashFor(p)
	want := fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$", argon2.Version, p.Memory, p.Time, p.Threads)
	if !strings.HasPrefix(dummy, want) {
		t.Fatalf("dummy hash %q, want prefix %q", dummy, want)
	}
	if ok, err := VerifyPassword(dummy, ""); err != nil || ok {
		t.Fatalf("dummy hash verifies: %v %v", ok, err)
	}
}

func TestVerifyPasswordContextPreCanceled(t *testing.T) {
	origKey, origFree := idKey, freeMemory
	t.Cleanup(func() {
		stopMemoryRelease()
		idKey, freeMemory = origKey, origFree
	})
	stopMemoryRelease()
	var calls atomic.Int32
	idKey = func(password, salt []byte, time_, memory uint32, threads uint8, keyLen uint32) []byte {
		calls.Add(1)
		return argon2.IDKey(password, salt, 1, 1024, 1, keyLen)
	}
	freeMemory = func() {}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := HashPasswordContext(ctx, "secret"); !errors.Is(err, context.Canceled) || !errors.Is(err, ErrHashCanceled) {
		t.Fatalf("want ErrHashCanceled wrapping Canceled, got %v", err)
	}
	if err := DummyVerifyContext(ctx, "secret"); !errors.Is(err, context.Canceled) || !errors.Is(err, ErrHashCanceled) {
		t.Fatalf("DummyVerifyContext want ErrHashCanceled, got %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("pre-canceled context executed %d argon2 calls, want 0", calls.Load())
	}
}

func TestLegacyHashVerifiesAndNeedsRehash(t *testing.T) {
	origDelay, origParams := reclaimDelay, DefaultParams
	t.Cleanup(func() {
		stopMemoryRelease()
		reclaimDelay = origDelay
		DefaultParams = origParams
	})
	stopMemoryRelease()
	reclaimDelay = 0
	// auth_test.go lowers DefaultParams in init(); test with the production OWASP 7 MiB tier.
	DefaultParams = Params{Memory: 7 * 1024, Time: 5, Threads: 1, SaltLen: 16, KeyLen: 32}

	// Exercise a real Berth v0.5.0 legacy hash (64 MiB, t=3, p=2) end-to-end.
	legacyParams := Params{Memory: 64 * 1024, Time: 3, Threads: 2, SaltLen: 16, KeyLen: 32}
	legacyHash, err := HashPasswordWithParams(context.Background(), "legacy-password-123", legacyParams)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(legacyHash, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Fatalf("unexpected legacy hash format: %q", legacyHash)
	}
	ok, err := VerifyPassword(legacyHash, "legacy-password-123")
	if err != nil || !ok {
		t.Fatalf("legacy hash failed to verify: ok=%v err=%v", ok, err)
	}
	if !NeedsRehash(legacyHash) {
		t.Fatal("legacy 64 MiB hash should report NeedsRehash=true")
	}

	// Simulate a hash created by alexedwards/argon2id DefaultParams (64 MiB, t=1, p=2).
	alexHash, err := HashPasswordWithParams(context.Background(), "alex-password-123", Params{Memory: 64 * 1024, Time: 1, Threads: 2, SaltLen: 16, KeyLen: 32})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := VerifyPassword(alexHash, "alex-password-123"); err != nil || !ok {
		t.Fatalf("alexedwards-style hash failed to verify: ok=%v err=%v", ok, err)
	}
	if !NeedsRehash(alexHash) {
		t.Fatal("alexedwards-style 64 MiB hash should report NeedsRehash=true")
	}

	// Current DefaultParams (7 MiB, t=5, p=1) should verify and NOT need rehash.
	freshHash, err := HashPassword("fresh-password-123")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(freshHash, "$argon2id$v=19$m=7168,t=5,p=1$") {
		t.Fatalf("unexpected DefaultParams hash prefix: %q", freshHash)
	}
	if ok, err := VerifyPassword(freshHash, "fresh-password-123"); err != nil || !ok {
		t.Fatalf("fresh hash failed to verify: ok=%v err=%v", ok, err)
	}
	if NeedsRehash(freshHash) {
		t.Fatal("fresh DefaultParams hash should report NeedsRehash=false")
	}
}
