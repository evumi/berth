package vip

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/atomicfile"
)

// DefaultRange is the RFC 2544 benchmarking range: never routed on the internet, so a VIP
// cannot shadow a real destination a container wants to reach.
const DefaultRange = "198.18.0.0/15"

// ErrFull is returned by Get when every address in the range is taken.
var ErrFull = errors.New("vip: address range exhausted")

// Keep at least this share of the range free; below it unused reservations are evicted.
const minFreeDivisor = 10

// A key not in use for this long is released whatever the free space: environment ids are never
// reused, so the reservation of a deleted environment (or closed preview) would otherwise stay
// until the range is nine tenths full, and every new key rewrites them all to disk. A week
// still covers a service that is stopped and comes back.
const idleTTL = 7 * 24 * time.Hour

// A retained key's last-used time is written to disk at most this often, so a reconcile loop
// does not rewrite the state file on every pass. LRU order only needs coarse times.
const touchPersistEvery = time.Hour

// Allocator hands out stable addresses from Range for keys ("<env id>|<alias>"), persisted in
// StateFile (JSON, 0600, atomic temp+rename), so a restarted agent gives every key the address
// clients may still have cached.
type Allocator struct {
	rng       netip.Prefix
	base      uint32
	size      uint64 // addresses in the range
	usable    uint64 // addresses Get may hand out
	stateFile string
	now       func() time.Time

	mu      sync.RWMutex
	entries map[string]*entry
	byAddr  map[netip.Addr]string
}

type entry struct {
	Addr     netip.Addr `json:"addr"`
	LastUsed time.Time  `json:"last_used"`
	// persisted is LastUsed as last written, to rate-limit touch-only writes.
	persisted time.Time
}

type stateDoc struct {
	Range   string            `json:"range"`
	Entries map[string]*entry `json:"entries"`
}

// NewAllocator validates rng (IPv4, /8 to /28) and loads stateFile. An unreadable or corrupt
// state file is not an error: the allocator starts empty and the next allocation rewrites it.
func NewAllocator(rng netip.Prefix, stateFile string) (*Allocator, error) {
	if !rng.IsValid() || !rng.Addr().Is4() {
		return nil, fmt.Errorf("vip: range %s: must be an IPv4 prefix", rng)
	}
	if b := rng.Bits(); b < 8 || b > 28 {
		return nil, fmt.Errorf("vip: range %s: prefix length must be between 8 and 28", rng)
	}
	if stateFile == "" {
		return nil, errors.New("vip: state file path is required")
	}
	rng = rng.Masked()
	ip := rng.Addr().As4()
	size := uint64(1) << (32 - rng.Bits())
	a := &Allocator{
		rng:       rng,
		base:      binary.BigEndian.Uint32(ip[:]),
		size:      size,
		usable:    usableCount(rng.Bits(), size),
		stateFile: stateFile,
		now:       time.Now,
		entries:   map[string]*entry{},
		byAddr:    map[netip.Addr]string{},
	}
	a.load()
	return a, nil
}

// usableCount counts offsets 1..size-2 whose last octet is neither 0 nor 255.
func usableCount(bits int, size uint64) uint64 {
	if bits <= 24 {
		// Whole /24 blocks, each with .1-.254 usable; the range's first and last are .0 and .255.
		return size / 256 * 254
	}
	// Inside one /24, only the range's own first and last can end in .0 or .255.
	return size - 2
}

func (a *Allocator) addrAt(off uint64) netip.Addr {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], a.base+uint32(off))
	return netip.AddrFrom4(b)
}

func (a *Allocator) assignable(addr netip.Addr) bool {
	if !addr.Is4() || !a.rng.Contains(addr) {
		return false
	}
	b := addr.As4()
	off := uint64(binary.BigEndian.Uint32(b[:]) - a.base)
	return off != 0 && off != a.size-1 && b[3] != 0 && b[3] != 255
}

