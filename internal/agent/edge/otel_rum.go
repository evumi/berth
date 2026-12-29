package edge

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	randv2 "math/rand/v2"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/time/rate"

	"github.com/evumi/berth/internal/core"
)

const (
	otelRUMTracesPath = "/_berth/otel/v1/traces"
	// TraceIDHeader correlates the W3C trace_id with X-Berth-Id on HTTP responses when tracing is active.
	TraceIDHeader = "X-Berth-Trace-Id"

	// Tight public ingress caps to resist browser/anonymous DoS.
	maxRUMBodyBytes            = 128 << 10 // 128 KiB per browser beacon
	maxRUMInFlight             = 64        // edge-wide concurrent RUM forwards
	maxRUMInFlightPerHost      = 16        // per-host share of concurrent forwards
	maxEdgeSpanInFlight        = 32        // edge-wide concurrent Berth Edge root span emissions
	maxEdgeSpanInFlightPerHost = 8         // per-host share so one noisy host cannot starve others
	edgeSpanHostReqPerSec      = 20.0      // per-host edge span emission rate limit
	edgeSpanHostBurst          = 40
	maxEdgeSpanHostBuckets     = 1024
	edgeSpanBatchSize          = 128
	edgeSpanFlushInterval      = 150 * time.Millisecond
	edgeSpanMaxQueue           = 1024 // spans held per tracer, until they are sent
	edgeSpanMaxQueuePerHost    = 256
	edgeSpanSendersPerTracer   = 8
	rumIPReqPerSec             = 0.5 // 30 req/min per (host, clientIP)
	rumIPBurst                 = 10
	rumHostReqPerSec           = 5.0 // 300 req/min per host
	rumHostBurst               = 60
	maxRUMIPBucketsPerHost     = 512
	maxRUMIPBucketsTotal       = 4096
	rumIPIdleTTL               = 5 * time.Minute
)

// OTelRUM forwards verified browser RUM OTLP/HTTP trace payloads to berth-otel over its
// isolated Unix socket (*otelplugin.Manager satisfies this).
type OTelRUM interface {
	IngestRUM(ctx context.Context, p *core.OTelRUMProfile, contentType, contentEncoding string, body []byte) (status int, contentTypeOut string, respBody []byte, err error)
}

// OTelEdgeTracer is an optional extension of OTelRUM that ingests verified Berth Edge root
// spans carrying X-Berth-Request-Id / X-Berth-Id correlation (*otelplugin.Manager satisfies it).
type OTelEdgeTracer interface {
	IngestEdgeSpan(ctx context.Context, p *core.OTelRUMProfile, rid, berthID string, body []byte) error
}

type rumBucket struct {
	lim      *rate.Limiter
	lastSeen time.Time
}

// OTelEdgeSpanStats reports Berth Edge root span emission and drop counts (also on /_berth/metrics).
type OTelEdgeSpanStats struct {
	Emitted          uint64
	DroppedRateLimit uint64
	DroppedInFlight  uint64
}

type edgeSpanEntry struct {
	tracer       OTelEdgeTracer
	profile      *core.OTelRUMProfile
	host         string
	rid          string
	berthID      string
	traceID      string
	spanID       string
	parentSpanID string
	method       string
	path         string
	status       int
	startNS      int64
	endNS        int64
}

// edgeSpanSends is one tracer's share: a tracer that does not answer fills its own queue and
// keeps its own senders busy, never another's.
type edgeSpanSends struct {
	queued  int               // spans not sent yet, batched or not
	batches [][]edgeSpanEntry // one deployment each
	senders int
}

type otelRUMState struct {
	now                     func() time.Time
	mu                      sync.Mutex
	inFlight                int
	hostFlight              map[string]int
	hostLimit               map[string]*rumBucket
	ipByHost                map[string]map[string]*rumBucket // host -> clientIP -> bucket
	totalIPCount            int
	lastSweep               time.Time
	edgeInFlight            int
	edgeHostFlight          map[string]int
	edgeHostLimit           map[string]*rumBucket
	edgeSpanEmitted         uint64
	edgeSpanDroppedRate     uint64
	edgeSpanDroppedInFlight uint64

	// Edge root spans wait here for edgeSpanFlushInterval, or until edgeSpanBatchSize of them.
	edgeQueue      []edgeSpanEntry
	edgeHostQueued map[string]int
	edgeSends      map[OTelEdgeTracer]*edgeSpanSends
	edgeTimerSet   bool
	edgeClosed     bool
	edgeSenders    sync.WaitGroup
	edgeCtx        context.Context // ends the sends still running when close gives up on them
	edgeCancel     context.CancelFunc
}

