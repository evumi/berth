package vip

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func newTestAllocator(t *testing.T, rng, file string) (*Allocator, *fakeClock) {
	t.Helper()
	a, err := NewAllocator(netip.MustParsePrefix(rng), file)
	if err != nil {
		t.Fatal(err)
	}
	c := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	a.now = c.now
	return a, c
}

func mustGet(t *testing.T, a *Allocator, key string) netip.Addr {
	t.Helper()
	addr, err := a.Get(key)
	if err != nil {
		t.Fatalf("Get(%q): %v", key, err)
	}
	return addr
}

func TestNewAllocatorValidatesRange(t *testing.T) {
	file := filepath.Join(t.TempDir(), "vip.json")
	tests := []struct {
		rng string
		ok  bool
	}{
		{DefaultRange, true},
		{"10.0.0.0/8", true},
		{"10.0.0.0/28", true},
		{"10.0.0.5/24", true}, // masked
		{"10.0.0.0/7", false},
		{"10.0.0.0/29", false},
		{"10.0.0.1/32", false},
		{"fd00::/64", false},
		{"::ffff:10.0.0.0/120", false},
	}
	for _, tt := range tests {
		_, err := NewAllocator(netip.MustParsePrefix(tt.rng), file)
		if (err == nil) != tt.ok {
			t.Errorf("NewAllocator(%s) = %v, want ok=%v", tt.rng, err, tt.ok)
		}
	}
	if _, err := NewAllocator(netip.Prefix{}, file); err == nil {
		t.Error("NewAllocator accepted the zero prefix")
	}
	if _, err := NewAllocator(netip.MustParsePrefix(DefaultRange), ""); err == nil {
		t.Error("NewAllocator accepted an empty state file path")
	}
}

func TestUsableCount(t *testing.T) {
	tests := []struct {
		rng  string
		want uint64
	}{
		{"10.0.0.0/28", 14},
		{"10.0.0.0/25", 126},
		{"10.0.0.0/24", 254},
		{"10.0.0.0/23", 508},
		{DefaultRange, 512 * 254},
	}
	for _, tt := range tests {
		a, _ := newTestAllocator(t, tt.rng, filepath.Join(t.TempDir(), "s"))
		if a.usable != tt.want {
			t.Errorf("%s: usable = %d, want %d", tt.rng, a.usable, tt.want)
		}
		// Brute force agrees for the ranges small enough to walk.
		var n uint64
		for off := range a.size {
			if a.assignable(a.addrAt(off)) {
				n++
			}
		}
		if n != a.usable {
			t.Errorf("%s: walked %d assignable, formula says %d", tt.rng, n, a.usable)
		}
	}
}

func TestGetIsStableAcrossRestarts(t *testing.T) {
	file := filepath.Join(t.TempDir(), "sub", "vip.json")
	a, _ := newTestAllocator(t, DefaultRange, file)
	want := map[string]netip.Addr{}
	for i := range 50 {
		k := fmt.Sprintf("env%d|svc", i)
		want[k] = mustGet(t, a, k)
		if again := mustGet(t, a, k); again != want[k] {
			t.Fatalf("Get(%q) changed %s -> %s", k, want[k], again)
		}
	}
	b, _ := newTestAllocator(t, DefaultRange, file)
	for k, addr := range want {
		if got, ok := b.Lookup(k); !ok || got != addr {
			t.Errorf("after restart Lookup(%q) = %s, %v; want %s", k, got, ok, addr)
		}
		if got := mustGet(t, b, k); got != addr {
			t.Errorf("after restart Get(%q) = %s, want %s", k, got, addr)
		}
	}
	// Deterministic even without state: a fresh allocator puts the first key at the same place.
	c, _ := newTestAllocator(t, DefaultRange, filepath.Join(t.TempDir(), "other.json"))
	if got := mustGet(t, c, "env0|svc"); got != want["env0|svc"] {
		t.Errorf("fresh allocator Get = %s, want %s", got, want["env0|svc"])
	}
}

func TestGetFillsTinyRangeWithoutDuplicates(t *testing.T) {
	a, _ := newTestAllocator(t, "10.9.8.0/28", filepath.Join(t.TempDir(), "vip.json"))
	seen := map[netip.Addr]string{}
	for i := range 14 {
		k := fmt.Sprintf("k%d", i)
		addr := mustGet(t, a, k)
		if prev, dup := seen[addr]; dup {
			t.Fatalf("%s given to both %s and %s", addr, prev, k)
		}
		if addr == netip.MustParseAddr("10.9.8.0") || addr == netip.MustParseAddr("10.9.8.15") {
			t.Fatalf("handed out network/broadcast address %s", addr)
		}
		seen[addr] = k
	}
	if _, err := a.Get("one-too-many"); !errors.Is(err, ErrFull) {
		t.Fatalf("Get on full range: %v, want ErrFull", err)
	}
	if _, ok := a.Lookup("one-too-many"); ok {
		t.Fatal("failed Get left a mapping behind")
	}
}

