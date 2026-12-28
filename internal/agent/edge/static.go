package edge

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/errorpage"
	"github.com/evumi/berth/internal/staticbundle"
)

const (
	// maxOpenStaticBundles caps open .site file descriptors on an ingress node.
	maxOpenStaticBundles = 256
	// maxHotStaticFileBytes caps individual files eligible for the in-memory hot tier.
	maxHotStaticFileBytes = 512 << 10 // 512 KiB
	// maxHotStaticCacheBytes caps total in-memory hot static file bytes across all sites.
	maxHotStaticCacheBytes = 128 << 20 // 128 MiB across hot shards
	// hotStaticShards splits hot static file cache locks to eliminate cross-core contention.
	hotStaticShards = 16
	// staticRecoveryCooldown prevents hot loops of background fetches when recovery fails.
	staticRecoveryCooldown = 10 * time.Second
)

var (
	validBundleIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	validSHA256Re   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type staticHost struct {
	waiting          bool
	serviceName      string
	artifactKind     string
	proxies          []artifactProxy
	autoViewer       bool
	directoryListing bool
	bundleID         string
	sha256           string
	spaFallback      bool
	cleanURLs        bool
	notFoundPage     string
	rules            *staticbundle.CompiledRules // optional override/precompiled rules from EdgeHost.static
}

func newStaticHost(cfg *agentpb.EdgeStatic) (*staticHost, error) {
	if cfg == nil {
		return nil, errors.New("nil static config")
	}
	if cfg.GetWaiting() {
		return &staticHost{waiting: true, serviceName: cfg.GetServiceName()}, nil
	}
	bid := strings.TrimSpace(cfg.GetBundleId())
	if !validBundleIDRe.MatchString(bid) {
		return nil, fmt.Errorf("invalid static bundle id %q", bid)
	}
	sum := strings.ToLower(strings.TrimSpace(cfg.GetSha256()))
	if !validSHA256Re.MatchString(sum) {
		return nil, fmt.Errorf("invalid static bundle sha256 %q", cfg.GetSha256())
	}
	nf := strings.TrimSpace(cfg.GetNotFoundPage())
	if nf == "" {
		nf = "/404.html"
	}
	if !strings.HasPrefix(nf, "/") {
		nf = "/" + nf
	}
	var rules *staticbundle.CompiledRules
	if len(cfg.GetRulesJson()) > 0 {
		var r staticbundle.CompiledRules
		if err := json.Unmarshal(cfg.GetRulesJson(), &r); err != nil {
			return nil, fmt.Errorf("invalid static rules json: %w", err)
		}
		rules = &r
	}
	return &staticHost{
		serviceName:      cfg.GetServiceName(),
		artifactKind:     cfg.GetArtifactKind(),
		autoViewer:       cfg.GetAutoViewer(),
		directoryListing: cfg.GetDirectoryListing(),
		bundleID:         bid,
		sha256:           sum,
		spaFallback:      cfg.GetSpaFallback(),
		cleanURLs:        cfg.GetCleanUrls(),
		notFoundPage:     nf,
		rules:            rules,
	}, nil
}

// staticHandle wraps an open *staticbundle.Bundle with reference counting so LRU eviction or
// PruneStaticBundles never closes a file descriptor while a response is still streaming.
// refs == -1 is the closed sentinel transitioned atomically once evicted and unreferenced.
type staticHandle struct {
	bundleID string
	sha256   string
	bundle   *staticbundle.Bundle
	refs     atomic.Int64
	evicted  atomic.Bool
	closed   atomic.Bool
}

func (h *staticHandle) acquire() bool {
	for {
		if h.evicted.Load() {
			return false
		}
		cur := h.refs.Load()
		if cur < 0 {
			return false
		}
		if h.refs.CompareAndSwap(cur, cur+1) {
			if h.evicted.Load() {
				h.release()
				return false
			}
			return true
		}
	}
}

func (h *staticHandle) release() {
	if h.refs.Add(-1) == 0 && h.evicted.Load() {
		if h.refs.CompareAndSwap(0, -1) {
			h.closeOnce()
		}
	}
}

func (h *staticHandle) markEvicted() {
	h.evicted.Store(true)
	if h.refs.CompareAndSwap(0, -1) {
		h.closeOnce()
	}
}

func (h *staticHandle) closeOnce() {
	if h.closed.CompareAndSwap(false, true) {
		_ = h.bundle.Close()
	}
}

type hotFileEntry struct {
	key     string
	data    []byte
	outcome string // optional analytics outcome cached alongside injected HTML
	elem    *list.Element
}

type hotStaticShard struct {
	mu    sync.RWMutex
	lru   *list.List
	items map[string]*hotFileEntry
	bytes int64
	limit int64
}

type staticOpenFlight struct {
	done chan struct{}
	err  error
}

type staticBundlePool struct {
	sitesDir string
	fetchFn  func(ctx context.Context, bundleID, expectedSHA256, destPath string) error
	log      *slog.Logger
	now      func() time.Time
	cooldown time.Duration

	mu      sync.RWMutex
	lru     *list.List // front = most recently used; values are *poolEntry
	entries map[string]*poolEntry

	openMu   sync.Mutex
	openWait map[string]*staticOpenFlight

	hotShards [hotStaticShards]hotStaticShard

	recoverMu       sync.Mutex
	recovering      map[string]bool
	recoverCooldown map[string]time.Time
}

type poolEntry struct {
	bundleID string
	handle   *staticHandle
	elem     *list.Element
}

func newStaticBundlePool(sitesDir string, fetchFn func(ctx context.Context, bundleID, expectedSHA256, destPath string) error, log *slog.Logger) *staticBundlePool {
	p := &staticBundlePool{
		sitesDir:        sitesDir,
		fetchFn:         fetchFn,
		log:             log,
		now:             time.Now,
		cooldown:        staticRecoveryCooldown,
		lru:             list.New(),
		entries:         map[string]*poolEntry{},
		openWait:        map[string]*staticOpenFlight{},
		recovering:      map[string]bool{},
		recoverCooldown: map[string]time.Time{},
	}
	perShard := int64(maxHotStaticCacheBytes) / hotStaticShards
	for i := range p.hotShards {
		p.hotShards[i] = hotStaticShard{
			lru:   list.New(),
			items: map[string]*hotFileEntry{},
			limit: perShard,
		}
	}
	return p
}

var hotShardSeed = maphash.MakeSeed()

func hotShardIndex(key string) int {
	return int(maphash.String(hotShardSeed, key) & (hotStaticShards - 1))
}

func (p *staticBundlePool) bundlePath(bundleID string) string {
	return filepath.Join(p.sitesDir, bundleID+".site")
}

func verifyLocalFileSHA256(path, expected string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != expected {
		return fmt.Errorf("sha256 mismatch: got %s want %s", got, expected)
	}
	return nil
}

// acquire returns an open handle for bundleID (lazy open on demand), verifying the on-disk file's
// SHA-256 on initial open. Uses an RLock fast path for hot hits and per-bundle singleflight
// coalescing on cold opens so concurrent traffic never thundering-herds SHA-256 disk reads.
func (p *staticBundlePool) acquire(bundleID, expectedSHA256 string) (*staticHandle, error) {
	if p == nil || p.sitesDir == "" {
		return nil, os.ErrNotExist
	}
	if h := p.tryAcquireFast(bundleID, expectedSHA256); h != nil {
		return h, nil
	}

	// Coalesce concurrent cold opens of the same (bundleID, sha256) so only one goroutine
	// hashes and opens the .site packfile while peers wait and reuse the pooled handle.
	flightKey := bundleID + "|" + expectedSHA256
	for {
		p.openMu.Lock()
		if h := p.tryAcquireFast(bundleID, expectedSHA256); h != nil {
			p.openMu.Unlock()
			return h, nil
		}
		if fl, ok := p.openWait[flightKey]; ok {
			p.openMu.Unlock()
			<-fl.done
			if fl.err != nil {
				return nil, fl.err
			}
			if h := p.tryAcquireFast(bundleID, expectedSHA256); h != nil {
				return h, nil
			}
			continue
		}
		fl := &staticOpenFlight{done: make(chan struct{})}
		p.openWait[flightKey] = fl
		p.openMu.Unlock()

		h, err := p.openAndPool(bundleID, expectedSHA256)
		fl.err = err
		p.openMu.Lock()
		delete(p.openWait, flightKey)
		close(fl.done)
		p.openMu.Unlock()
		return h, err
	}
}

func (p *staticBundlePool) tryAcquireFast(bundleID, expectedSHA256 string) *staticHandle {
	p.mu.RLock()
	pe, ok := p.entries[bundleID]
	var h *staticHandle
	if ok && pe.handle.sha256 == expectedSHA256 && pe.handle.acquire() {
		h = pe.handle
	}
	p.mu.RUnlock()
	if h != nil {
		// Non-blocking LRU touch keeps eviction accurate under normal load without serializing
		// concurrent readers under 10k+ QPS spikes.
		if p.mu.TryLock() {
			if cur, exists := p.entries[bundleID]; exists && cur.handle == h {
				p.lru.MoveToFront(cur.elem)
			}
			p.mu.Unlock()
		}
		return h
	}
	return nil
}

func (p *staticBundlePool) openAndPool(bundleID, expectedSHA256 string) (*staticHandle, error) {
	// Detach stale digest / evicted entry if present.
	p.mu.Lock()
	if pe, ok := p.entries[bundleID]; ok {
		if pe.handle.sha256 == expectedSHA256 && pe.handle.acquire() {
			p.lru.MoveToFront(pe.elem)
			p.mu.Unlock()
			return pe.handle, nil
		}
		p.lru.Remove(pe.elem)
		delete(p.entries, bundleID)
		pe.handle.markEvicted()
	}
	p.mu.Unlock()

	full := p.bundlePath(bundleID)
	if err := verifyLocalFileSHA256(full, expectedSHA256); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			p.log.Warn("edge: local static bundle integrity check failed; removing corrupted file", "bundle", bundleID, "err", err)
			_ = os.Remove(full)
		}
		p.triggerRecovery(bundleID, expectedSHA256, full)
		return nil, err
	}
	b, err := staticbundle.Open(full)
	if err != nil {
		p.triggerRecovery(bundleID, expectedSHA256, full)
		return nil, err
	}

	h := &staticHandle{bundleID: bundleID, sha256: expectedSHA256, bundle: b}
	h.refs.Store(1) // caller's ref

	p.mu.Lock()
	if existing, ok := p.entries[bundleID]; ok {
		if existing.handle.sha256 == expectedSHA256 && existing.handle.acquire() {
			p.lru.MoveToFront(existing.elem)
			p.mu.Unlock()
			_ = b.Close()
			return existing.handle, nil
		}
		p.lru.Remove(existing.elem)
		delete(p.entries, bundleID)
		existing.handle.markEvicted()
	}
	pe := &poolEntry{bundleID: bundleID, handle: h}
	pe.elem = p.lru.PushFront(pe)
	p.entries[bundleID] = pe
	for p.lru.Len() > maxOpenStaticBundles {
		back := p.lru.Back()
		if back == nil {
			break
		}
		old := back.Value.(*poolEntry)
		p.lru.Remove(back)
		delete(p.entries, old.bundleID)
		old.handle.markEvicted()
	}
	p.mu.Unlock()
	return h, nil
}

