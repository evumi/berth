package coldarchive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/evumi/berth/internal/panel/telemetry"
)

const (
	defaultPlainCacheMaxBytes   int64 = 256 << 20 // 256 MiB bounded decrypted staging cache
	defaultPlainCacheMaxEntries       = 256
)

type plainCacheKey struct {
	orgID   string
	orgSlug string
	dataset string
	dayUTC  string
	part    string
	sha256  string
}

type plainCacheEntry struct {
	key     plainCacheKey
	relPath string // "<orgSlug>/<hash>-<seq>.parquet"
	path    string // "<cacheDir>/<orgSlug>/<hash>-<seq>.parquet"
	size    int64
	pins    int
	deleted bool // marked by evictOrg/evictPart while pinned; unlinked when final pin releases
	prev    *plainCacheEntry
	next    *plainCacheEntry
}

type inflightCacheFill struct {
	done    chan struct{}
	evicted bool
}

// plainParquetCache is a bounded LRU disk cache of verified, decrypted Parquet partitions
// under <DataDir>/archive/.cache/<orgSlug>/ so repeated analytical queries over encrypted or
// remote S3 partitions avoid re-downloading and re-decrypting on every query.
//
// Entries are reference-counted (pinned) while callers open file descriptors or hardlink them
// into a query staging directory: LRU eviction skips pinned entries, and explicit org/part
// invalidation defers unlinking until the final pin releases.
type plainParquetCache struct {
	mu          sync.Mutex
	cacheDir    string
	maxBytes    int64
	maxEntries  int
	curBytes    int64
	nextSeq     uint64
	entries     map[plainCacheKey]*plainCacheEntry
	tracked     map[string]bool // relPath -> true while file is owned by cache or pinned-deleted
	inflight    map[plainCacheKey]*inflightCacheFill
	pinnedOrg   map[string]int
	inflightOrg map[string]int
	head        *plainCacheEntry // MRU
	tail        *plainCacheEntry // LRU
}

func newPlainParquetCache(cacheDir string, maxBytes int64, maxEntries int) *plainParquetCache {
	if maxBytes <= 0 {
		maxBytes = defaultPlainCacheMaxBytes
	}
	if maxEntries <= 0 {
		maxEntries = defaultPlainCacheMaxEntries
	}
	return &plainParquetCache{
		cacheDir:    cacheDir,
		maxBytes:    maxBytes,
		maxEntries:  maxEntries,
		entries:     make(map[plainCacheKey]*plainCacheEntry),
		tracked:     make(map[string]bool),
		inflight:    make(map[plainCacheKey]*inflightCacheFill),
		pinnedOrg:   make(map[string]int),
		inflightOrg: make(map[string]int),
	}
}

