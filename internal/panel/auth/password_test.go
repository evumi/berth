package auth

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"
)

// fakeKDF counts argon2 runs and the most that ran at once; frees counts memory releases.
type fakeKDF struct {
	running, maxRunning, calls, frees atomic.Int32
}

func (f *fakeKDF) install(t *testing.T) {
	t.Helper()
	origKey, origFree := idKey, freeMemory
	t.Cleanup(func() { idKey, freeMemory = origKey, origFree })
	idKey = func(password, salt []byte, time_, memory uint32, threads uint8, keyLen uint32) []byte {
		f.calls.Add(1)
		n := f.running.Add(1)
		for {
			m := f.maxRunning.Load()
			if n <= m || f.maxRunning.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		f.running.Add(-1)
		return argon2.IDKey(password, salt, time_, memory, threads, keyLen)
	}
	freeMemory = func() { f.frees.Add(1) }
}

func TestHashesRunOneAtATime(t *testing.T) {
	f := &fakeKDF{}
	f.install(t)
	h, err := HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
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
		}()
	}
	wg.Wait()
	if got := f.maxRunning.Load(); got != 1 {
		t.Fatalf("at most %d argon2 runs at once, want 1", got)
	}
	if f.calls.Load() != 9 || f.frees.Load() != 9 {
		t.Fatalf("%d runs, %d memory releases, want 9 each", f.calls.Load(), f.frees.Load())
	}
}

func TestDummyVerifyRunsOneHash(t *testing.T) {
	f := &fakeKDF{}
	f.install(t)
	DummyVerify("guess")
	DummyVerify("guess")
	if got := f.calls.Load(); got != 2 {
		t.Fatalf("two dummy verifications ran %d argon2 runs, want 2", got)
	}
	// Same cost as a real hash: the parameters of the current defaults.
	p := DefaultParams
	want := fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$", argon2.Version, p.Memory, p.Time, p.Threads)
	if !strings.HasPrefix(dummyHash, want) {
		t.Fatalf("dummy hash %q, want prefix %q", dummyHash, want)
	}
	if ok, err := VerifyPassword(dummyHash, ""); err != nil || ok {
		t.Fatalf("dummy hash verifies: %v %v", ok, err)
	}
}
