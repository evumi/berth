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
	key      plainCacheKey
	baseName string
	path     string
	size     int64
	prev     *plainCacheEntry
	next     *plainCacheEntry
}

type inflightCacheFill struct {
	done chan struct{}
}

// plainParquetCache is a bounded LRU disk cache of verified, decrypted Parquet partitions
// under <DataDir>/archive/.cache so repeated analytical queries over encrypted or remote S3
// partitions avoid re-downloading and re-decrypting on every query.
type plainParquetCache struct {
	mu         sync.Mutex
	maxBytes   int64
	maxEntries int
	curBytes   int64
	entries    map[plainCacheKey]*plainCacheEntry
	tracked    map[string]bool
	inflight   map[plainCacheKey]*inflightCacheFill
	head       *plainCacheEntry // MRU
	tail       *plainCacheEntry // LRU
}

func newPlainParquetCache(maxBytes int64, maxEntries int) *plainParquetCache {
	if maxBytes <= 0 {
		maxBytes = defaultPlainCacheMaxBytes
	}
	if maxEntries <= 0 {
		maxEntries = defaultPlainCacheMaxEntries
	}
	return &plainParquetCache{
		maxBytes:   maxBytes,
		maxEntries: maxEntries,
		entries:    make(map[plainCacheKey]*plainCacheEntry),
		tracked:    make(map[string]bool),
		inflight:   make(map[plainCacheKey]*inflightCacheFill),
	}
}

func (k plainCacheKey) fileName() string {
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
	return hex.EncodeToString(sum[:]) + ".parquet"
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
	delete(c.tracked, e.baseName)
	c.curBytes -= e.size
}

func (c *plainParquetCache) peek(key plainCacheKey) (string, bool) {
	if c == nil || key.sha256 == "" {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return "", false
	}
	st, err := os.Lstat(e.path)
	if err == nil && st.Mode().IsRegular() && st.Size() == e.size {
		c.moveFrontLocked(e)
		return e.path, true
	}
	c.removeEntryLocked(e)
	return "", false
}

func (c *plainParquetCache) getOrFill(ctx context.Context, cacheDir string, key plainCacheKey, fill func(tmpPath string) error) (string, bool, error) {
	if cacheDir == "" || key.sha256 == "" {
		return "", false, nil
	}
	baseName := key.fileName()
	finalPath := filepath.Join(cacheDir, baseName)

	for {
		c.mu.Lock()
		if e, ok := c.entries[key]; ok {
			st, err := os.Lstat(e.path)
			if err == nil && st.Mode().IsRegular() && st.Size() == e.size {
				c.moveFrontLocked(e)
				p := e.path
				c.mu.Unlock()
				return p, true, nil
			}
			// Backing file disappeared or changed; drop stale cache metadata.
			c.removeEntryLocked(e)
		}
		if fl, ok := c.inflight[key]; ok {
			waitCh := fl.done
			c.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return "", false, ctx.Err()
			}
		}
		fl := &inflightCacheFill{done: make(chan struct{})}
		c.inflight[key] = fl
		c.mu.Unlock()

		finishInflight := func() {
			c.mu.Lock()
			delete(c.inflight, key)
			close(fl.done)
			c.mu.Unlock()
		}

		tmp, err := os.CreateTemp(cacheDir, ".fill-*.tmp")
		if err != nil {
			finishInflight()
			return "", false, err
		}
		tmpPath := tmp.Name()
		_ = tmp.Close()
		if err := os.Chmod(tmpPath, 0o600); err != nil {
			_ = os.Remove(tmpPath)
			finishInflight()
			return "", false, err
		}

		if err := fill(tmpPath); err != nil {
			_ = os.Remove(tmpPath)
			finishInflight()
			return "", false, err
		}
		st, err := os.Lstat(tmpPath)
		if err != nil || !st.Mode().IsRegular() {
			_ = os.Remove(tmpPath)
			finishInflight()
			if err != nil {
				return "", false, err
			}
			return "", false, fmt.Errorf("cached partition is not a regular file")
		}
		plainSize := st.Size()
		if plainSize > c.maxBytes {
			// Oversized single partition does not fit in cache; clean up and let caller stage directly.
			_ = os.Remove(tmpPath)
			finishInflight()
			return "", false, nil
		}
		if err := os.Chmod(tmpPath, 0o600); err != nil {
			_ = os.Remove(tmpPath)
			finishInflight()
			return "", false, err
		}
		if err := os.Rename(tmpPath, finalPath); err != nil {
			_ = os.Remove(tmpPath)
			finishInflight()
			return "", false, err
		}

		var evictPaths []string
		c.mu.Lock()
		if prev, exists := c.entries[key]; exists {
			c.removeEntryLocked(prev)
		}
		entry := &plainCacheEntry{
			key:      key,
			baseName: baseName,
			path:     finalPath,
			size:     plainSize,
		}
		c.entries[key] = entry
		c.tracked[baseName] = true
		c.curBytes += plainSize
		c.pushFrontLocked(entry)
		for (c.curBytes > c.maxBytes || len(c.entries) > c.maxEntries) && c.tail != nil && c.tail != entry {
			victim := c.tail
			c.removeEntryLocked(victim)
			evictPaths = append(evictPaths, victim.path)
		}
		delete(c.inflight, key)
		close(fl.done)
		c.mu.Unlock()

		for _, ep := range evictPaths {
			_ = os.Remove(ep)
		}
		return finalPath, true, nil
	}
}

func (c *plainParquetCache) evictOrg(orgSlug string) {
	if c == nil || orgSlug == "" {
		return
	}
	var removePaths []string
	c.mu.Lock()
	for _, e := range c.entries {
		if e.key.orgSlug == orgSlug {
			c.removeEntryLocked(e)
			removePaths = append(removePaths, e.path)
		}
	}
	c.mu.Unlock()
	for _, p := range removePaths {
		_ = os.Remove(p)
	}
}

func (c *plainParquetCache) evictPart(orgSlug, dataset, dayUTC, part string) {
	if c == nil || orgSlug == "" {
		return
	}
	var removePaths []string
	c.mu.Lock()
	for _, e := range c.entries {
		if e.key.orgSlug == orgSlug && e.key.dataset == dataset && e.key.dayUTC == dayUTC && e.key.part == part {
			c.removeEntryLocked(e)
			removePaths = append(removePaths, e.path)
		}
	}
	c.mu.Unlock()
	for _, p := range removePaths {
		_ = os.Remove(p)
	}
}

func (c *plainParquetCache) isTracked(baseName string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	ok := c.tracked[baseName]
	c.mu.Unlock()
	return ok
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
