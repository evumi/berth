package ghrunner

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxCacheUploadBytes      = 512 << 20 // 512 MiB per cache artifact
	defaultMaxCacheTotalSize = 10 << 30  // 10 GiB total disk budget across all orgs
	cacheEntryTTL            = 7 * 24 * time.Hour
	uncommittedEntryTTL      = 1 * time.Hour
	defaultCacheSweepEvery   = 15 * time.Minute
	cacheIndexFilename       = "index.json"
	maxOpenReservations      = 32   // uncommitted entries per org
	maxEntriesPerOrg         = 1000 // committed; the byte budget does not bound small ones
	runnerTokenSlack         = 15 * time.Minute
	maxRunnerTokenTTL        = maxJobTimeoutMinutes*time.Minute + runnerTokenSlack
)

type cacheTokenClaims struct {
	OrgID    string `json:"o"`
	RepoID   int64  `json:"r"`
	ReadOnly bool   `json:"ro"`
	Exp      int64  `json:"e"`
	Lease    string `json:"l,omitempty"` // the runner it was made for (MintRunnerToken)
}

type cacheEntry struct {
	ID             int64     `json:"id"`
	OrgID          string    `json:"org_id"`
	RepoID         int64     `json:"repo_id"`
	Key            string    `json:"key"`
	Version        string    `json:"version"`
	Committed      bool      `json:"committed"`
	Path           string    `json:"path"`
	Size           int64     `json:"size"`
	CreatedAt      time.Time `json:"created_at"`
	LastAccessedAt time.Time `json:"last_accessed_at,omitempty"`

	declared int64                     // size announced at reserve
	charge   int64                     // bytes counted against the disk budget
	uploads  map[*uploadClaim]struct{} // PATCH requests in flight
	readers  int                       // GET /blobs requests opening the blob
	removed  atomic.Bool               // set once removed from c.entries
}

// uploadClaim is how far into the blob one in-flight upload may write.
type uploadClaim struct{ end int64 }

// openUsage is what one org holds in uncommitted entries.
type openUsage struct {
	bytes   int64
	entries int
}

// claimedSize is what an entry counts for: the larger of its declared size and
// the furthest byte written or about to be written. Overlapping and parallel
// chunks are therefore counted once.
func (e *cacheEntry) claimedSize() int64 {
	n := max(e.declared, e.Size)
	for u := range e.uploads {
		n = max(n, u.end)
	}
	return n
}

type cacheIndexFile struct {
	Version  int                  `json:"version"`
	Entries  []*cacheEntry        `json:"entries"`
	Demoted  map[string]time.Time `json:"demoted,omitempty"`
	Promoted map[string]time.Time `json:"promoted,omitempty"`
}

// CacheProxy serves a lightweight GitHub Actions Cache API compatible endpoint
// strictly partitioned by (org_id, repo_id) with HMAC-signed short-lived runner tokens.
// Fork / public PR tokens are marked ReadOnly so PRs can read base cache without poisoning it.
// Committed index metadata persists across panel restarts in <dir>/index.json, and a background
// sweeper enforces 7-day TTL and total disk budget (LRU eviction).
type CacheProxy struct {
	dir        string
	signKey    []byte
	now        func() time.Time
	sweepEvery time.Duration

	mu            sync.RWMutex
	saveMu        sync.Mutex
	baseURL       func() string
	maxTotalBytes int64
	seq           atomic.Int64
	entries       map[int64]*cacheEntry

	// Running account of the entries' charges, guarded by mu. open covers uncommitted ones.
	used      int64
	openBytes int64
	open      map[string]*openUsage

	// demoted are the runners whose tokens may no longer write, until those tokens expired.
	// promoted are the runners confirmed to be running a trusted job, enabling writes.
	demoted       map[string]time.Time
	promoted      map[string]time.Time
	pendingUnlink map[string]int // blob basenames deferred from os.Remove while active ops reference them
}

type blobDownloadClaims struct {
	ID     int64  `json:"id"`
	OrgID  string `json:"o"`
	RepoID int64  `json:"r"`
	Exp    int64  `json:"e"`
}