func (k plainCacheKey) hashHex() string {
	h := sha256.New()
	writePart := func(s string) {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	writePart(k.orgID)
	writePart(k.orgSlug)
	writePart(k.dataset)
	writePart(k.dayUTC)
	writePart(k.part)
	writePart(k.sha256)
	var sum [32]byte
	h.Sum(sum[:0])
	return hex.EncodeToString(sum[:])
}

func (c *plainParquetCache) pushFrontLocked(e *plainCacheEntry) {
	e.prev = nil
	e.next = c.head
	if c.head != nil {
		c.head.prev = e
	} else {
		c.tail = e
	}
	c.head = e
}

func (c *plainParquetCache) unlinkLocked(e *plainCacheEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else if c.head == e {
		c.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else if c.tail == e {
		c.tail = e.prev
	}
	e.prev = nil
	e.next = nil
}

func (c *plainParquetCache) moveFrontLocked(e *plainCacheEntry) {
	if c.head == e {
		return
	}
	c.unlinkLocked(e)
	c.pushFrontLocked(e)
}

func (c *plainParquetCache) removeEntryLocked(e *plainCacheEntry) {
	c.unlinkLocked(e)
	delete(c.entries, e.key)
	c.curBytes -= e.size
}

func (c *plainParquetCache) hasOrgEntriesLocked(orgSlug string) bool {
	for k := range c.entries {
		if k.orgSlug == orgSlug {
			return true
		}
	}
	return false
}

// evictLRULocked evicts unpinned entries from the LRU tail until both curBytes and entry count
// are within budget (or only pinned/kept entries remain). Caller holds c.mu.
func (c *plainParquetCache) evictLRULocked(keep *plainCacheEntry) []string {
	var evictPaths []string
	for victim := c.tail; victim != nil && (c.curBytes > c.maxBytes || len(c.entries) > c.maxEntries); {
		prev := victim.prev
		if victim == keep || victim.pins > 0 {
			victim = prev
			continue
		}
		c.removeEntryLocked(victim)
		delete(c.tracked, victim.relPath)
		evictPaths = append(evictPaths, victim.path)
		victim = prev
	}
	return evictPaths
}

func (c *plainParquetCache) pinLocked(e *plainCacheEntry) {
	e.pins++
	c.pinnedOrg[e.key.orgSlug]++
}

func (c *plainParquetCache) unpin(e *plainCacheEntry) {
	if c == nil || e == nil {
		return
	}
	var removePaths []string
	var tryRemoveOrgDir string
	c.mu.Lock()
	if e.pins > 0 {
		e.pins--
	}
	if c.pinnedOrg[e.key.orgSlug] > 0 {
		c.pinnedOrg[e.key.orgSlug]--
		if c.pinnedOrg[e.key.orgSlug] == 0 {
			delete(c.pinnedOrg, e.key.orgSlug)
		}
	}
	if e.pins == 0 && e.deleted {
		delete(c.tracked, e.relPath)
		removePaths = append(removePaths, e.path)
		if c.cacheDir != "" && c.pinnedOrg[e.key.orgSlug] == 0 && c.inflightOrg[e.key.orgSlug] == 0 && !c.hasOrgEntriesLocked(e.key.orgSlug) {
			tryRemoveOrgDir = filepath.Join(c.cacheDir, e.key.orgSlug)
		}
	} else if e.pins == 0 {
		removePaths = append(removePaths, c.evictLRULocked(nil)...)
	}
	c.mu.Unlock()
	for _, p := range removePaths {
		_ = os.Remove(p)
	}
	if tryRemoveOrgDir != "" && rejectSymlinkComponents(c.cacheDir, tryRemoveOrgDir) == nil {
		_ = os.Remove(tryRemoveOrgDir)
	}
}

// usePeek invokes use with the cached plaintext path while pinning the entry if key is
// currently resident in the cache. Returns (false, nil) on cache miss.
func (c *plainParquetCache) usePeek(key plainCacheKey, use func(cachedPath string) error) (bool, error) {
	if c == nil || key.sha256 == "" || telemetry.ValidateOrgSlug(key.orgSlug) != nil {
		return false, nil
	}
	c.mu.Lock()
	e, ok := c.entries[key]
	if !ok {
		c.mu.Unlock()
		return false, nil
	}
	st, err := os.Lstat(e.path)
	if err == nil && st.Mode().IsRegular() && st.Size() == e.size {
		c.moveFrontLocked(e)
		c.pinLocked(e)
		p := e.path
		c.mu.Unlock()
		defer c.unpin(e)
		return true, use(p)
	}
	c.removeEntryLocked(e)
	if e.pins == 0 {
		delete(c.tracked, e.relPath)
	} else {
		e.deleted = true
	}
	c.mu.Unlock()
	return false, nil
}

// useOrFill looks up key in the cache (or fills it once via fill if missing), pins the entry
// while invoking use(cachedPath), and releases the pin when use returns.
// Returns (false, nil) without calling use when the partition exceeds maxBytes, cacheDir is
// unavailable, or an explicit eviction invalidated the entry while fill was in flight.
func (c *plainParquetCache) useOrFill(
	ctx context.Context,
	cacheDir string,
	key plainCacheKey,
	fill func(tmpPath string) error,
	use func(cachedPath string) error,
) (bool, error) {
	if c == nil || cacheDir == "" || key.sha256 == "" || telemetry.ValidateOrgSlug(key.orgSlug) != nil {
		return false, nil
	}
	orgCacheDir := filepath.Join(cacheDir, key.orgSlug)
	hashHex := key.hashHex()

	for {
		c.mu.Lock()
		if e, ok := c.entries[key]; ok {
			st, err := os.Lstat(e.path)
			if err == nil && st.Mode().IsRegular() && st.Size() == e.size {
				c.moveFrontLocked(e)
				c.pinLocked(e)
				p := e.path
				c.mu.Unlock()
				defer c.unpin(e)
				return true, use(p)
			}
			// Backing file disappeared or changed; drop stale cache metadata.
			c.removeEntryLocked(e)
			if e.pins == 0 {
				delete(c.tracked, e.relPath)
			} else {
				e.deleted = true
			}
		}
		if fl, ok := c.inflight[key]; ok {
			waitCh := fl.done
			c.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
		fl := &inflightCacheFill{done: make(chan struct{})}
		c.inflight[key] = fl
		c.inflightOrg[key.orgSlug]++
		c.nextSeq++
		seq := c.nextSeq
		if c.cacheDir == "" {
			c.cacheDir = cacheDir
		}
		c.mu.Unlock()

		finishInflight := func() {
			var tryRemoveDir bool
			c.mu.Lock()
			if c.inflight[key] == fl {
				delete(c.inflight, key)
			}
			if c.inflightOrg[key.orgSlug] > 0 {
				c.inflightOrg[key.orgSlug]--
				if c.inflightOrg[key.orgSlug] == 0 {
					delete(c.inflightOrg, key.orgSlug)
				}
			}
			if fl.evicted && c.inflightOrg[key.orgSlug] == 0 && c.pinnedOrg[key.orgSlug] == 0 && !c.hasOrgEntriesLocked(key.orgSlug) {
				tryRemoveDir = true
			}
			close(fl.done)
			c.mu.Unlock()
			if tryRemoveDir && rejectSymlinkComponents(cacheDir, orgCacheDir) == nil {
				_ = os.Remove(orgCacheDir)
			}
		}

		if err := rejectSymlinkComponents(cacheDir, orgCacheDir); err != nil {
			finishInflight()
			return false, err
		}
		if err := os.MkdirAll(orgCacheDir, 0o700); err != nil {
			finishInflight()
			return false, err
		}
		if err := rejectSymlinkComponents(cacheDir, orgCacheDir); err != nil {
			finishInflight()
			return false, err
		}

		tmp, err := os.CreateTemp(orgCacheDir, ".fill-*.tmp")
		if err != nil {
			finishInflight()
			return false, err
		}
		tmpPath := tmp.Name()
		_ = tmp.Close()
		if err := os.Chmod(tmpPath, 0o600); err != nil {
			_ = os.Remove(tmpPath)
			finishInflight()
			return false, err
		}

		if err := fill(tmpPath); err != nil {
			_ = os.Remove(tmpPath)
			finishInflight()
			return false, err
		}
		st, err := os.Lstat(tmpPath)
		if err != nil || !st.Mode().IsRegular() {
			_ = os.Remove(tmpPath)
			finishInflight()
			if err != nil {
				return false, err
			}
			return false, fmt.Errorf("cached partition is not a regular file")
		}
		plainSize := st.Size()
		if plainSize > c.maxBytes {
			// Oversized single partition does not fit in cache; clean up and let caller stage directly.
			_ = os.Remove(tmpPath)
			finishInflight()
			return false, nil
		}
		if err := os.Chmod(tmpPath, 0o600); err != nil {
			_ = os.Remove(tmpPath)
			finishInflight()
			return false, err
		}

		// Do not install if an org/part eviction arrived while fill() was running.
		c.mu.Lock()
		evictedBeforeRename := fl.evicted
		c.mu.Unlock()
		if evictedBeforeRename {
			_ = os.Remove(tmpPath)
			finishInflight()
			return false, nil
		}

		fileName := fmt.Sprintf("%s-%d.parquet", hashHex, seq)
		relPath := key.orgSlug + "/" + fileName
		finalPath := filepath.Join(orgCacheDir, fileName)
		if err := os.Rename(tmpPath, finalPath); err != nil {
			_ = os.Remove(tmpPath)
			finishInflight()
			return false, err
		}

		var evictPaths []string
		var tryRemoveDir bool
		c.mu.Lock()
		if fl.evicted {
			if c.inflight[key] == fl {
				delete(c.inflight, key)
			}
			if c.inflightOrg[key.orgSlug] > 0 {
				c.inflightOrg[key.orgSlug]--
				if c.inflightOrg[key.orgSlug] == 0 {
					delete(c.inflightOrg, key.orgSlug)
				}
			}
			if c.inflightOrg[key.orgSlug] == 0 && c.pinnedOrg[key.orgSlug] == 0 && !c.hasOrgEntriesLocked(key.orgSlug) {
				tryRemoveDir = true
			}
			close(fl.done)
			c.mu.Unlock()
			_ = os.Remove(finalPath)
			if tryRemoveDir && rejectSymlinkComponents(cacheDir, orgCacheDir) == nil {
				_ = os.Remove(orgCacheDir)
			}
			return false, nil
		}
		if prev, exists := c.entries[key]; exists {
			c.removeEntryLocked(prev)
			if prev.pins == 0 {
				delete(c.tracked, prev.relPath)
				evictPaths = append(evictPaths, prev.path)
			} else {
				prev.deleted = true
			}
		}
		entry := &plainCacheEntry{
			key:     key,
			relPath: relPath,
			path:    finalPath,
			size:    plainSize,
		}
		c.entries[key] = entry
		c.tracked[relPath] = true
		c.curBytes += plainSize
		c.pushFrontLocked(entry)
		c.pinLocked(entry)
		evictPaths = append(evictPaths, c.evictLRULocked(entry)...)
		if c.inflight[key] == fl {
			delete(c.inflight, key)
		}
		if c.inflightOrg[key.orgSlug] > 0 {
			c.inflightOrg[key.orgSlug]--
			if c.inflightOrg[key.orgSlug] == 0 {
				delete(c.inflightOrg, key.orgSlug)
			}
		}
		close(fl.done)
		c.mu.Unlock()

		for _, ep := range evictPaths {
			_ = os.Remove(ep)
		}
		defer c.unpin(entry)
		return true, use(finalPath)
	}
}

func (c *plainParquetCache) evictOrg(orgSlug string) {
	if c == nil || telemetry.ValidateOrgSlug(orgSlug) != nil {
		return
	}
	var removePaths []string
	var cacheDir string
	var canCleanDir bool
	c.mu.Lock()
	cacheDir = c.cacheDir
	for k, fl := range c.inflight {
		if k.orgSlug == orgSlug {
			fl.evicted = true
		}
	}
	for _, e := range c.entries {
		if e.key.orgSlug == orgSlug {
			c.removeEntryLocked(e)
			if e.pins == 0 {
				delete(c.tracked, e.relPath)
				removePaths = append(removePaths, e.path)
			} else {
				e.deleted = true
			}
		}
	}
	canCleanDir = c.pinnedOrg[orgSlug] == 0 && c.inflightOrg[orgSlug] == 0
	c.mu.Unlock()

	for _, p := range removePaths {
		_ = os.Remove(p)
	}
	if cacheDir != "" && canCleanDir {
		orgDir := filepath.Join(cacheDir, orgSlug)
		if rejectSymlinkComponents(cacheDir, orgDir) == nil {
			if entries, err := os.ReadDir(orgDir); err == nil {
				for _, de := range entries {
					rel := orgSlug + "/" + de.Name()
					c.mu.Lock()
					busy := c.tracked[rel] || c.pinnedOrg[orgSlug] > 0 || c.inflightOrg[orgSlug] > 0
					c.mu.Unlock()
					if !busy {
						_ = os.RemoveAll(filepath.Join(orgDir, de.Name()))
					}
				}
			}
			_ = os.Remove(orgDir)
		}
	}
}

func (c *plainParquetCache) evictPart(orgSlug, dataset, dayUTC, part string) {
	if c == nil || orgSlug == "" {
		return
	}
	var removePaths []string
	c.mu.Lock()
	for k, fl := range c.inflight {
		if k.orgSlug == orgSlug && k.dataset == dataset && k.dayUTC == dayUTC && k.part == part {
			fl.evicted = true
		}
	}
	for _, e := range c.entries {
		if e.key.orgSlug == orgSlug && e.key.dataset == dataset && e.key.dayUTC == dayUTC && e.key.part == part {
			c.removeEntryLocked(e)
			if e.pins == 0 {
				delete(c.tracked, e.relPath)
				removePaths = append(removePaths, e.path)
			} else {
				e.deleted = true
			}
		}
	}
	c.mu.Unlock()
	for _, p := range removePaths {
		_ = os.Remove(p)
	}
}

func (c *plainParquetCache) isTracked(relPath string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	ok := c.tracked[relPath]
	c.mu.Unlock()
	return ok
}

func (c *plainParquetCache) hasOrgActivity(orgSlug string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	busy := c.pinnedOrg[orgSlug] > 0 || c.inflightOrg[orgSlug] > 0 || c.hasOrgEntriesLocked(orgSlug)
	c.mu.Unlock()
	return busy
}

func (m *Manager) ensureCacheDir() (string, error) {
	if m.cfg.DataDir == "" {
		return "", nil
	}
	archiveRoot := filepath.Join(m.cfg.DataDir, "archive")
	cacheDir := filepath.Join(archiveRoot, ".cache")
	if err := rejectSymlinkComponents(archiveRoot, cacheDir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return "", err
	}
	return cacheDir, nil
}

// linkOrCopyFile hardlinks srcPath to dstPath when on the same filesystem, falling back to a
// private 0600 file copy on cross-device (EXDEV) or link errors.
func linkOrCopyFile(srcPath, dstPath string) error {
	if err := os.Link(srcPath, dstPath); err == nil {
		return nil
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dstPath)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(dstPath)
		return closeErr
	}
	return nil
}