func (p *staticBundlePool) triggerRecovery(bundleID, expectedSHA256, destPath string) {
	if p.fetchFn == nil {
		return
	}
	now := p.now()
	p.recoverMu.Lock()
	if p.recovering[bundleID] {
		p.recoverMu.Unlock()
		return
	}
	if until, ok := p.recoverCooldown[bundleID]; ok && now.Before(until) {
		p.recoverMu.Unlock()
		return
	}
	p.recovering[bundleID] = true
	p.recoverMu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		err := p.fetchFn(ctx, bundleID, expectedSHA256, destPath)

		p.recoverMu.Lock()
		delete(p.recovering, bundleID)
		if err != nil {
			p.recoverCooldown[bundleID] = p.now().Add(p.cooldown)
			p.recoverMu.Unlock()
			p.log.Warn("edge: background static bundle recovery failed", "bundle", bundleID, "err", err)
			return
		}
		delete(p.recoverCooldown, bundleID)
		p.recoverMu.Unlock()
		p.log.Info("edge: recovered missing static bundle in background", "bundle", bundleID)
	}()
}

// close evicts and closes all open handles in the pool on server shutdown.
func (p *staticBundlePool) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	for id, pe := range p.entries {
		p.lru.Remove(pe.elem)
		delete(p.entries, id)
		pe.handle.markEvicted()
	}
	p.mu.Unlock()

	for i := range p.hotShards {
		sh := &p.hotShards[i]
		sh.mu.Lock()
		sh.lru.Init()
		clear(sh.items)
		sh.bytes = 0
		sh.mu.Unlock()
	}
}