// NewCacheProxy creates a persistent local-disk backed Actions Cache Proxy rooted at dir.
func NewCacheProxy(dir string, signKey []byte, now func() time.Time) (*CacheProxy, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("ghrunner cache dir: %w", err)
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	k := append([]byte(nil), signKey...)
	cp := &CacheProxy{
		dir:           dir,
		signKey:       k,
		now:           now,
		sweepEvery:    defaultCacheSweepEvery,
		maxTotalBytes: defaultMaxCacheTotalSize,
		entries:       map[int64]*cacheEntry{},
		open:          map[string]*openUsage{},
		demoted:       map[string]time.Time{},
		promoted:      map[string]time.Time{},
		pendingUnlink: map[string]int{},
	}
	cp.loadIndex()
	cp.Sweep()
	return cp, nil
}

// SetBaseURL configures the trusted panel origin used to build archiveLocation download URLs.
func (c *CacheProxy) SetBaseURL(fn func() string) {
	c.mu.Lock()
	c.baseURL = fn
	c.mu.Unlock()
}

// SetMaxTotalBytes overrides the total disk cap (bytes) used by LRU eviction.
func (c *CacheProxy) SetMaxTotalBytes(limit int64) {
	if limit <= 0 {
		return
	}
	c.mu.Lock()
	c.maxTotalBytes = limit
	evicted := c.evictLocked(c.maxTotalBytes)
	c.mu.Unlock()
	if evicted > 0 {
		_ = c.saveIndex()
	}
}

// Start runs periodic TTL and disk-cap cleanup until ctx is cancelled.
func (c *CacheProxy) Start(ctx context.Context) {
	ticker := time.NewTicker(c.sweepEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.Sweep()
		}
	}
}

// Sweep removes expired committed entries, stale uncommitted uploads, orphan blob files,
// and LRU-evicts oldest committed entries when total disk usage exceeds maxTotalBytes.
func (c *CacheProxy) Sweep() (removed int) {
	now := c.now()
	c.mu.Lock()
	for lease, until := range c.demoted {
		if now.After(until) {
			delete(c.demoted, lease)
		}
	}
	for lease, until := range c.promoted {
		if now.After(until) {
			delete(c.promoted, lease)
		}
	}
	dirty := false
	for _, e := range c.entries {
		if !e.Committed {
			if len(e.uploads) == 0 && now.Sub(e.CreatedAt) >= uncommittedEntryTTL {
				c.removeLocked(e)
				removed++
			}
			continue
		}
		if now.Sub(e.CreatedAt) >= cacheEntryTTL {
			c.removeLocked(e)
			removed++
			dirty = true
		}
	}
	if n := c.trimLocked("") + c.evictLocked(c.maxTotalBytes); n > 0 {
		removed += n
		dirty = true
	}
	// Clean any orphaned cache-*.bin files not referenced by live entries or in-flight handles. The
	// lock stays held so a reservation made meanwhile cannot look orphaned.
	livePaths := make(map[string]struct{}, len(c.entries)+len(c.pendingUnlink))
	for _, e := range c.entries {
		livePaths[filepath.Base(e.Path)] = struct{}{}
	}
	for name := range c.pendingUnlink {
		livePaths[name] = struct{}{}
	}
	if dirEntries, err := os.ReadDir(c.dir); err == nil {
		for _, de := range dirEntries {
			name := de.Name()
			if !strings.HasPrefix(name, "cache-") || !strings.HasSuffix(name, ".bin") {
				continue
			}
			if _, ok := livePaths[name]; !ok {
				_ = os.Remove(filepath.Join(c.dir, name))
				removed++
			}
		}
	}
	c.mu.Unlock()

	if dirty {
		_ = c.saveIndex()
	}
	return removed
}

func (c *CacheProxy) loadIndex() {
	raw, err := os.ReadFile(filepath.Join(c.dir, cacheIndexFilename))
	if err != nil {
		return
	}
	var idx cacheIndexFile
	if err := json.Unmarshal(raw, &idx); err != nil {
		return
	}
	now := c.now()
	for lease, until := range idx.Demoted {
		if now.Before(until) {
			c.demoted[lease] = until
		}
	}
	for lease, until := range idx.Promoted {
		if now.Before(until) {
			if _, demoted := c.demoted[lease]; !demoted {
				c.promoted[lease] = until
			}
		}
	}
	var maxID int64
	for _, e := range idx.Entries {
		if e == nil || !e.Committed || e.ID <= 0 || e.OrgID == "" || e.RepoID <= 0 {
			continue
		}
		if e.ID > maxID {
			maxID = e.ID
		}
		if now.Sub(e.CreatedAt) >= cacheEntryTTL {
			continue
		}
		// Confine restored path inside c.dir to prevent path traversal on tampered index.
		blobPath := filepath.Join(c.dir, fmt.Sprintf("cache-%d.bin", e.ID))
		st, err := os.Stat(blobPath)
		if err != nil || st.IsDir() {
			continue
		}
		e.Path = blobPath
		e.Size = st.Size()
		if e.LastAccessedAt.IsZero() {
			e.LastAccessedAt = e.CreatedAt
		}
		c.entries[e.ID] = e
		c.chargeLocked(e, e.Size) // not shared yet: called only from NewCacheProxy
	}
	c.seq.Store(maxID)
}