func (a *Allocator) load() {
	data, err := os.ReadFile(a.stateFile)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("vip: ignoring unreadable allocation state", "file", a.stateFile, "err", err)
		}
		return
	}
	var doc stateDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		slog.Warn("vip: ignoring corrupt allocation state", "file", a.stateFile, "err", err)
		return
	}
	// Sorted so that a (hand-edited) duplicate address resolves the same way every start.
	keys := make([]string, 0, len(doc.Entries))
	for k := range doc.Entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		e := doc.Entries[k]
		if e == nil || !a.assignable(e.Addr) {
			continue
		}
		if _, dup := a.byAddr[e.Addr]; dup {
			continue
		}
		e.persisted = e.LastUsed
		a.entries[k] = e
		a.byAddr[e.Addr] = k
	}
}

// Lookup returns the address already allocated to key, if any.
func (a *Allocator) Lookup(key string) (netip.Addr, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if e, ok := a.entries[key]; ok {
		return e.Addr, true
	}
	return netip.Addr{}, false
}

// Get returns key's address, allocating one if needed. A new key starts at an offset derived
// from sha256(key), so the same key tends to land on the same address even if state is lost.
func (a *Allocator) Get(key string) (netip.Addr, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if e, ok := a.entries[key]; ok {
		return e.Addr, nil
	}
	if uint64(len(a.entries)) >= a.usable {
		return netip.Addr{}, ErrFull
	}
	sum := sha256.Sum256([]byte(key))
	start := binary.BigEndian.Uint64(sum[:8]) % a.size
	for i := range a.size {
		addr := a.addrAt((start + i) % a.size)
		if !a.assignable(addr) {
			continue
		}
		if _, taken := a.byAddr[addr]; taken {
			continue
		}
		e := &entry{Addr: addr, LastUsed: a.now()}
		a.entries[key] = e
		a.byAddr[addr] = key
		if err := a.persistLocked(); err != nil {
			// Unpersisted, the address could move after a restart; refuse rather than hand it out.
			delete(a.entries, key)
			delete(a.byAddr, addr)
			return netip.Addr{}, err
		}
		return addr, nil
	}
	return netip.Addr{}, ErrFull
}

// Retain marks keys as in use now. Keys not in use keep their reservation, so a service that
// comes back gets its old address, for idleTTL, or until less than a tenth of the range is free;
// then the least recently used of them are evicted.
func (a *Allocator) Retain(keys map[string]bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	dirty := false
	for k, inUse := range keys {
		e, ok := a.entries[k]
		if !inUse || !ok {
			continue
		}
		e.LastUsed = now
		if now.Sub(e.persisted) >= touchPersistEvery {
			dirty = true
		}
	}
	for k, e := range a.entries {
		if !keys[k] && now.Sub(e.LastUsed) > idleTTL {
			delete(a.byAddr, e.Addr)
			delete(a.entries, k)
			dirty = true
		}
	}
	free := a.usable - uint64(len(a.entries))
	if free*minFreeDivisor < a.usable {
		var idle []string
		for k := range a.entries {
			if !keys[k] {
				idle = append(idle, k)
			}
		}
		slices.SortFunc(idle, func(x, y string) int {
			return cmp.Or(a.entries[x].LastUsed.Compare(a.entries[y].LastUsed), cmp.Compare(x, y))
		})
		for _, k := range idle {
			if free*minFreeDivisor >= a.usable {
				break
			}
			delete(a.byAddr, a.entries[k].Addr)
			delete(a.entries, k)
			free++
			dirty = true
		}
	}
	if dirty {
		if err := a.persistLocked(); err != nil {
			// The in-memory state stays authoritative; the next write retries.
			slog.Warn("vip: persist allocation state", "file", a.stateFile, "err", err)
		}
	}
}

func (a *Allocator) persistLocked() error {
	doc := stateDoc{Range: a.rng.String(), Entries: a.entries}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("vip: encode state: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(a.stateFile), 0o700); err != nil {
		return fmt.Errorf("vip: state dir: %w", err)
	}
	if err := atomicfile.Write(a.stateFile, data, 0o600); err != nil {
		return fmt.Errorf("vip: %w", err)
	}
	for _, e := range a.entries {
		e.persisted = e.LastUsed
	}
	return nil
}