// evict removes bundleID from both the open handle pool and the hot memory cache.
func (p *staticBundlePool) evict(bundleID string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if pe, ok := p.entries[bundleID]; ok {
		p.lru.Remove(pe.elem)
		delete(p.entries, bundleID)
		pe.handle.markEvicted()
	}
	p.mu.Unlock()

	prefix := bundleID + "\x00"
	for i := range p.hotShards {
		sh := &p.hotShards[i]
		sh.mu.Lock()
		for k, e := range sh.items {
			if strings.HasPrefix(k, prefix) {
				sh.lru.Remove(e.elem)
				delete(sh.items, k)
				sh.bytes -= int64(len(e.data))
			}
		}
		sh.mu.Unlock()
	}
}

func (p *staticBundlePool) getHot(key string) ([]byte, bool) {
	data, _, ok := p.getHotEntry(key)
	return data, ok
}

func (p *staticBundlePool) getHotEntry(key string) ([]byte, string, bool) {
	sh := &p.hotShards[hotShardIndex(key)]
	sh.mu.RLock()
	e, ok := sh.items[key]
	var data []byte
	var outcome string
	atFront := false
	if ok {
		data = e.data
		outcome = e.outcome
		atFront = e.elem == sh.lru.Front()
	}
	sh.mu.RUnlock()
	if !ok {
		return nil, "", false
	}
	if !atFront && sh.mu.TryLock() {
		if cur, exists := sh.items[key]; exists {
			sh.lru.MoveToFront(cur.elem)
		}
		sh.mu.Unlock()
	}
	return data, outcome, true
}