func (c *CacheProxy) saveIndex() error {
	// Snapshot committed metadata under RLock, then perform disk I/O + fsync outside c.mu.
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	c.mu.RLock()
	committed := make([]*cacheEntry, 0, len(c.entries))
	for _, e := range c.entries {
		if e.Committed {
			committed = append(committed, &cacheEntry{
				ID:             e.ID,
				OrgID:          e.OrgID,
				RepoID:         e.RepoID,
				Key:            e.Key,
				Version:        e.Version,
				Committed:      e.Committed,
				Path:           e.Path,
				Size:           e.Size,
				CreatedAt:      e.CreatedAt,
				LastAccessedAt: e.LastAccessedAt,
			})
		}
	}
	demoted := maps.Clone(c.demoted)
	promoted := maps.Clone(c.promoted)
	c.mu.RUnlock()

	sort.Slice(committed, func(i, j int) bool { return committed[i].ID < committed[j].ID })
	raw, err := json.Marshal(cacheIndexFile{Version: 1, Entries: committed, Demoted: demoted, Promoted: promoted})
	if err != nil {
		return err
	}
	tmp := filepath.Join(c.dir, fmt.Sprintf(".%s.tmp-%d", cacheIndexFilename, time.Now().UnixNano()))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, filepath.Join(c.dir, cacheIndexFilename))
}

// chargeLocked sets what e counts for and keeps the running totals in step.
func (c *CacheProxy) chargeLocked(e *cacheEntry, n int64) {
	d := n - e.charge
	e.charge = n
	c.used += d
	if !e.Committed {
		c.openBytes += d
		c.openLocked(e.OrgID).bytes += d
	}
}

func (c *CacheProxy) openLocked(orgID string) *openUsage {
	u := c.open[orgID]
	if u == nil {
		u = &openUsage{}
		c.open[orgID] = u
	}
	return u
}

// closeLocked takes e out of the uncommitted totals.
func (c *CacheProxy) closeLocked(e *cacheEntry) {
	u := c.openLocked(e.OrgID)
	c.openBytes -= e.charge
	u.bytes -= e.charge
	u.entries--
	if u.entries <= 0 {
		delete(c.open, e.OrgID)
	}
}

func (c *CacheProxy) removeLocked(e *cacheEntry) {
	if !e.Committed {
		c.closeLocked(e)
	}
	c.used -= e.charge
	e.removed.Store(true)
	delete(c.entries, e.ID)
	if e.readers > 0 || len(e.uploads) > 0 {
		c.pendingUnlink[filepath.Base(e.Path)]++
		return
	}
	_ = os.Remove(e.Path)
}

func (c *CacheProxy) releasePendingUnlinkLocked(e *cacheEntry) string {
	if !e.removed.Load() || e.readers > 0 || len(e.uploads) > 0 {
		return ""
	}
	base := filepath.Base(e.Path)
	if n := c.pendingUnlink[base]; n > 1 {
		c.pendingUnlink[base] = n - 1
	} else {
		delete(c.pendingUnlink, base)
	}
	return e.Path
}

// reserveLocked reports whether orgID's uncommitted uploads may grow by n bytes,
// evicting committed entries to make room. Uncommitted uploads are held to a
// share of the budget so that they cannot push out everyone else's caches.
func (c *CacheProxy) reserveLocked(orgID string, n int64) bool {
	if n <= 0 {
		return true
	}
	// A share never drops below one maximum-size artifact (or the whole budget).
	floor := min(int64(maxCacheUploadBytes), c.maxTotalBytes)
	var orgBytes int64
	if u := c.open[orgID]; u != nil {
		orgBytes = u.bytes
	}
	if c.openBytes+n > max(c.maxTotalBytes/2, floor) || orgBytes+n > max(c.maxTotalBytes/4, floor) {
		return false
	}
	c.evictLocked(c.maxTotalBytes - n)
	return c.used+n <= c.maxTotalBytes
}