func TestGetSkipsDotZeroAndDot255(t *testing.T) {
	a, _ := newTestAllocator(t, "10.9.0.0/23", filepath.Join(t.TempDir(), "vip.json"))
	for i := range int(a.usable) {
		addr := mustGet(t, a, fmt.Sprintf("k%d", i))
		if b := addr.As4(); b[3] == 0 || b[3] == 255 {
			t.Fatalf("handed out %s", addr)
		}
	}
	if _, err := a.Get("more"); !errors.Is(err, ErrFull) {
		t.Fatalf("err = %v, want ErrFull", err)
	}
}

func TestRetainEvictsLeastRecentlyUsedIdle(t *testing.T) {
	file := filepath.Join(t.TempDir(), "vip.json")
	a, clock := newTestAllocator(t, "10.9.8.0/28", file) // 14 usable; keep >= 1.4 free, i.e. 2
	for i := range 12 {
		clock.t = clock.t.Add(time.Minute)
		mustGet(t, a, fmt.Sprintf("k%02d", i))
	}
	// 2 free: at the threshold, nothing goes even though most keys are idle.
	a.Retain(map[string]bool{"k00": true})
	if len(a.entries) != 12 {
		t.Fatalf("evicted at the threshold: %d entries left", len(a.entries))
	}
	clock.t = clock.t.Add(time.Minute)
	mustGet(t, a, "k12")
	// 1 free (< 10%): one idle key goes, the oldest idle one. k00 is older but in use.
	a.Retain(map[string]bool{"k00": true, "k12": true})
	if _, ok := a.Lookup("k01"); ok {
		t.Fatal("k01, the least recently used idle key, was kept")
	}
	for _, k := range []string{"k00", "k02", "k12"} {
		if _, ok := a.Lookup(k); !ok {
			t.Fatalf("%s evicted", k)
		}
	}
	if len(a.entries) != 12 {
		t.Fatalf("entries = %d, want 12", len(a.entries))
	}
	// The eviction is on disk.
	b, _ := newTestAllocator(t, "10.9.8.0/28", file)
	if _, ok := b.Lookup("k01"); ok {
		t.Fatal("eviction not persisted")
	}
	if _, ok := b.Lookup("k02"); !ok {
		t.Fatal("k02 lost across restart")
	}
}

func TestRetainRefreshesLastUsed(t *testing.T) {
	a, clock := newTestAllocator(t, "10.9.8.0/28", filepath.Join(t.TempDir(), "vip.json"))
	for i := range 13 {
		mustGet(t, a, fmt.Sprintf("k%02d", i))
	}
	// k00 is the oldest by key order but was used an hour later than the rest.
	clock.t = clock.t.Add(time.Hour)
	a.Retain(map[string]bool{"k00": true}) // evicts k01
	mustGet(t, a, "k13")
	a.Retain(map[string]bool{"k05": true}) // k00 now idle; evicts the oldest idle, k02
	if _, ok := a.Lookup("k00"); !ok {
		t.Fatal("recently used k00 evicted before older idle keys")
	}
	for _, k := range []string{"k01", "k02"} {
		if _, ok := a.Lookup(k); ok {
			t.Fatalf("%s kept", k)
		}
	}
}

func TestReturningKeyKeepsAddress(t *testing.T) {
	a, _ := newTestAllocator(t, DefaultRange, filepath.Join(t.TempDir(), "vip.json"))
	addr := mustGet(t, a, "env|db")
	a.Retain(map[string]bool{}) // service gone, plenty of room
	if got := mustGet(t, a, "env|db"); got != addr {
		t.Fatalf("returning key got %s, want %s", got, addr)
	}
}

func TestStateFileMode(t *testing.T) {
	file := filepath.Join(t.TempDir(), "vip.json")
	a, _ := newTestAllocator(t, DefaultRange, file)
	mustGet(t, a, "k")
	fi, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", fi.Mode().Perm())
	}
}