func (p *staticBundlePool) putHot(key string, data []byte) {
	p.putHotEntry(key, data, "")
}

func (p *staticBundlePool) putHotEntry(key string, data []byte, outcome string) {
	if len(data) == 0 || len(data) > maxHotStaticFileBytes+(4<<10) {
		return
	}
	sh := &p.hotShards[hotShardIndex(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if existing, ok := sh.items[key]; ok {
		sh.lru.MoveToFront(existing.elem)
		return
	}
	e := &hotFileEntry{key: key, data: data, outcome: outcome}
	e.elem = sh.lru.PushFront(e)
	sh.items[key] = e
	sh.bytes += int64(len(data))
	for sh.bytes > sh.limit {
		back := sh.lru.Back()
		if back == nil {
			break
		}
		old := back.Value.(*hotFileEntry)
		sh.lru.Remove(back)
		delete(sh.items, old.key)
		sh.bytes -= int64(len(old.data))
	}
}

// EvictStaticBundle releases any open handle and hot memory entries for bundleID so the file
// can be removed safely by PruneStaticBundles.
func (s *Server) EvictStaticBundle(bundleID string) {
	if s.staticPool != nil {
		s.staticPool.evict(bundleID)
	}
}

// serveStatic serves a zero-container static site from its staged .site packfile after all
// shared edge layers (headers, /_berth/*, gate, WAF, request scripts) have run.
func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, v *visitor, rid string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		hdr := http.Header{
			"Allow":                  {"GET, HEAD"},
			"Content-Type":           {"text/plain; charset=utf-8"},
			"X-Content-Type-Options": {"nosniff"},
		}
		if !s.inspectStaticWAFResponse(w, r, e, rid, http.StatusMethodNotAllowed, hdr) {
			return
		}
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	reqPath, ok := normalizeRequestPath(r.URL.Path)
	if !ok {
		if !s.inspectStaticWAFResponse(w, r, e, rid, http.StatusNotFound, http.Header{}) {
			return
		}
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.NotFound, RequestID: rid})
		return
	}

	if e.static.waiting {
		s.serveStaticPage(w, r, e, rid, staticPage{Waiting: true})
		return
	}

	sh := e.static
	handle, err := s.staticPool.acquire(sh.bundleID, sh.sha256)
	if err != nil {
		s.log.Warn("edge: static bundle unavailable", "host", r.Host, "bundle", sh.bundleID, "err", err)
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.DeploymentNotReady, RequestID: rid})
		return
	}
	defer handle.release()

	manifest := handle.bundle.Manifest()
	redirects := manifest.Redirects
	headers := manifest.Headers
	if sh.rules != nil {
		if len(sh.rules.Redirects) > 0 {
			redirects = sh.rules.Redirects
		}
		if len(sh.rules.Headers) > 0 {
			headers = sh.rules.Headers
		}
	}

	// Check whether an asset exists at reqPath for _redirects `force` semantics.
	_, exactExists := resolveStaticEntry(handle.bundle, reqPath, sh.cleanURLs)

	lookupPath := reqPath
	forcedStatus := 0
	if rule, target, matched := staticbundle.EvaluateRedirects(redirects, reqPath, exactExists); matched {
		switch rule.Status {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			loc := target
			if r.URL.RawQuery != "" && !strings.Contains(loc, "?") {
				// Strip _berth_share and _berth_sandbox_token so preview tokens never leak in Location headers.
				if query := cutTokenParams(r.URL.RawQuery); query != "" {
					loc += "?" + query
				}
			}
			hdr := make(http.Header)
			staticbundle.ApplyHeaders(headers, reqPath, hdr)
			if e.cfg.GetProtected() {
				privatize(hdr)
			}
			inspectHdr := hdr.Clone()
			inspectHdr.Set("Location", loc)
			if !s.inspectStaticWAFResponse(w, r, e, rid, rule.Status, inspectHdr) {
				return
			}
			copyHeaders(w.Header(), hdr)
			http.Redirect(w, r, loc, rule.Status)
			return
		case http.StatusOK:
			// Same-site static rewrite only (external URLs already rejected at compile time).
			if clean, valid := normalizeRequestPath(target); valid {
				lookupPath = clean
			}
		case http.StatusNotFound:
			forcedStatus = http.StatusNotFound
			if clean, valid := normalizeRequestPath(target); valid {
				lookupPath = clean
			}
		}
	}

	entry, found := resolveStaticEntry(handle.bundle, lookupPath, sh.cleanURLs)
	status := http.StatusOK
	if forcedStatus != 0 {
		status = forcedStatus
	}

	if !found && forcedStatus == 0 && (sh.autoViewer || sh.directoryListing || len(manifest.Files) == 1) {
		if page, ok := sh.directoryPage(handle.bundle, lookupPath, r); ok {
			s.serveStaticPage(w, r, e, rid, page)
			return
		}
	}

	if !found && forcedStatus == 0 && sh.spaFallback && isSPANavigation(lookupPath, r) {
		if idx, ok := handle.bundle.Lookup("index.html"); ok {
			entry = idx
			found = true
			status = http.StatusOK
		}
	}

	if !found {
		nfClean := strings.TrimPrefix(path.Clean("/"+sh.notFoundPage), "/")
		if nfEntry, ok := handle.bundle.Lookup(nfClean); ok {
			entry = nfEntry
			found = true
			status = http.StatusNotFound
		}
	}

	if !found {
		if !s.inspectStaticWAFResponse(w, r, e, rid, http.StatusNotFound, http.Header{}) {
			return
		}
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.NotFound, RequestID: rid})
		return
	}

	hdr := make(http.Header)
	ct := entry.Meta.ContentType
	if ct == "" {
		ct = "application/octet-stream"
	}
	hdr.Set("Content-Type", ct)
	switch {
	case status == http.StatusNotFound:
		hdr.Set("Cache-Control", "no-cache")
	case entry.Meta.Immutable:
		hdr.Set("Cache-Control", "public, max-age=31536000, immutable")
	case isHTML(hdr):
		hdr.Set("Cache-Control", "public, max-age=0, must-revalidate")
	default:
		hdr.Set("Cache-Control", "public, max-age=3600")
	}
	staticbundle.ApplyHeaders(headers, reqPath, hdr)
	// A direct visit to a preview's original file must not execute script,
	// even with an overriding _headers rule or a sniffed CSV media type.
	_, sourceType := artifactSource(entry.Path)
	if sourceType == "image/svg+xml" || sourceType != "" && len(manifest.Files) == 1 && (sh.autoViewer || sh.artifactKind != "site") {
		hdr.Set("Content-Type", sourceType)
		hdr.Set("X-Content-Type-Options", "nosniff")
		hdr.Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; sandbox")
	}
	// Chromium blocks its PDF viewer inside sandboxed frames. Bind this embed
	// to a single PDF, disallow sniffing and keep site header rules from
	// turning it into a same-origin HTML document.
	if sh.autoViewer && len(manifest.Files) == 1 && ct == "application/pdf" && r.URL.Query().Get("_berth_preview") == "pdf" {
		hdr.Set("Content-Type", "application/pdf")
		hdr.Set("X-Content-Type-Options", "nosniff")
		hdr.Set("Content-Disposition", "inline")
		hdr.Add("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'self'")
	}
	if e.cfg.GetProtected() {
		privatize(hdr)
	}
	baseETag := entry.Meta.ETag
	if baseETag != "" {
		hdr.Set("ETag", baseETag)
	}

	// HTML injection reuse: toolbar + analytics snippets go through the existing injectPage pipeline.
	htmlResp := isHTML(hdr)
	hasInjection := e.toolbar != nil || e.analytics != nil
	if hasInjection && htmlResp && r.Method == http.MethodGet {
		addVary(hdr, "Accept")
	}
	if status == http.StatusOK && htmlResp && hasInjection && r.Method == http.MethodGet && wantsHTML(r) {
		if baseETag != "" && etagMatches(r.Header.Get("If-None-Match"), "W/"+baseETag) {
			hdr.Set("ETag", "W/"+baseETag)
			if !s.inspectStaticWAFResponse(w, r, e, rid, http.StatusNotModified, hdr) {
				return
			}
			copyHeaders(w.Header(), hdr)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if !s.inspectStaticWAFResponse(w, r, e, rid, http.StatusOK, hdr) {
			return
		}
		// Static HTML injection is deterministic per (bundle, path, toolbar, analytics snippet)
		// because neither snippet embeds per-request nonces or visitor data. Cache the rendered
		// bytes in the hot memory tier for files <= maxHotStaticFileBytes so repeat hits avoid
		// disk reads, request cloning, and streaming HTML rescans.
		if entry.Meta.Size > 0 && entry.Meta.Size <= maxHotStaticFileBytes && !isAttachmentDisposition(hdr) {
			host := hostKey(r)
			var analyticsHTML string
			if e.analytics != nil {
				scheme := "http"
				if xfp := r.Header.Get("X-Forwarded-Proto"); xfp != "" {
					if strings.EqualFold(xfp, "https") {
						scheme = "https"
					}
				} else if isHTTPS(r) {
					scheme = "https"
				}
				switch {
				case analyticsOptedOut(hdr):
					s.analytics.add(host, SkipOptOut)
				case noTransform(hdr):
					s.analytics.add(host, SkipNoTransform)
				case cspAllowsFirstParty(hdr, scheme, host):
					analyticsHTML = e.analytics.html()
				case cspAllowsDirect(hdr, e.analytics, host):
					analyticsHTML = e.analytics.directHTML()
				default:
					s.analytics.add(host, SkipCSP)
				}
			}
			tbFlag := "0"
			if e.toolbar != nil {
				tbFlag = "1"
			}
			cacheKey := sh.bundleID + "\x00inj\x00" + entry.Path + "\x00" + tbFlag + "\x00" + analyticsHTML
			data, outcome, hit := s.staticPool.getHotEntry(cacheKey)
			if !hit {
				raw := make([]byte, entry.Meta.Size)
				if _, err := io.ReadFull(entry.RawReader(), raw); err == nil {
					data, outcome = injectHTMLBytes(raw, s.cfg.InjectHold, e.toolbar != nil, analyticsHTML)
					s.staticPool.putHotEntry(cacheKey, data, outcome)
					hit = true
				}
			}
			if hit {
				if analyticsHTML != "" && outcome != "" {
					s.analytics.add(host, outcome)
				}
				hdr.Del("Content-Encoding")
				hdr.Del("Content-MD5")
				hdr.Del("Accept-Ranges")
				if et := hdr.Get("ETag"); et != "" && !strings.HasPrefix(et, "W/") {
					hdr.Set("ETag", "W/"+et)
				}
				hdr.Set("Content-Length", strconv.Itoa(len(data)))
				copyHeaders(w.Header(), hdr)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(data)
				return
			}
		}
		reqCopy := r.Clone(r.Context())
		if reqCopy.Header.Get("X-Forwarded-Proto") == "" && isHTTPS(r) {
			reqCopy.Header.Set("X-Forwarded-Proto", "https")
		}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Request:    reqCopy,
			Header:     hdr,
			Body:       io.NopCloser(entry.RawReader()),
		}
		optedOut := analyticsOptedOut(resp.Header)
		s.injectPage(resp, pageInfo{
			optedOut:  optedOut,
			analytics: e.analytics,
			noToolbar: e.toolbar == nil,
		})
		defer resp.Body.Close()
		copyHeaders(w.Header(), resp.Header)
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, resp.Body)
		return
	}

	// Negotiate pre-compressed encoding (br -> gzip -> raw) unless a Range request asks for byte slices.
	hasRange := r.Header.Get("Range") != ""
	enc := ""
	if entry.HasBrotli() || entry.HasGzip() {
		addVary(hdr, "Accept-Encoding")
	}
	if !hasRange {
		enc = negotiateEncoding(r.Header.Get("Accept-Encoding"), entry.HasBrotli(), entry.HasGzip())
	}
	if enc != "" {
		hdr.Set("Content-Encoding", enc)
		if baseETag != "" {
			hdr.Set("ETag", encodeETag(baseETag, enc))
		}
	}

	// Conditional 304 Not Modified on strong ETag.
	if status == http.StatusOK && hdr.Get("ETag") != "" && etagMatches(r.Header.Get("If-None-Match"), hdr.Get("ETag")) {
		if !s.inspectStaticWAFResponse(w, r, e, rid, http.StatusNotModified, hdr) {
			return
		}
		copyHeaders(w.Header(), hdr)
		w.WriteHeader(http.StatusNotModified)
		return
	}

	// Range requests (and 200 raw requests with Range) use http.ServeContent on io.SectionReader,
	// gated so WAF response inspection runs on the final status and headers before committing.
	if status == http.StatusOK && enc == "" && hasRange {
		gw := &wafGateWriter{
			dst: w,
			hdr: hdr.Clone(),
			check: func(code int, h http.Header) bool {
				return s.inspectStaticWAFResponse(w, r, e, rid, code, h)
			},
		}
		http.ServeContent(gw, r, entry.Path, time.Time{}, entry.RawReader())
		return
	}

	// Select representation size and reader.
	var (
		repSize int64
		reader  func() *io.SectionReader
	)
	switch enc {
	case "br":
		repSize = entry.Meta.BrotliSize
		reader = entry.BrotliReader
	case "gzip":
		repSize = entry.Meta.GzipSize
		reader = entry.GzipReader
	default:
		repSize = entry.Meta.Size
		reader = entry.RawReader
		hdr.Set("Accept-Ranges", "bytes")
	}

	hdr.Set("Content-Length", strconv.FormatInt(repSize, 10))
	if !s.inspectStaticWAFResponse(w, r, e, rid, status, hdr) {
		return
	}
	copyHeaders(w.Header(), hdr)
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}

	// Hot memory tier for small cacheable static files (<= 512 KiB).
	if e.cache && repSize > 0 && repSize <= maxHotStaticFileBytes {
		cacheKey := sh.bundleID + "\x00raw\x00" + entry.Path + "\x00" + enc
		if data, ok := s.staticPool.getHot(cacheKey); ok {
			_, _ = w.Write(data)
			return
		}
		buf := make([]byte, repSize)
		if _, err := io.ReadFull(reader(), buf); err == nil {
			s.staticPool.putHot(cacheKey, buf)
			_, _ = w.Write(buf)
			return
		}
	}

	_, _ = io.Copy(w, reader())
}