// claimLocked lets one upload write up to end, charging any growth first.
// It always registers u in e.uploads so commit and sweep know an upload is active.
func (c *CacheProxy) claimLocked(e *cacheEntry, u *uploadClaim, end int64) bool {
	if e.uploads == nil {
		e.uploads = map[*uploadClaim]struct{}{}
	}
	if end <= u.end {
		e.uploads[u] = struct{}{}
		return true
	}
	want := max(e.claimedSize(), end)
	if !c.reserveLocked(e.OrgID, want-e.charge) {
		return false
	}
	u.end = end
	e.uploads[u] = struct{}{}
	c.chargeLocked(e, want)
	return true
}

// finishUpload ends one claim. A failed upload's bytes past what others wrote or
// still claim are cut off the blob and returned to the budget.
func (c *CacheProxy) finishUpload(e *cacheEntry, u *uploadClaim, f *os.File, end int64, ok bool) {
	var unlinkPath string
	c.mu.Lock()
	delete(e.uploads, u)
	if c.entries[e.ID] != e {
		unlinkPath = c.releasePendingUnlinkLocked(e)
		c.mu.Unlock()
		if unlinkPath != "" {
			_ = os.Remove(unlinkPath)
		}
		return
	}
	if ok {
		e.Size = max(e.Size, end)
	} else if f != nil {
		keep := e.Size
		for o := range e.uploads {
			keep = max(keep, o.end)
		}
		if st, err := f.Stat(); err == nil && st.Size() > keep {
			_ = f.Truncate(keep)
		}
	}
	c.chargeLocked(e, e.claimedSize())
	c.mu.Unlock()
}

// evictLocked drops committed entries until at most target bytes are held.
func (c *CacheProxy) evictLocked(target int64) int {
	if c.used <= target {
		return 0
	}
	committed := make([]*cacheEntry, 0, len(c.entries))
	for _, e := range c.entries {
		if e.Committed {
			committed = append(committed, e)
		}
	}
	sortLeastRecentlyUsed(committed)
	evicted := 0
	for _, e := range committed {
		if c.used <= target {
			break
		}
		c.removeLocked(e)
		evicted++
	}
	return evicted
}

func sortLeastRecentlyUsed(entries []*cacheEntry) {
	used := func(e *cacheEntry) time.Time {
		if e.LastAccessedAt.IsZero() {
			return e.CreatedAt
		}
		return e.LastAccessedAt
	}
	sort.Slice(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if ai, bi := used(a), used(b); !ai.Equal(bi) {
			return ai.Before(bi)
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return a.ID < b.ID
	})
}

// trimLocked drops the least recently used committed entries an org holds beyond
// maxEntriesPerOrg. An empty orgID trims every org.
func (c *CacheProxy) trimLocked(orgID string) int {
	byOrg := map[string][]*cacheEntry{}
	for _, e := range c.entries {
		if e.Committed && (orgID == "" || e.OrgID == orgID) {
			byOrg[e.OrgID] = append(byOrg[e.OrgID], e)
		}
	}
	trimmed := 0
	for _, list := range byOrg {
		if len(list) <= maxEntriesPerOrg {
			continue
		}
		sortLeastRecentlyUsed(list)
		for _, e := range list[:len(list)-maxEntriesPerOrg] {
			c.removeLocked(e)
			trimmed++
		}
	}
	return trimmed
}

// MintToken issues an HMAC-SHA256 bearer token scoped to one (orgID, repoID).
func (c *CacheProxy) MintToken(orgID string, repoID int64, readOnly bool, expiresAt time.Time) string {
	return c.MintRunnerToken(orgID, repoID, "", readOnly, expiresAt)
}

// MintRunnerToken is MintToken for one runner, named by its lease, so that Demote reaches it.
func (c *CacheProxy) MintRunnerToken(orgID string, repoID int64, leaseID string, readOnly bool, expiresAt time.Time) string {
	raw, _ := json.Marshal(cacheTokenClaims{
		OrgID:    orgID,
		RepoID:   repoID,
		ReadOnly: readOnly,
		Exp:      expiresAt.UTC().Unix(),
		Lease:    leaseID,
	})
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, c.signKey)
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig
}