func newOTelRUMState(now func() time.Time) *otelRUMState {
	if now == nil {
		now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &otelRUMState{
		now:            now,
		hostFlight:     map[string]int{},
		hostLimit:      map[string]*rumBucket{},
		ipByHost:       map[string]map[string]*rumBucket{},
		edgeHostFlight: map[string]int{},
		edgeHostLimit:  map[string]*rumBucket{},
		edgeHostQueued: map[string]int{},
		edgeSends:      map[OTelEdgeTracer]*edgeSpanSends{},
		edgeCtx:        ctx,
		edgeCancel:     cancel,
	}
}

func (st *otelRUMState) enqueueEdgeSpan(entry edgeSpanEntry) bool {
	if entry.tracer == nil || entry.profile == nil {
		return false
	}
	now := st.now()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.edgeClosed {
		return false
	}
	sends := st.edgeSends[entry.tracer]
	if sends != nil && sends.queued >= edgeSpanMaxQueue || st.edgeHostQueued[entry.host] >= edgeSpanMaxQueuePerHost {
		st.edgeSpanDroppedInFlight++
		return false
	}
	hb := st.edgeHostLimit[entry.host]
	if hb == nil {
		if len(st.edgeHostLimit) >= maxEdgeSpanHostBuckets {
			st.sweepIdleLocked(now, entry.host)
		}
		if len(st.edgeHostLimit) >= maxEdgeSpanHostBuckets {
			evictOldestIP(st.edgeHostLimit)
		}
		hb = &rumBucket{lim: rate.NewLimiter(rate.Limit(edgeSpanHostReqPerSec), edgeSpanHostBurst)}
		st.edgeHostLimit[entry.host] = hb
	}
	hb.lastSeen = now
	if !hb.lim.AllowN(now, 1) {
		st.edgeSpanDroppedRate++
		return false
	}

	if sends == nil {
		sends = &edgeSpanSends{}
		st.edgeSends[entry.tracer] = sends
	}
	sends.queued++
	st.edgeHostQueued[entry.host]++
	st.edgeSpanEmitted++
	st.edgeQueue = append(st.edgeQueue, entry)
	if len(st.edgeQueue) >= edgeSpanBatchSize {
		st.flushEdgeSpansLocked()
	} else if !st.edgeTimerSet {
		st.edgeTimerSet = true
		time.AfterFunc(edgeSpanFlushInterval, func() {
			st.mu.Lock()
			defer st.mu.Unlock()
			st.edgeTimerSet = false
			st.flushEdgeSpansLocked()
		})
	}
	return true
}

const edgeSpanShutdownTimeout = 5 * time.Second

// flushEdgeSpansLocked hands the waiting spans to their tracers' senders, one batch per
// deployment (a request to the plugin carries one identity). Caller holds mu.
func (st *otelRUMState) flushEdgeSpansLocked() {
	type groupKey struct {
		tracer   OTelEdgeTracer
		orgID    string
		projID   string
		envID    string
		svcID    string
		deployID string
		svcName  string
	}
	var order []groupKey
	groups := make(map[groupKey][]edgeSpanEntry, 4)
	for _, e := range st.edgeQueue {
		k := groupKey{
			tracer:   e.tracer,
			orgID:    e.profile.OrgID,
			projID:   e.profile.ProjectID,
			envID:    e.profile.EnvironmentID,
			svcID:    e.profile.ServiceID,
			deployID: e.profile.DeploymentID,
			svcName:  e.profile.ServiceName,
		}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], e)
	}
	st.edgeQueue = nil
	for _, k := range order {
		sends := st.edgeSends[k.tracer]
		sends.batches = append(sends.batches, groups[k])
		if sends.senders < edgeSpanSendersPerTracer {
			sends.senders++
			st.edgeSenders.Add(1)
			go st.sendEdgeSpans(k.tracer, sends)
		}
	}
}