// inspectStaticWAFResponse runs response-phase WAF inspection on a static response before
// committing its headers or body to w, mirroring reverseProxy.ModifyResponse/ErrorHandler.
func (s *Server) inspectStaticWAFResponse(w http.ResponseWriter, r *http.Request, e *hostEntry, rid string, status int, hdr http.Header) bool {
	proto := r.Proto
	if proto == "" {
		proto = "HTTP/1.1"
	}
	resp := &http.Response{
		StatusCode: status,
		Proto:      proto,
		Header:     hdr,
	}
	err := s.inspectWAFResponse(r, resp, e, rid)
	if err == nil {
		return true
	}
	if errors.Is(err, errWAFBlocked) {
		errorpage.Write(w, r, errorpage.Page{Kind: errorpage.WAFBlocked, RequestID: rid})
		return false
	}
	errorpage.Write(w, r, errorpage.Page{Kind: errorpage.WAFUnavailable, RequestID: rid})
	return false
}

// wafGateWriter buffers header writes from http.ServeContent until WriteHeader so WAF
// response inspection runs on the exact status and headers before committing to dst.
type wafGateWriter struct {
	dst     http.ResponseWriter
	hdr     http.Header
	check   func(status int, hdr http.Header) bool
	checked bool
	blocked bool
}