// Promote enables cache writes for a runner lease once GitHub confirms a trusted job is running on it.
// A lease that was already demoted stays read-only permanently.
func (c *CacheProxy) Promote(leaseID string) {
	if leaseID == "" {
		return
	}
	c.mu.Lock()
	if _, isDemoted := c.demoted[leaseID]; isDemoted {
		c.mu.Unlock()
		return
	}
	_, known := c.promoted[leaseID]
	if !known {
		c.promoted[leaseID] = c.now().Add(maxRunnerTokenTTL)
	}
	c.mu.Unlock()
	if !known {
		_ = c.saveIndex()
	}
}

// Demote makes the tokens of a runner read-only: GitHub gave the runner to a job that may not
// write to the cache. Kept for as long as a runner's token can live.
func (c *CacheProxy) Demote(leaseID string) {
	if leaseID == "" {
		return
	}
	c.mu.Lock()
	_, wasPromoted := c.promoted[leaseID]
	delete(c.promoted, leaseID)
	_, known := c.demoted[leaseID]
	if !known {
		c.demoted[leaseID] = c.now().Add(maxRunnerTokenTTL)
	}
	c.mu.Unlock()
	if !known || wasPromoted {
		_ = c.saveIndex() // the runner can outlive this process
	}
}

func (c *CacheProxy) verifyToken(authHeader string) (*cacheTokenClaims, bool) {
	tok, ok := strings.CutPrefix(strings.TrimSpace(authHeader), "Bearer ")
	if !ok {
		return nil, false
	}
	payload, sig, ok := strings.Cut(tok, ".")
	if !ok || payload == "" || sig == "" {
		return nil, false
	}
	mac := hmac.New(sha256.New, c.signKey)
	mac.Write([]byte(payload))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(sig), []byte(want)) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, false
	}
	var claims cacheTokenClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, false
	}
	if claims.OrgID == "" || claims.RepoID <= 0 || c.now().Unix() > claims.Exp {
		return nil, false
	}
	if claims.Lease != "" {
		c.mu.RLock()
		_, isDemoted := c.demoted[claims.Lease]
		_, isPromoted := c.promoted[claims.Lease]
		c.mu.RUnlock()
		if isDemoted {
			claims.ReadOnly = true
		} else if isPromoted {
			claims.ReadOnly = false
		}
	}
	return &claims, true
}

func (c *CacheProxy) mintBlobSig(id int64, orgID string, repoID int64, expiresAt time.Time) string {
	raw, _ := json.Marshal(blobDownloadClaims{
		ID:     id,
		OrgID:  orgID,
		RepoID: repoID,
		Exp:    expiresAt.UTC().Unix(),
	})
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, c.signKey)
	mac.Write([]byte("blob:" + payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig
}

func (c *CacheProxy) verifyBlobSig(tok string) (*blobDownloadClaims, bool) {
	payload, sig, ok := strings.Cut(strings.TrimSpace(tok), ".")
	if !ok || payload == "" || sig == "" {
		return nil, false
	}
	mac := hmac.New(sha256.New, c.signKey)
	mac.Write([]byte("blob:" + payload))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(sig), []byte(want)) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, false
	}
	var claims blobDownloadClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, false
	}
	if claims.ID <= 0 || claims.OrgID == "" || claims.RepoID <= 0 || c.now().Unix() > claims.Exp {
		return nil, false
	}
	return &claims, true
}

// ServeHTTP handles requests mounted under /api/v1/internal/runner/cache/ (with prefix stripped).
func (c *CacheProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/")
	// @actions/cache fetches archiveLocation directly without an Authorization header;
	// accept either a valid signed ?sig= query token or a scoped Bearer token on /blobs/{id}.
	if r.Method == http.MethodGet && strings.HasPrefix(p, "blobs/") {
		idStr := strings.TrimPrefix(p, "blobs/")
		if sig := r.URL.Query().Get("sig"); sig != "" {
			bc, ok := c.verifyBlobSig(sig)
			if !ok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			c.handleDownload(w, r, &cacheTokenClaims{OrgID: bc.OrgID, RepoID: bc.RepoID, ReadOnly: true}, idStr, bc.ID)
			return
		}
		claims, ok := c.verifyToken(r.Header.Get("Authorization"))
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		c.handleDownload(w, r, claims, idStr, 0)
		return
	}

	claims, ok := c.verifyToken(r.Header.Get("Authorization"))
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == http.MethodGet && p == "_apis/artifactcache/cache":
		c.handleLookup(w, r, claims)
	case r.Method == http.MethodPost && p == "_apis/artifactcache/caches":
		c.handleReserve(w, r, claims)
	case r.Method == http.MethodPatch && strings.HasPrefix(p, "_apis/artifactcache/caches/"):
		c.handleUpload(w, r, claims, strings.TrimPrefix(p, "_apis/artifactcache/caches/"))
	case r.Method == http.MethodPost && strings.HasPrefix(p, "_apis/artifactcache/caches/"):
		c.handleCommit(w, r, claims, strings.TrimPrefix(p, "_apis/artifactcache/caches/"))
	default:
		http.NotFound(w, r)
	}
}

