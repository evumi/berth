package otelstore

import (
	"container/list"
	"context"
	"database/sql"
	"errors"
	"sync"
	"unsafe"
)

// Decoding a map costs many times its size, and anyone holding a browser DSN can ask for one,
// so parsed maps are shared by the whole process and decodes are limited.
const (
	sourceMapCacheBytes   = 24 << 20
	maxSourceMapDecodes   = 2
	sourceMapStringHeader = int64(unsafe.Sizeof(""))
)

var (
	sourceMaps           = newSourceMapCache(sourceMapCacheBytes)
	sourceMapDecodeSlots = make(chan struct{}, maxSourceMapDecodes)
)

// sourceMapKey names one stored content: PutSourceMap never reuses a row's created_at_ms,
// so a replaced map gets a new key and a stale entry can never be read again.
type sourceMapKey struct {
	orgID     string
	rowID     string
	createdMS int64
}

type sourceMapEntry struct {
	key  sourceMapKey
	sm   *SourceMap
	size int64
}

type sourceMapFlight struct {
	done chan struct{}
	sm   *SourceMap
	err  error
}

type sourceMapCache struct {
	mu      sync.Mutex
	max     int64
	used    int64
	lru     *list.List // front = most recently used
	entries map[sourceMapKey]*list.Element
	flights map[sourceMapKey]*sourceMapFlight
}

func newSourceMapCache(maxBytes int64) *sourceMapCache {
	return &sourceMapCache{
		max:     maxBytes,
		lru:     list.New(),
		entries: map[sourceMapKey]*list.Element{},
		flights: map[sourceMapKey]*sourceMapFlight{},
	}
}

func (c *sourceMapCache) lookupLocked(k sourceMapKey) (*SourceMap, *sourceMapFlight) {
	if el, ok := c.entries[k]; ok {
		c.lru.MoveToFront(el)
		return el.Value.(*sourceMapEntry).sm, nil
	}
	return nil, c.flights[k]
}

// load returns the parsed map for k, decoding it at most once across concurrent callers.
// fetch reads the gzip blob and runs before the flight is registered: a flight must never
// wait on a database lock, because an OTLP ingest waits on flights while holding one.
func (c *sourceMapCache) load(k sourceMapKey, fetch func() ([]byte, error)) (*SourceMap, error) {
	c.mu.Lock()
	sm, fl := c.lookupLocked(k)
	c.mu.Unlock()
	var blob []byte
	if sm == nil && fl == nil {
		var err error
		if blob, err = fetch(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		if sm, fl = c.lookupLocked(k); sm == nil && fl == nil {
			own := &sourceMapFlight{done: make(chan struct{})}
			c.flights[k] = own
			c.mu.Unlock()
			c.decode(k, own, blob)
			return own.sm, own.err
		}
		c.mu.Unlock()
	}
	if sm != nil {
		return sm, nil
	}
	blob = nil
	<-fl.done
	return fl.sm, fl.err
}

func (c *sourceMapCache) decode(k sourceMapKey, fl *sourceMapFlight, blob []byte) {
	fl.err = errors.New("source map decode did not finish")
	defer func() {
		c.mu.Lock()
		delete(c.flights, k)
		if fl.err == nil {
			c.addLocked(k, fl.sm)
		}
		c.mu.Unlock()
		close(fl.done)
	}()
	fl.sm, fl.err = gunzipAndParseSourceMap(blob)
}

func (c *sourceMapCache) addLocked(k sourceMapKey, sm *SourceMap) {
	size := sm.memoryBytes()
	if size > c.max/2 {
		return
	}
	c.entries[k] = c.lru.PushFront(&sourceMapEntry{key: k, sm: sm, size: size})
	c.used += size
	for c.used > c.max {
		c.removeLocked(c.lru.Back())
	}
}

func (c *sourceMapCache) removeLocked(el *list.Element) {
	e := c.lru.Remove(el).(*sourceMapEntry)
	delete(c.entries, e.key)
	c.used -= e.size
}

// drop frees the memory held for a row that was replaced or deleted.
func (c *sourceMapCache) drop(orgID, rowID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, el := range c.entries {
		if k.orgID == orgID && k.rowID == rowID {
			c.removeLocked(el)
		}
	}
}

// memoryBytes estimates the heap held by a parsed map without SourcesContent.
func (s *SourceMap) memoryBytes() int64 {
	n := int64(unsafe.Sizeof(*s)) + int64(len(s.File)+len(s.SourceRoot))
	n += int64(cap(s.lines)) * int64(unsafe.Sizeof([]vlqSegment(nil)))
	for _, l := range s.lines {
		n += int64(cap(l)) * int64(unsafe.Sizeof(vlqSegment{}))
	}
	for _, list := range [][]string{s.Sources, s.Names} {
		n += int64(cap(list)) * sourceMapStringHeader
		for _, v := range list {
			n += int64(len(v))
		}
	}
	return n
}

// SourceMapMemo holds the maps one request has resolved, so frames naming one stored map by
// different paths share it even when it is too large for the process cache. Not for
// concurrent use.
type SourceMapMemo map[sourceMapKey]*SourceMap

type sourceMapMemoContextKey struct{}

// WithSourceMapMemo makes LookupSourceMap calls under the returned context share one memo.
func WithSourceMapMemo(ctx context.Context) context.Context {
	return context.WithValue(ctx, sourceMapMemoContextKey{}, SourceMapMemo{})
}

// loadSourceMap returns the map stored in the resolved row. q reads the blob only when
// neither the memo nor the process cache has it.
func loadSourceMap(ctx context.Context, q rowQuerier, k sourceMapKey, memo SourceMapMemo) (*SourceMap, error) {
	if sm, ok := memo[k]; ok {
		return sm, nil
	}
	sm, err := sourceMaps.load(k, func() ([]byte, error) {
		var blob []byte
		err := q.QueryRowContext(ctx,
			`SELECT map_gzip FROM error_sourcemaps WHERE org_id = ? AND id = ? AND created_at_ms = ?`,
			k.orgID, k.rowID, k.createdMS).Scan(&blob)
		return blob, err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // replaced or deleted since it was resolved
	}
	if err != nil {
		return nil, err
	}
	if memo != nil {
		memo[k] = sm
	}
	return sm, nil
}