// sendEdgeSpans sends the tracer's batches until none is left.
func (st *otelRUMState) sendEdgeSpans(tracer OTelEdgeTracer, sends *edgeSpanSends) {
	defer st.edgeSenders.Done()
	st.mu.Lock()
	defer st.mu.Unlock()
	for len(sends.batches) > 0 {
		batch := sends.batches[0]
		sends.batches[0] = nil
		sends.batches = sends.batches[1:]
		st.mu.Unlock()
		sendEdgeSpanBatch(st.edgeCtx, tracer, batch)
		st.mu.Lock()
		sends.queued -= len(batch)
		for _, e := range batch {
			if st.edgeHostQueued[e.host]--; st.edgeHostQueued[e.host] <= 0 {
				delete(st.edgeHostQueued, e.host)
			}
		}
	}
	sends.senders--
	if sends.queued == 0 {
		delete(st.edgeSends, tracer)
	}
}

func sendEdgeSpanBatch(ctx context.Context, tracer OTelEdgeTracer, batch []edgeSpanEntry) {
	if ctx.Err() != nil {
		return
	}
	profile := batch[0].profile
	body := buildEdgeSpanBatchOTLPJSON(profile.ServiceName, batch)
	if len(body) == 0 {
		return
	}
	// The headers name one request; the spans of a larger batch each name their own.
	rid, berthID := "", ""
	if len(batch) == 1 {
		rid, berthID = batch[0].rid, batch[0].berthID
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_ = tracer.IngestEdgeSpan(ctx, profile, rid, berthID, body)
}

// close sends what is queued, for at most edgeSpanShutdownTimeout.
func (st *otelRUMState) close() {
	if st == nil {
		return
	}
	st.mu.Lock()
	st.edgeClosed = true
	st.flushEdgeSpansLocked()
	st.mu.Unlock()
	t := time.AfterFunc(edgeSpanShutdownTimeout, st.edgeCancel)
	defer t.Stop()
	st.edgeSenders.Wait()
	st.edgeCancel()
}

func (st *otelRUMState) sweepIdleLocked(now time.Time, keepHost string) {
	for h, m := range st.ipByHost {
		for ip, b := range m {
			if now.Sub(b.lastSeen) > rumIPIdleTTL {
				delete(m, ip)
				st.totalIPCount--
			}
		}
		if len(m) == 0 && h != keepHost {
			delete(st.ipByHost, h)
		}
	}
	for h, b := range st.hostLimit {
		if h != keepHost && now.Sub(b.lastSeen) > rumIPIdleTTL && st.hostFlight[h] == 0 {
			delete(st.hostLimit, h)
		}
	}
	for h, b := range st.edgeHostLimit {
		if h != keepHost && now.Sub(b.lastSeen) > rumIPIdleTTL && st.edgeHostFlight[h] == 0 {
			delete(st.edgeHostLimit, h)
		}
	}
}

// allowAndAcquireEdgeSpan enforces edge-wide and per-host concurrency + rate limits
// so one noisy tenant host cannot starve edge tracing for other tenants or flood berth-otel.
func (st *otelRUMState) allowAndAcquireEdgeSpan(host string) (release func(), ok bool) {
	now := st.now()
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.edgeInFlight >= maxEdgeSpanInFlight || st.edgeHostFlight[host] >= maxEdgeSpanInFlightPerHost {
		st.edgeSpanDroppedInFlight++
		return nil, false
	}
	hb := st.edgeHostLimit[host]
	if hb == nil {
		if len(st.edgeHostLimit) >= maxEdgeSpanHostBuckets {
			st.sweepIdleLocked(now, host)
		}
		if len(st.edgeHostLimit) >= maxEdgeSpanHostBuckets {
			evictOldestIP(st.edgeHostLimit)
		}
		hb = &rumBucket{lim: rate.NewLimiter(rate.Limit(edgeSpanHostReqPerSec), edgeSpanHostBurst)}
		st.edgeHostLimit[host] = hb
	}
	hb.lastSeen = now
	if !hb.lim.AllowN(now, 1) {
		st.edgeSpanDroppedRate++
		return nil, false
	}

	st.edgeSpanEmitted++
	st.edgeInFlight++
	st.edgeHostFlight[host]++
	return func() {
		st.mu.Lock()
		st.edgeInFlight--
		if st.edgeHostFlight[host] <= 1 {
			delete(st.edgeHostFlight, host)
		} else {
			st.edgeHostFlight[host]--
		}
		st.mu.Unlock()
	}, true
}

func (st *otelRUMState) edgeSpanStats() OTelEdgeSpanStats {
	if st == nil {
		return OTelEdgeSpanStats{}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return OTelEdgeSpanStats{
		Emitted:          st.edgeSpanEmitted,
		DroppedRateLimit: st.edgeSpanDroppedRate,
		DroppedInFlight:  st.edgeSpanDroppedInFlight,
	}
}

// OTelEdgeSpanStats returns Berth Edge root span emission and drop counters (also on /_berth/metrics).
func (s *Server) OTelEdgeSpanStats() OTelEdgeSpanStats {
	if s.rum == nil {
		return OTelEdgeSpanStats{}
	}
	return s.rum.edgeSpanStats()
}

func evictOldestIP(m map[string]*rumBucket) bool {
	var (
		oldestKey string
		oldestAt  time.Time
		found     bool
	)
	for ip, b := range m {
		if !found || b.lastSeen.Before(oldestAt) {
			oldestKey = ip
			oldestAt = b.lastSeen
			found = true
		}
	}
	if !found {
		return false
	}
	delete(m, oldestKey)
	return true
}

func (st *otelRUMState) allowRateLocked(now time.Time, host, ip string) bool {
	if st.totalIPCount > maxRUMIPBucketsTotal/2 && (st.lastSweep.IsZero() || now.Sub(st.lastSweep) >= time.Second) {
		st.sweepIdleLocked(now, host)
		st.lastSweep = now
	}
	hostMap := st.ipByHost[host]
	if hostMap == nil {
		hostMap = map[string]*rumBucket{}
		st.ipByHost[host] = hostMap
	}
	ib := hostMap[ip]
	if ib == nil {
		if len(hostMap) >= maxRUMIPBucketsPerHost {
			for k, b := range hostMap {
				if now.Sub(b.lastSeen) > rumIPIdleTTL {
					delete(hostMap, k)
					st.totalIPCount--
				}
			}
			if len(hostMap) >= maxRUMIPBucketsPerHost && evictOldestIP(hostMap) {
				st.totalIPCount--
			}
		}
		if st.totalIPCount >= maxRUMIPBucketsTotal {
			st.sweepIdleLocked(now, host)
			st.lastSweep = now
		}
		if st.totalIPCount >= maxRUMIPBucketsTotal {
			// Evict oldest IP from the heaviest host map so one tenant's IP spray
			// can never starve another tenant's RUM traffic.
			var offender string
			maxLen := 0
			for h, m := range st.ipByHost {
				if len(m) > maxLen {
					maxLen = len(m)
					offender = h
				}
			}
			if offender != "" && evictOldestIP(st.ipByHost[offender]) {
				st.totalIPCount--
				if len(st.ipByHost[offender]) == 0 && offender != host {
					delete(st.ipByHost, offender)
				}
			}
		}
		ib = &rumBucket{lim: rate.NewLimiter(rate.Limit(rumIPReqPerSec), rumIPBurst)}
		hostMap[ip] = ib
		st.totalIPCount++
	}
	ib.lastSeen = now
	if !ib.lim.AllowN(now, 1) {
		return false
	}

	// The host budget is charged only for what the client itself may still send.
	hb := st.hostLimit[host]
	if hb == nil {
		hb = &rumBucket{lim: rate.NewLimiter(rate.Limit(rumHostReqPerSec), rumHostBurst)}
		st.hostLimit[host] = hb
	}
	hb.lastSeen = now
	return hb.lim.AllowN(now, 1)
}

func (st *otelRUMState) allowRate(host, ip string) bool {
	now := st.now()
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.allowRateLocked(now, host, ip)
}

func (st *otelRUMState) acquireSlotLocked(host string) (release func(), ok bool) {
	if st.inFlight >= maxRUMInFlight || st.hostFlight[host] >= maxRUMInFlightPerHost {
		return nil, false
	}
	st.inFlight++
	st.hostFlight[host]++
	return func() {
		st.mu.Lock()
		st.inFlight--
		if st.hostFlight[host] <= 1 {
			delete(st.hostFlight, host)
		} else {
			st.hostFlight[host]--
		}
		st.mu.Unlock()
	}, true
}

func (st *otelRUMState) acquireSlot(host string) (release func(), ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.acquireSlotLocked(host)
}

func (st *otelRUMState) allowAndAcquire(host, ip string) (release func(), ok bool) {
	now := st.now()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.inFlight >= maxRUMInFlight || st.hostFlight[host] >= maxRUMInFlightPerHost {
		return nil, false
	}
	if !st.allowRateLocked(now, host, ip) {
		return nil, false
	}
	return st.acquireSlotLocked(host)
}

func decodeOTelRUM(raw []byte) (*core.OTelRUMProfile, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var p core.OTelRUMProfile
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	if p.OrgID == "" || p.ServiceID == "" || p.EnvironmentID == "" {
		return nil, nil
	}
	var clean []string
	for _, o := range p.AllowedOrigins {
		norm, err := core.NormalizeBrowserOrigin(o)
		if err != nil {
			continue
		}
		if !slices.Contains(clean, norm) {
			clean = append(clean, norm)
		}
	}
	p.AllowedOrigins = clean
	if len(clean) > 0 {
		p.BrowserRUM = true
	} else {
		p.BrowserRUM = false
	}
	if !p.BrowserRUM && !p.EdgeTracing {
		return nil, nil
	}
	return &p, nil
}

func matchAllowedOrigin(rawOrigin string, allowed []string) (string, bool) {
	norm, err := core.NormalizeBrowserOrigin(rawOrigin)
	if err != nil {
		return "", false
	}
	if slices.Contains(allowed, norm) {
		return norm, true
	}
	return "", false
}

// serveOTelRUM handles browser OTLP/HTTP trace ingestion at /_berth/otel/v1/traces with
// strict explicit Origin allowlisting, CORS preflight, preview-gate authentication for
// protected hosts, Content-Type/Encoding checks, per-host bounded IP rate limiting, and 128 KiB body cap.
func (s *Server) serveOTelRUM(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, host string, secure bool, _ string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Add("Vary", "Origin")
	if e == nil || e.otelRUM == nil || !e.otelRUM.BrowserRUM || len(e.otelRUM.AllowedOrigins) == 0 || s.cfg.OTel == nil {
		http.NotFound(w, r)
		return
	}
	matchedOrigin, ok := matchAllowedOrigin(r.Header.Get("Origin"), e.otelRUM.AllowedOrigins)
	if !ok {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", matchedOrigin)

	switch r.Method {
	case http.MethodOptions:
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Encoding")
		w.Header().Set("Access-Control-Max-Age", "600")
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "POST, OPTIONS")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if e.cfg.GetProtected() {
		w.Header().Add("Vary", "Cookie")
		if !s.hasValidGateOrShareCookie(r, t, e, host, secure, s.cfg.Now()) {
			w.Header().Set("WWW-Authenticate", `Berth realm="preview"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
	}

	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (mediaType != "application/json" && mediaType != "application/x-protobuf") {
		http.Error(w, "unsupported content type", http.StatusUnsupportedMediaType)
		return
	}
	ce := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
	if ce != "" && ce != "gzip" {
		http.Error(w, "unsupported content encoding", http.StatusUnsupportedMediaType)
		return
	}

	clientIP, _ := resolveClientIP(r, e.clientPolicy())
	if clientIP == "" {
		clientIP = "unknown"
	}
	// Rate-limit before buffering the body, then receive the bounded body before acquiring
	// a shared forwarding slot so slow uploads cannot exhaust slots for other tenants.
	if !s.rum.allowRate(host, clientIP) {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	body, err := receiveBody(w, r, maxRUMBodyBytes)
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if len(body) == 0 {
		http.Error(w, "empty payload", http.StatusBadRequest)
		return
	}
	if len(body) > maxRUMBodyBytes {
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}

	release, allowed := s.rum.acquireSlot(host)
	if !allowed {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}
	defer release()

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	status, ctOut, respBody, err := s.cfg.OTel.IngestRUM(ctx, e.otelRUM, mediaType, ce, body)
	if err != nil && status == 0 {
		http.Error(w, "otel plugin unavailable", http.StatusServiceUnavailable)
		return
	}
	if ctOut != "" {
		w.Header().Set("Content-Type", ctOut)
	}
	w.WriteHeader(status)
	_, _ = w.Write(respBody)
}

func isHexFixed(s string, wantLen int) bool {
	if len(s) != wantLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func isLowerHexNonZero(s string, wantLen int) bool {
	if !isHexFixed(s, wantLen) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			return true
		}
	}
	return false
}

// parseTraceparent parses a W3C traceparent header ("00-<32hex>-<16hex>-<2hex>") and returns
// traceID, parentSpanID, and whether the W3C sampled flag (0x01) is set.
func parseTraceparent(raw string) (traceID, parentSpanID string, sampled, ok bool) {
	parts := strings.Split(strings.TrimSpace(raw), "-")
	if len(parts) != 4 || !isHexFixed(parts[0], 2) || !isHexFixed(parts[3], 2) {
		return "", "", false, false
	}
	if strings.EqualFold(parts[0], "ff") {
		return "", "", false, false
	}
	if !isLowerHexNonZero(parts[1], 32) || !isLowerHexNonZero(parts[2], 16) {
		return "", "", false, false
	}
	flags, err := strconv.ParseUint(parts[3], 16, 8)
	if err != nil {
		return "", "", false, false
	}
	return strings.ToLower(parts[1]), strings.ToLower(parts[2]), (flags & 0x01) != 0, true
}

// traceIDSampled applies deterministic head-sampling on the trailing 64 bits of traceID,
// matching OTel's TraceIdRatioBasedSampler semantics.
func traceIDSampled(traceID string, ratio *float64) bool {
	if ratio == nil || *ratio >= 1 {
		return true
	}
	if *ratio <= 0 {
		return false
	}
	b, err := hex.DecodeString(traceID)
	if err != nil || len(b) < 8 {
		return true
	}
	v := binary.BigEndian.Uint64(b[len(b)-8:])
	return float64(v)/float64(math.MaxUint64) < *ratio
}

// truncateUTF8 cuts s to at most maxBytes. The result is always a fresh copy: a short slice of
// a request's URL or header otherwise pins the whole underlying buffer for as long as kept.
func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) == 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return strings.Clone(s)
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.Clone(s[:n])
}

func randHex(nBytes int) string {
	var buf [16]byte
	b := buf[:nBytes]
	rng := ridRandPool.Get().(*randv2.ChaCha8)
	v1 := rng.Uint64()
	var v2 uint64
	if nBytes > 8 {
		v2 = rng.Uint64()
	}
	ridRandPool.Put(rng)
	binary.LittleEndian.PutUint64(buf[:8], v1)
	if nBytes > 8 {
		binary.LittleEndian.PutUint64(buf[8:16], v2)
	}
	// Guarantee non-zero per W3C Trace Context spec.
	allZero := true
	for _, v := range b {
		if v != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		b[len(b)-1] = 1
	}
	var out [32]byte
	hex.Encode(out[:nBytes*2], b)
	return string(out[:nBytes*2])
}

type edgeTraceResponseWriter struct {
	http.ResponseWriter
	status int
}

func (w *edgeTraceResponseWriter) WriteHeader(code int) {
	// Ignore interim 1xx responses (100/102/103) so they do not mask the final status code.
	if w.status == 0 && (code < 100 || code >= 200 || code == http.StatusSwitchingProtocols) {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *edgeTraceResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *edgeTraceResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// startEdgeTrace correlates incoming/generated W3C traceparent with X-Berth-Id / X-Berth-Request-Id,
// injects Traceparent upstream and X-Berth-Trace-Id on the response, and emits a verified
// Berth Edge root span when edge_tracing is active for this host.
func (s *Server) startEdgeTrace(w http.ResponseWriter, r *http.Request, e *hostEntry, host, rid, berthID string) (http.ResponseWriter, func()) {
	if e == nil || e.otelRUM == nil || !e.otelRUM.EdgeTracing || e.storage != nil || strings.HasPrefix(r.URL.Path, prefixPath) {
		return w, func() {}
	}

	inTraceID, inParentID, inSampled, hasIn := parseTraceparent(r.Header.Get("Traceparent"))
	traceID := inTraceID
	parentSpanID := inParentID
	sampled := inSampled
	if !hasIn {
		traceID = randHex(16)
		parentSpanID = ""
		sampled = traceIDSampled(traceID, e.otelRUM.TracesSamplerRatio)
	}
	edgeSpanID := randHex(8)
	flagsHex := "00"
	if sampled {
		flagsHex = "01"
	}
	r.Header.Set("Traceparent", "00-"+traceID+"-"+edgeSpanID+"-"+flagsHex)
	w.Header().Set(TraceIDHeader, traceID)

	tracer, ok := s.cfg.OTel.(OTelEdgeTracer)
	if !ok || tracer == nil {
		return w, func() {}
	}
	startNS := s.cfg.Now().UnixNano()
	tw := &edgeTraceResponseWriter{ResponseWriter: w}
	profile := e.otelRUM
	method := r.Method
	path := r.URL.Path
	if path == "" {
		path = "/"
	}
	path = truncateUTF8(path, 256)
	reqCtx := r.Context()

	return tw, func() {
		endNS := s.cfg.Now().UnixNano()
		if endNS < startNS {
			endNS = startNS
		}
		status := tw.status
		if status == 0 {
			if reqCtx.Err() != nil {
				status = 499 // client closed request before headers were written
			} else {
				status = http.StatusOK
			}
		}
		if !sampled && status < 500 {
			return
		}
		s.rum.enqueueEdgeSpan(edgeSpanEntry{
			tracer:       tracer,
			profile:      profile,
			host:         host,
			rid:          rid,
			berthID:      berthID,
			traceID:      traceID,
			spanID:       edgeSpanID,
			parentSpanID: parentSpanID,
			method:       method,
			path:         path,
			status:       status,
			startNS:      startNS,
			endNS:        endNS,
		})
	}
}

func buildEdgeSpanOTLPJSON(serviceName, traceID, spanID, parentSpanID, method, path, host string, status int, startNS, endNS int64) []byte {
	return buildEdgeSpanBatchOTLPJSON(serviceName, []edgeSpanEntry{{
		traceID:      traceID,
		spanID:       spanID,
		parentSpanID: parentSpanID,
		method:       method,
		path:         path,
		host:         host,
		status:       status,
		startNS:      startNS,
		endNS:        endNS,
	}})
}

func buildEdgeSpanBatchOTLPJSON(serviceName string, entries []edgeSpanEntry) []byte {
	type anyVal struct {
		StringValue string `json:"stringValue,omitempty"`
		IntValue    string `json:"intValue,omitempty"`
	}
	type kv struct {
		Key   string `json:"key"`
		Value anyVal `json:"value"`
	}
	type spanStatus struct {
		Code int `json:"code"`
	}
	type spanDoc struct {
		TraceID           string     `json:"traceId"`
		SpanID            string     `json:"spanId"`
		ParentSpanID      string     `json:"parentSpanId,omitempty"`
		Name              string     `json:"name"`
		Kind              int        `json:"kind"`
		StartTimeUnixNano string     `json:"startTimeUnixNano"`
		EndTimeUnixNano   string     `json:"endTimeUnixNano"`
		Status            spanStatus `json:"status"`
		Attributes        []kv       `json:"attributes"`
	}
	spans := make([]spanDoc, 0, len(entries))
	for _, e := range entries {
		statusCode := 1 // OK
		if e.status >= 500 {
			statusCode = 2 // ERROR
		}
		attrs := make([]kv, 0, 6)
		attrs = append(attrs,
			kv{Key: "http.request.method", Value: anyVal{StringValue: e.method}},
			kv{Key: "url.path", Value: anyVal{StringValue: e.path}},
			kv{Key: "server.address", Value: anyVal{StringValue: e.host}},
			kv{Key: "http.response.status_code", Value: anyVal{IntValue: strconv.Itoa(e.status)}},
		)
		if e.rid != "" {
			attrs = append(attrs, kv{Key: "berth.request_id", Value: anyVal{StringValue: e.rid}})
		}
		if e.berthID != "" {
			attrs = append(attrs, kv{Key: "berth.id", Value: anyVal{StringValue: e.berthID}})
		}
		spans = append(spans, spanDoc{
			TraceID:           e.traceID,
			SpanID:            e.spanID,
			ParentSpanID:      e.parentSpanID,
			Name:              e.method + " " + e.path,
			Kind:              2, // SPAN_KIND_SERVER
			StartTimeUnixNano: strconv.FormatInt(e.startNS, 10),
			EndTimeUnixNano:   strconv.FormatInt(e.endNS, 10),
			Status:            spanStatus{Code: statusCode},
			Attributes:        attrs,
		})
	}
	payload := map[string]any{
		"resourceSpans": []any{
			map[string]any{
				"resource": map[string]any{
					"attributes": []kv{
						{Key: "service.name", Value: anyVal{StringValue: serviceName}},
					},
				},
				"scopeSpans": []any{
					map[string]any{
						"scope": map[string]any{"name": "berth.edge"},
						"spans": spans,
					},
				},
			},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}