func (c *CacheProxy) handleLookup(w http.ResponseWriter, r *http.Request, claims *cacheTokenClaims) {
	keysParam := r.URL.Query().Get("keys")
	version := r.URL.Query().Get("version")
	if keysParam == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	keys := strings.Split(keysParam, ",")
	now := c.now()

	c.mu.RLock()
	var match *cacheEntry
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		for _, e := range c.entries {
			if !e.Committed || e.OrgID != claims.OrgID || e.RepoID != claims.RepoID {
				continue
			}
			if now.Sub(e.CreatedAt) >= cacheEntryTTL {
				continue
			}
			if version != "" && e.Version != version {
				continue
			}
			if e.Key == k || strings.HasPrefix(e.Key, k) {
				if match == nil || e.CreatedAt.After(match.CreatedAt) {
					match = e
				}
			}
		}
		if match != nil {
			break
		}
	}
	c.mu.RUnlock()

	if match == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	base := ""
	c.mu.RLock()
	fn := c.baseURL
	c.mu.RUnlock()
	if fn != nil {
		base = strings.TrimRight(fn(), "/")
	}
	if base == "" {
		scheme := "https"
		if r.TLS == nil && (strings.HasPrefix(r.Host, "127.0.0.1") || strings.HasPrefix(r.Host, "localhost")) {
			scheme = "http"
		}
		base = scheme + "://" + r.Host
	}
	sig := c.mintBlobSig(match.ID, claims.OrgID, claims.RepoID, now.Add(15*time.Minute))
	loc := fmt.Sprintf("%s/api/v1/internal/runner/cache/blobs/%d?sig=%s", base, match.ID, sig)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"cacheKey":        match.Key,
		"scope":           claims.OrgID,
		"archiveLocation": loc,
	})
}