func (g *wafGateWriter) Header() http.Header { return g.hdr }

func (g *wafGateWriter) WriteHeader(code int) {
	if g.checked {
		return
	}
	g.checked = true
	if !g.check(code, g.hdr) {
		g.blocked = true
		return
	}
	copyHeaders(g.dst.Header(), g.hdr)
	g.dst.WriteHeader(code)
}

func (g *wafGateWriter) Write(p []byte) (int, error) {
	if !g.checked {
		g.WriteHeader(http.StatusOK)
	}
	if g.blocked {
		return len(p), nil
	}
	return g.dst.Write(p)
}

func normalizeRequestPath(raw string) (string, bool) {
	for _, c := range raw {
		if c < 0x20 || c == 0x7f || c == '\\' {
			return "", false
		}
	}
	if raw == "" {
		return "/", true
	}
	// Reject raw dot-segment traversal before path.Clean collapses it.
	for seg := range strings.SplitSeq(raw, "/") {
		if seg == ".." {
			return "", false
		}
	}
	cleaned := path.Clean("/" + raw)
	if strings.HasSuffix(raw, "/") && cleaned != "/" {
		cleaned += "/"
	}
	return cleaned, true
}

func resolveStaticEntry(b *staticbundle.Bundle, reqPath string, cleanURLs bool) (*staticbundle.Entry, bool) {
	trimmed := strings.TrimPrefix(reqPath, "/")
	if trimmed == "" || strings.HasSuffix(trimmed, "/") {
		return b.Lookup(trimmed + "index.html")
	}
	if e, ok := b.Lookup(trimmed); ok {
		return e, true
	}
	if cleanURLs {
		if e, ok := b.Lookup(trimmed + ".html"); ok {
			return e, true
		}
		if e, ok := b.Lookup(trimmed + "/index.html"); ok {
			return e, true
		}
	}
	return nil, false
}