func TestBadStateIgnored(t *testing.T) {
	tests := []struct {
		name  string
		state string
		keep  []string
	}{
		{"garbage", "{not json", nil},
		{"wrong shape", `[1,2,3]`, nil},
		{"entries filtered", `{"range":"10.9.8.0/28","entries":{
			"good":{"addr":"10.9.8.3","last_used":"2026-01-01T00:00:00Z"},
			"dup":{"addr":"10.9.8.3","last_used":"2026-01-01T00:00:00Z"},
			"outside":{"addr":"10.9.9.3","last_used":"2026-01-01T00:00:00Z"},
			"network":{"addr":"10.9.8.0","last_used":"2026-01-01T00:00:00Z"},
			"broadcast":{"addr":"10.9.8.15","last_used":"2026-01-01T00:00:00Z"},
			"v6":{"addr":"fd00::1","last_used":"2026-01-01T00:00:00Z"},
			"null":null}}`, []string{"dup"}},
	}
	for _, tt := range tests {
		file := filepath.Join(t.TempDir(), "vip.json")
		if err := os.WriteFile(file, []byte(tt.state), 0o600); err != nil {
			t.Fatal(err)
		}
		a, _ := newTestAllocator(t, "10.9.8.0/28", file)
		if len(a.entries) != len(tt.keep) {
			t.Errorf("%s: loaded %d entries, want %v", tt.name, len(a.entries), tt.keep)
		}
		for _, k := range tt.keep {
			if _, ok := a.Lookup(k); !ok {
				t.Errorf("%s: %s dropped", tt.name, k)
			}
		}
		// Still usable, and the next write replaces the bad file.
		mustGet(t, a, "fresh")
	}
}

func TestUnreadableStateIgnored(t *testing.T) {
	dir := t.TempDir()
	// A directory where the file should be cannot be read as a file.
	file := filepath.Join(dir, "vip.json")
	if err := os.Mkdir(file, 0o700); err != nil {
		t.Fatal(err)
	}
	a, _ := newTestAllocator(t, "10.9.8.0/28", file)
	if len(a.entries) != 0 {
		t.Fatal("expected empty state")
	}
	// Persisting fails, so Get must not hand out an address that would not survive a restart.
	if _, err := a.Get("k"); err == nil {
		t.Fatal("Get succeeded without persisting")
	}
	if _, ok := a.Lookup("k"); ok {
		t.Fatal("unpersisted mapping kept")
	}
}

func TestConcurrentGet(t *testing.T) {
	a, _ := newTestAllocator(t, "10.9.0.0/24", filepath.Join(t.TempDir(), "vip.json"))
	var wg sync.WaitGroup
	got := make([]netip.Addr, 100)
	for i := range 100 {
		wg.Go(func() {
			addr, err := a.Get(fmt.Sprintf("k%d", i%50))
			if err != nil {
				t.Error(err)
			}
			got[i] = addr
			a.Lookup("k1")
			if i%10 == 0 {
				a.Retain(map[string]bool{"k1": true})
			}
		})
	}
	wg.Wait()
	for i := range 50 {
		if got[i] != got[i+50] {
			t.Fatalf("k%d got %s and %s", i, got[i], got[i+50])
		}
	}
	seen := map[netip.Addr]bool{}
	for _, addr := range got[:50] {
		if seen[addr] {
			t.Fatalf("duplicate %s", addr)
		}
		seen[addr] = true
	}
}

// A key idle for longer than idleTTL is released even with the range almost empty (a deleted
// environment's id never comes back); one idle for less keeps its address.
func TestRetainReleasesLongIdleKeys(t *testing.T) {
	file := filepath.Join(t.TempDir(), "vip.json")
	a, clock := newTestAllocator(t, DefaultRange, file)
	mustGet(t, a, "env_gone|db")
	keep := mustGet(t, a, "env_live|db")
	clock.t = clock.t.Add(7*24*time.Hour - time.Hour) // just under idleTTL
	a.Retain(map[string]bool{"env_live|db": true})
	if _, ok := a.Lookup("env_gone|db"); !ok {
		t.Fatal("released before idleTTL")
	}
	clock.t = clock.t.Add(2 * time.Hour)
	a.Retain(map[string]bool{"env_live|db": true})
	if _, ok := a.Lookup("env_gone|db"); ok {
		t.Fatal("a key idle for longer than idleTTL was kept")
	}
	if got, ok := a.Lookup("env_live|db"); !ok || got != keep {
		t.Fatalf("live key %v %v, want %v", got, ok, keep)
	}
	b, _ := newTestAllocator(t, DefaultRange, file)
	if _, ok := b.Lookup("env_gone|db"); ok {
		t.Fatal("release not persisted")
	}
}