func (c *CacheProxy) handleReserve(w http.ResponseWriter, r *http.Request, claims *cacheTokenClaims) {
	if claims.ReadOnly {
		http.Error(w, "cache writes disabled for read-only runner token", http.StatusForbidden)
		return
	}
	var req struct {
		Key       string `json:"key"`
		Version   string `json:"version"`
		CacheSize int64  `json:"cacheSize"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil || req.Key == "" {
		http.Error(w, "invalid reserve payload", http.StatusBadRequest)
		return
	}
	if req.CacheSize < 0 || req.CacheSize > maxCacheUploadBytes {
		http.Error(w, "cache artifact exceeds size limit", http.StatusRequestEntityTooLarge)
		return
	}
	now := c.now()
	c.mu.Lock()
	for _, e := range c.entries {
		if e.OrgID == claims.OrgID && e.RepoID == claims.RepoID && e.Key == req.Key && e.Version == req.Version {
			if e.Committed && now.Sub(e.CreatedAt) < cacheEntryTTL {
				c.mu.Unlock()
				http.Error(w, "cache entry already exists", http.StatusConflict)
				return
			}
			if !e.Committed && now.Sub(e.CreatedAt) < uncommittedEntryTTL {
				c.mu.Unlock()
				http.Error(w, "cache reservation already in progress", http.StatusConflict)
				return
			}
		}
	}
	if u := c.open[claims.OrgID]; u != nil && u.entries >= maxOpenReservations {
		c.mu.Unlock()
		http.Error(w, "too many open cache reservations", http.StatusTooManyRequests)
		return
	}
	if !c.reserveLocked(claims.OrgID, req.CacheSize) {
		c.mu.Unlock()
		http.Error(w, "cache disk budget exceeded by in-flight uploads", http.StatusInsufficientStorage)
		return
	}
	id := c.seq.Add(1)
	blobPath := filepath.Join(c.dir, fmt.Sprintf("cache-%d.bin", id))
	f, err := os.OpenFile(blobPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		c.mu.Unlock()
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}
	_ = f.Close()

	e := &cacheEntry{
		ID:             id,
		OrgID:          claims.OrgID,
		RepoID:         claims.RepoID,
		Key:            req.Key,
		Version:        req.Version,
		Path:           blobPath,
		CreatedAt:      now,
		LastAccessedAt: now,
		declared:       req.CacheSize,
	}
	c.entries[id] = e
	c.openLocked(e.OrgID).entries++
	c.chargeLocked(e, e.declared)
	c.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"cacheId": id})
}

func parseContentRange(hdr string) (start, end int64, hasRange bool, err error) {
	hdr = strings.TrimSpace(hdr)
	if hdr == "" {
		return 0, 0, false, nil
	}
	rest, ok := strings.CutPrefix(hdr, "bytes ")
	if !ok {
		return 0, 0, true, fmt.Errorf("invalid Content-Range")
	}
	span, _, ok := strings.Cut(rest, "/")
	if !ok {
		return 0, 0, true, fmt.Errorf("invalid Content-Range")
	}
	sStr, eStr, ok := strings.Cut(span, "-")
	if !ok {
		return 0, 0, true, fmt.Errorf("invalid Content-Range")
	}
	start, err = strconv.ParseInt(strings.TrimSpace(sStr), 10, 64)
	if err != nil || start < 0 {
		return 0, 0, true, fmt.Errorf("invalid range start")
	}
	end, err = strconv.ParseInt(strings.TrimSpace(eStr), 10, 64)
	if err != nil || end < start {
		return 0, 0, true, fmt.Errorf("invalid range end")
	}
	return start, end, true, nil
}

const uploadClaimStep = 1 << 20 // opportunistic growth chunk for unknown-length uploads

func (c *CacheProxy) growUploadClaim(id int64, e *cacheEntry, up *uploadClaim, need, maxEnd int64) (errStatus int, errMsg string, claimed int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[id] != e || e.Committed {
		return http.StatusNotFound, "", 0
	}
	// Grow opportunistically without evicting committed entries so unknown-length streams
	// do not re-acquire c.mu on every 64 KiB read.
	want := min(maxEnd, max(need, up.end+uploadClaimStep))
	if want > need {
		delta := max(e.claimedSize(), want) - e.charge
		floor := min(int64(maxCacheUploadBytes), c.maxTotalBytes)
		var orgBytes int64
		if u := c.open[e.OrgID]; u != nil {
			orgBytes = u.bytes
		}
		if delta <= 0 || (c.used+delta <= c.maxTotalBytes && c.openBytes+delta <= max(c.maxTotalBytes/2, floor) && orgBytes+delta <= max(c.maxTotalBytes/4, floor)) {
			if c.claimLocked(e, up, want) {
				return 0, "", up.end
			}
		}
	}
	if !c.claimLocked(e, up, need) {
		// The client gives up on 507, so free the whole reservation now.
		c.removeLocked(e)
		return http.StatusInsufficientStorage, "cache disk budget exceeded", 0
	}
	return 0, "", up.end
}

func (c *CacheProxy) handleUpload(w http.ResponseWriter, r *http.Request, claims *cacheTokenClaims, idStr string) {
	if claims.ReadOnly {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	start, end, hasRange, rerr := parseContentRange(r.Header.Get("Content-Range"))
	if rerr != nil {
		http.Error(w, rerr.Error(), http.StatusBadRequest)
		return
	}
	if hasRange && end >= maxCacheUploadBytes {
		http.Error(w, "cache artifact exceeds size limit", http.StatusRequestEntityTooLarge)
		return
	}

	// Register this upload handle and pre-claim its announced range in a single lock acquisition.
	// HTTP responses are always written after releasing c.mu.
	up := &uploadClaim{}
	var e *cacheEntry
	var blobPath string
	var offset, maxChunk, claimed int64
	var initStatus int
	var initMsg string

	c.mu.Lock()
	cur, ok := c.entries[id]
	if !ok || cur.OrgID != claims.OrgID || cur.RepoID != claims.RepoID || cur.Committed {
		initStatus = http.StatusNotFound
	} else {
		offset = cur.Size
		maxChunk = maxCacheUploadBytes - cur.Size
		if hasRange {
			offset = start
			maxChunk = end - start + 1
		}
		if maxChunk <= 0 {
			initStatus = http.StatusRequestEntityTooLarge
			initMsg = "cache artifact exceeds size limit"
		} else {
			// Charge what the request announces up front; a body of unknown length is charged as it arrives.
			claimEnd := offset
			if hasRange {
				claimEnd = end + 1
			} else if r.ContentLength > 0 {
				claimEnd = offset + min(r.ContentLength, maxChunk)
			}
			if !c.claimLocked(cur, up, claimEnd) {
				c.removeLocked(cur)
				initStatus = http.StatusInsufficientStorage
				initMsg = "cache disk budget exceeded"
			} else {
				e = cur
				blobPath = cur.Path
				claimed = up.end
			}
		}
	}
	c.mu.Unlock()

	if initStatus != 0 {
		if initStatus == http.StatusNotFound {
			http.NotFound(w, r)
		} else {
			http.Error(w, initMsg, initStatus)
		}
		return
	}

	var f *os.File
	var written int64
	done := false
	defer func() {
		to := int64(0)
		if written > 0 {
			to = offset + written
		}
		c.finishUpload(e, up, f, to, done)
		if f != nil {
			_ = f.Close()
		}
	}()

	f, err = os.OpenFile(blobPath, os.O_WRONLY, 0o600)
	if err != nil {
		http.Error(w, "storage error", http.StatusInternalServerError)
		return
	}

	// Stream with WriteAt (+1 probe byte to detect overflow above maxChunk cleanly).
	// Known-length and Content-Range uploads are already claimed up front and need no per-chunk lock.
	buf := make([]byte, 64<<10)
	lr := io.LimitReader(r.Body, maxChunk+1)
	for {
		n, rErr := lr.Read(buf)
		if n > 0 {
			if written+int64(n) > maxChunk {
				http.Error(w, "cache artifact exceeds size limit", http.StatusRequestEntityTooLarge)
				return
			}
			if e.removed.Load() {
				http.NotFound(w, r)
				return
			}
			need := offset + written + int64(n)
			if need > claimed {
				st, msg, nextClaimed := c.growUploadClaim(id, e, up, need, offset+maxChunk)
				if st != 0 {
					if st == http.StatusNotFound {
						http.NotFound(w, r)
					} else {
						http.Error(w, msg, st)
					}
					return
				}
				claimed = nextClaimed
			}
			if _, wErr := f.WriteAt(buf[:n], offset+written); wErr != nil {
				http.Error(w, "write error", http.StatusInternalServerError)
				return
			}
			written += int64(n)
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
	}
	done = true
	w.WriteHeader(http.StatusNoContent)
}

func (c *CacheProxy) handleCommit(w http.ResponseWriter, r *http.Request, claims *cacheTokenClaims, idStr string) {
	if claims.ReadOnly {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	now := c.now()
	c.mu.Lock()
	e, ok := c.entries[id]
	if ok && e.OrgID == claims.OrgID && e.RepoID == claims.RepoID {
		if len(e.uploads) > 0 {
			c.mu.Unlock()
			http.Error(w, "upload still in progress", http.StatusConflict)
			return
		}
		if !e.Committed {
			// Only what was written stays charged.
			c.chargeLocked(e, e.Size)
			c.closeLocked(e)
			e.Committed = true
		}
		e.LastAccessedAt = now
		c.trimLocked(e.OrgID)
		c.evictLocked(c.maxTotalBytes)
	} else {
		ok = false
	}
	c.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	_ = c.saveIndex()
	w.WriteHeader(http.StatusNoContent)
}

func (c *CacheProxy) releaseReader(e *cacheEntry) {
	c.mu.Lock()
	e.readers--
	unlinkPath := c.releasePendingUnlinkLocked(e)
	c.mu.Unlock()
	if unlinkPath != "" {
		_ = os.Remove(unlinkPath)
	}
}

func (c *CacheProxy) handleDownload(w http.ResponseWriter, r *http.Request, claims *cacheTokenClaims, idStr string, expectedID int64) {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	if expectedID > 0 && id != expectedID {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	now := c.now()
	c.mu.Lock()
	e, ok := c.entries[id]
	var blobPath string
	if ok && e.Committed && e.OrgID == claims.OrgID && e.RepoID == claims.RepoID && now.Sub(e.CreatedAt) < cacheEntryTTL {
		e.LastAccessedAt = now
		e.readers++
		blobPath = e.Path
	} else {
		ok = false
	}
	c.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	// Hold the reader reference only across os.Open so eviction cannot unlink the path before open,
	// then stream the open fd completely outside c.mu.
	f, err := os.Open(blobPath)
	c.releaseReader(e)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = io.Copy(w, f)
}