// isSPANavigation decides whether a missing path should fall back to /index.html.
// Browser navigations (Accept: text/html) or extensionless routes fall back; missing asset
// files with extensions (like /assets/app.js or /logo.png) return 404.
func isSPANavigation(reqPath string, r *http.Request) bool {
	base := path.Base(reqPath)
	ext := path.Ext(base)
	if ext != "" && !strings.EqualFold(ext, ".html") && !strings.EqualFold(ext, ".htm") {
		return false
	}
	if wantsHTML(r) {
		return true
	}
	return ext == ""
}

func negotiateEncoding(acceptEncoding string, hasBr, hasGzip bool) string {
	if acceptEncoding == "" || (!hasBr && !hasGzip) {
		return ""
	}
	var brQ, gzQ float64 = -1, -1
	for part := range strings.SplitSeq(acceptEncoding, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		enc := part
		q := 1.0
		if semi := strings.IndexByte(part, ';'); semi >= 0 {
			enc = strings.TrimSpace(part[:semi])
			for param := range strings.SplitSeq(part[semi+1:], ";") {
				param = strings.TrimSpace(param)
				if strings.HasPrefix(param, "q=") {
					if v, err := strconv.ParseFloat(strings.TrimPrefix(param, "q="), 64); err == nil {
						q = v
					}
				}
			}
		}
		switch {
		case strings.EqualFold(enc, "br"):
			brQ = q
		case strings.EqualFold(enc, "gzip"):
			gzQ = q
		}
	}
	if hasBr && brQ > 0 && (!hasGzip || brQ >= gzQ) {
		return "br"
	}
	if hasGzip && gzQ > 0 {
		return "gzip"
	}
	return ""
}

func encodeETag(etag, enc string) string {
	trimmed := strings.TrimSuffix(etag, `"`)
	if trimmed == etag {
		return etag
	}
	return trimmed + "-" + enc + `"`
}

func etagMatches(ifNoneMatch, current string) bool {
	if ifNoneMatch == "" || current == "" {
		return false
	}
	cur := strings.TrimPrefix(current, "W/")
	for part := range strings.SplitSeq(ifNoneMatch, ",") {
		cand := strings.TrimSpace(part)
		if cand == "*" {
			return true
		}
		if strings.TrimPrefix(cand, "W/") == cur {
			return true
		}
	}
	return false
}

func copyHeaders(dst, src http.Header) {
	for k, vals := range src {
		dst[k] = append([]string(nil), vals...)
	}
}
