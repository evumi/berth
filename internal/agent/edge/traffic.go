package edge

import (
	"bufio"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	trafficShardCount         = 32
	maxTrafficBuckets         = 2048
	maxTrafficBucketsPerShard = maxTrafficBuckets / trafficShardCount
	maxDrainTrafficBuckets    = 256
	maxTrackedPagesPerWin     = core.EdgeTrafficMaxPages * 4
	maxTrackedBrokenPerWin    = core.EdgeTrafficMaxBroken * 4
	maxTrackedReferrersPerWin = core.EdgeTrafficMaxReferrers * 4
	maxTrackedProbesPerWin    = core.EdgeTrafficMaxProbes * 4
	maxTrackedAssetsPerWin    = core.EdgeTrafficMaxAssets * 4
	maxTrackedCodesPerWin     = core.EdgeTrafficMaxCodes * 2
	maxTrafficPathLen         = 256
	maxTrafficHostLen         = 128
)

type trafficKey struct {
	orgID    string
	svcID    string
	envID    string
	hourUnix int64
}

type trafficAssetStat struct {
	requests uint64
	bytes    uint64
}

type trafficBucket struct {
	requests         uint64
	pages            uint64
	errors           uint64
	bytes            uint64
	status2xx        uint64
	status3xx        uint64
	status4xx        uint64
	status5xx        uint64
	apiRequests      uint64
	botRequests      uint64
	monitorRequests  uint64
	prefetchRequests uint64
	assetRequests    uint64
	assetBytes       uint64
	probeRequests    uint64

	hll []byte

	pagesMap         map[string]uint64
	pagesOther       uint64
	brokenMap        map[string]uint64
	brokenOther      uint64
	referrersMap     map[string]uint64
	referrersOther   uint64
	codesMap         map[string]uint64
	codesOther       uint64
	probesMap        map[string]uint64
	probesOther      uint64
	assetsMap        map[string]*trafficAssetStat
	assetsOtherReqs  uint64
	assetsOtherBytes uint64
}

type trafficShard struct {
	mu      sync.Mutex
	buckets map[trafficKey]*trafficBucket
}

type cachedDailySalt struct {
	dayNum    int64
	salt      []byte
	ipadState []byte // marshaled sha256 state after absorbing (key XOR 0x36)
	opadState []byte // marshaled sha256 state after absorbing (key XOR 0x5c)
}

var sha256Pool = sync.Pool{
	New: func() any { return sha256.New() },
}

func newCachedDailySalt(dayNum int64, salt []byte) *cachedDailySalt {
	var key [sha256.BlockSize]byte
	if len(salt) > sha256.BlockSize {
		sum := sha256.Sum256(salt)
		copy(key[:], sum[:])
	} else {
		copy(key[:], salt)
	}
	var ipad, opad [sha256.BlockSize]byte
	for i := range sha256.BlockSize {
		ipad[i] = key[i] ^ 0x36
		opad[i] = key[i] ^ 0x5c
	}
	h := sha256.New()
	_, _ = h.Write(ipad[:])
	ipadState, _ := h.(encoding.BinaryMarshaler).MarshalBinary()
	h.Reset()
	_, _ = h.Write(opad[:])
	opadState, _ := h.(encoding.BinaryMarshaler).MarshalBinary()
	return &cachedDailySalt{
		dayNum:    dayNum,
		salt:      salt,
		ipadState: ipadState,
		opadState: opadState,
	}
}

// edgeTrafficCollector aggregates privacy-preserving per-hour HTTP traffic deltas in memory
// across 32 independent shards until drained on the agent heartbeat. No IP addresses, cookies,
// or query strings are stored.
type edgeTrafficCollector struct {
	now func() time.Time

	hllPrecision atomic.Int32
	rawSink      atomic.Pointer[func(core.EdgeTrafficEvent)]
	saltCache    atomic.Pointer[cachedDailySalt]

	saltMu     sync.RWMutex
	panelSalts map[string][]byte // UTC YYYY-MM-DD -> 32-byte key (today + tomorrow, memory only)
	localDay   string
	localSalt  []byte

	shards [trafficShardCount]trafficShard
}

func newEdgeTrafficCollector(now func() time.Time) *edgeTrafficCollector {
	if now == nil {
		now = time.Now
	}
	c := &edgeTrafficCollector{
		now:        now,
		panelSalts: map[string][]byte{},
	}
	c.hllPrecision.Store(core.EdgeTrafficHLLPrecision)
	for i := range c.shards {
		c.shards[i].buckets = map[trafficKey]*trafficBucket{}
	}
	return c
}

func (c *edgeTrafficCollector) setHLLPrecision(p int) {
	if !core.ValidEdgeHLLPrecision(p) {
		p = core.EdgeTrafficHLLPrecision
	}
	c.hllPrecision.Store(int32(p))
}

func (c *edgeTrafficCollector) precision() int {
	p := int(c.hllPrecision.Load())
	if !core.ValidEdgeHLLPrecision(p) {
		return core.EdgeTrafficHLLPrecision
	}
	return p
}

func (c *edgeTrafficCollector) setRawSink(fn func(core.EdgeTrafficEvent)) {
	if fn == nil {
		c.rawSink.Store(nil)
		return
	}
	c.rawSink.Store(&fn)
}

func trafficShardIndex(orgID, svcID, envID string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(orgID); i++ {
		h ^= uint32(orgID[i])
		h *= 16777619
	}
	h ^= 0
	h *= 16777619
	for i := 0; i < len(svcID); i++ {
		h ^= uint32(svcID[i])
		h *= 16777619
	}
	h ^= 0
	h *= 16777619
	for i := 0; i < len(envID); i++ {
		h ^= uint32(envID[i])
		h *= 16777619
	}
	return int(h & (trafficShardCount - 1))
}

func utcDayNumber(t time.Time) int64 {
	u := t.Unix()
	if u >= 0 {
		return u / 86400
	}
	return (u - 86399) / 86400
}

func (c *edgeTrafficCollector) setVisitorSalts(day string, salt []byte, nextDay string, nextSalt []byte) {
	c.saltMu.Lock()
	defer c.saltMu.Unlock()
	if c.panelSalts == nil {
		c.panelSalts = map[string][]byte{}
	}
	if day != "" && len(salt) >= 16 {
		c.panelSalts[day] = append([]byte(nil), salt...)
	}
	if nextDay != "" && len(nextSalt) >= 16 {
		c.panelSalts[nextDay] = append([]byte(nil), nextSalt...)
	}
	today := c.now().UTC().Format("2006-01-02")
	for d := range c.panelSalts {
		if d < today {
			delete(c.panelSalts, d)
		}
	}
	c.saltCache.Store(nil)
}

func (c *edgeTrafficCollector) salt(now time.Time) []byte {
	return c.cachedSalt(now).salt
}

func (c *edgeTrafficCollector) cachedSalt(now time.Time) *cachedDailySalt {
	dayNum := utcDayNumber(now)
	if cs := c.saltCache.Load(); cs != nil && cs.dayNum == dayNum {
		return cs
	}
	day := now.UTC().Format("2006-01-02")
	c.saltMu.RLock()
	if salt := c.panelSalts[day]; len(salt) >= 16 {
		cs := newCachedDailySalt(dayNum, salt)
		c.saltCache.Store(cs)
		c.saltMu.RUnlock()
		return cs
	}
	if c.localDay == day && len(c.localSalt) >= 16 {
		cs := newCachedDailySalt(dayNum, c.localSalt)
		c.saltCache.Store(cs)
		c.saltMu.RUnlock()
		return cs
	}
	c.saltMu.RUnlock()

	c.saltMu.Lock()
	defer c.saltMu.Unlock()
	if salt := c.panelSalts[day]; len(salt) >= 16 {
		cs := newCachedDailySalt(dayNum, salt)
		c.saltCache.Store(cs)
		return cs
	}
	if c.localDay != day || len(c.localSalt) < 16 {
		buf := make([]byte, 32)
		_, _ = rand.Read(buf)
		c.localDay = day
		c.localSalt = buf
	}
	cs := newCachedDailySalt(dayNum, c.localSalt)
	c.saltCache.Store(cs)
	return cs
}

func (c *edgeTrafficCollector) record(
	orgID, svcID, envID, host, method, rawPath, cleanPath, referer, clientIP, contentType string,
	hdrs trafficRequestHeaders,
	status int,
	respBytes int64,
	selfHosts ...map[string]struct{},
) {
	c.recordWithMeta(orgID, svcID, envID, host, method, rawPath, cleanPath, referer, clientIP, contentType, hdrs, status, respBytes, "", 0, selfHosts...)
}

func trafficClassString(cls trafficClass, isProbe bool) string {
	if isProbe {
		return "probe"
	}
	switch cls {
	case classPage:
		return "page"
	case classAPI:
		return "api"
	case classBot:
		return "bot"
	case classMonitor:
		return "monitor"
	case classPrefetch:
		return "prefetch"
	case classAsset:
		return "asset"
	default:
		return "other"
	}
}

func (c *edgeTrafficCollector) recordWithMeta(
	orgID, svcID, envID, host, method, rawPath, cleanPath, referer, clientIP, contentType string,
	hdrs trafficRequestHeaders,
	status int,
	respBytes int64,
	requestID string,
	durationUS int64,
	selfHosts ...map[string]struct{},
) {
	var addr netip.Addr
	if clientIP != "" {
		if a, err := netip.ParseAddr(strings.TrimSpace(clientIP)); err == nil {
			addr = a
			clientIP = ""
		}
	}
	c.recordWithAddr(orgID, svcID, envID, host, method, rawPath, cleanPath, referer, addr, clientIP, contentType, hdrs, status, respBytes, requestID, durationUS, selfHosts...)
}

func (c *edgeTrafficCollector) recordWithAddr(
	orgID, svcID, envID, host, method, rawPath, cleanPath, referer string,
	clientAddr netip.Addr,
	fallbackIP, contentType string,
	hdrs trafficRequestHeaders,
	status int,
	respBytes int64,
	requestID string,
	durationUS int64,
	selfHosts ...map[string]struct{},
) {
	if orgID == "" || svcID == "" || envID == "" {
		return
	}
	if respBytes < 0 {
		respBytes = 0
	}
	if durationUS < 0 {
		durationUS = 0
	}
	if cleanPath == "" {
		cleanPath = sanitizeTrafficPath(rawPath)
	}
	lowerPath := strings.ToLower(cleanPath)

	// Only 4xx responses matching probe rules are quarantined as scanner probes,
	// so legitimate PHP/WordPress apps returning 2xx/3xx/5xx are counted normally.
	isProbe := status >= 400 && status < 500 && isProbePath(rawPath, lowerPath)

	now := c.now().UTC()
	hourUnix := now.Truncate(time.Hour).Unix()
	key := trafficKey{orgID: orgID, svcID: svcID, envID: envID, hourUnix: hourUnix}
	hasVisitorIdentity := clientAddr.IsValid() || fallbackIP != "" || hdrs.userAgent != ""

	// Run all pure request classification, referrer parsing, route normalization, and visitor
	// hashing outside the shard lock so concurrent requests never contend on pure CPU work.
	var (
		cls            trafficClass
		statusKey      string
		isBroken       bool
		isPageView     bool
		routeKey       string
		ref            string
		hasVisitorHash bool
		visitorHash    uint64
	)
	if !isProbe {
		if status >= 100 && status <= 599 {
			statusKey = strconv.Itoa(status)
		}
		var selfHostSet map[string]struct{}
		if len(selfHosts) > 0 {
			selfHostSet = selfHosts[0]
		}
		var cachedRef string
		var refComputed bool
		getRef := func() string {
			if !refComputed {
				cachedRef = extractReferrerHost(referer, host, selfHostSet)
				refComputed = true
			}
			return cachedRef
		}
		cls = classifyTrafficRequest(lowerPath, method, contentType, hdrs, func() bool {
			return getRef() != "(direct)"
		})
		switch cls {
		case classAPI, classBot, classMonitor, classPrefetch, classAsset:
			// Handled under lock without route/referrer/HLL work.
		default:
			if status == http.StatusNotFound && (method == http.MethodGet || method == http.MethodHead) {
				isBroken = true
			} else if cls == classPage && method == http.MethodGet &&
				status >= 200 && status < 300 &&
				status != http.StatusNoContent && status != http.StatusResetContent {
				isPageView = true
				routeKey = core.NormalizeTrafficRoute(cleanPath)
				ref = getRef()
				if hasVisitorIdentity {
					visitorHash = hashVisitorAddrWithSalt(c.cachedSalt(now), clientAddr, fallbackIP, hdrs.userAgent)
					hasVisitorHash = true
				}
			}
		}
	}

	// Emit 100% full-fidelity raw event to lock-free micro-batch Parquet ingestor when enabled.
	if sinkPtr := c.rawSink.Load(); sinkPtr != nil {
		evRoute := routeKey
		if evRoute == "" {
			evRoute = core.NormalizeTrafficRoute(cleanPath)
		}
		var vhHex string
		if hasVisitorHash {
			var vhBuf [8]byte
			binary.BigEndian.PutUint64(vhBuf[:], visitorHash)
			vhHex = hex.EncodeToString(vhBuf[:])
		} else if hasVisitorIdentity {
			var vhBuf [8]byte
			binary.BigEndian.PutUint64(vhBuf[:], hashVisitorAddrWithSalt(c.cachedSalt(now), clientAddr, fallbackIP, hdrs.userAgent))
			vhHex = hex.EncodeToString(vhBuf[:])
		}
		(*sinkPtr)(core.EdgeTrafficEvent{
			OrgID:         orgID,
			ServiceID:     svcID,
			EnvironmentID: envID,
			AtNS:          now.UnixNano(),
			RequestID:     requestID,
			Host:          truncateUTF8(host, maxTrafficHostLen),
			Method:        methodName(method),
			Path:          truncateUTF8(cleanPath, maxTrafficPathLen),
			RouteKey:      truncateUTF8(evRoute, maxTrafficPathLen),
			Status:        int32(status),
			Bytes:         respBytes,
			DurationUS:    durationUS,
			TrafficClass:  trafficClassString(cls, isProbe),
			ReferrerHost:  strings.Clone(truncateUTF8(ref, maxTrafficHostLen)),
			VisitorHash:   vhHex,
		})
	}

	prec := c.precision()
	sh := &c.shards[trafficShardIndex(orgID, svcID, envID)]
	sh.mu.Lock()
	defer sh.mu.Unlock()

	b := sh.buckets[key]
	if b == nil {
		if len(sh.buckets) >= maxTrafficBucketsPerShard {
			return
		}
		b = &trafficBucket{}
		sh.buckets[key] = b
	}

	if isProbe {
		b.probeRequests++
		incBoundedMap(&b.probesMap, &b.probesOther, cleanPath, 1, maxTrackedProbesPerWin)
		return
	}

	b.requests++
	b.bytes += uint64(respBytes)
	switch {
	case status >= 200 && status < 300:
		b.status2xx++
	case status >= 300 && status < 400:
		b.status3xx++
	case status >= 400 && status < 500:
		b.status4xx++
	case status >= 500 && status < 600:
		b.status5xx++
		b.errors++
	}
	if statusKey != "" {
		incBoundedMap(&b.codesMap, &b.codesOther, statusKey, 1, maxTrackedCodesPerWin)
	}

	switch cls {
	case classAPI:
		b.apiRequests++
		return
	case classBot:
		b.botRequests++
		return
	case classMonitor:
		b.monitorRequests++
		return
	case classPrefetch:
		b.prefetchRequests++
		return
	case classAsset:
		b.assetRequests++
		b.assetBytes += uint64(respBytes)
		incBoundedAsset(&b.assetsMap, &b.assetsOtherReqs, &b.assetsOtherBytes, cleanPath, 1, uint64(respBytes), maxTrackedAssetsPerWin)
		return
	}

	// Broken links keep raw normalized paths (not route-normalized) so one-click redirects work.
	if isBroken {
		incBoundedMap(&b.brokenMap, &b.brokenOther, cleanPath, 1, maxTrackedBrokenPerWin)
		return
	}

	// Page views and unique visitors count ONLY 2xx (excluding 204/205) GET responses of class page.
	if isPageView {
		b.pages++
		incBoundedMap(&b.pagesMap, &b.pagesOther, routeKey, 1, maxTrackedPagesPerWin)
		incBoundedMap(&b.referrersMap, &b.referrersOther, ref, 1, maxTrackedReferrersPerWin)
		if hasVisitorHash {
			b.hll = core.AddHLLWithPrecision(b.hll, visitorHash, prec)
		}
	}
}

// drain extracts up to maxDrainTrafficBuckets oldest traffic deltas per tick so a single
// Heartbeat cannot exceed the panel's gRPC MaxRecvMsgSize after prolonged panel outages.
func (c *edgeTrafficCollector) drain() []*agentpb.EdgeTrafficDelta {
	type shardSnap struct {
		idx     int
		buckets map[trafficKey]*trafficBucket
	}
	var total int
	snaps := make([]shardSnap, 0, trafficShardCount)
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		n := len(sh.buckets)
		if n > 0 {
			snaps = append(snaps, shardSnap{idx: i, buckets: sh.buckets})
			sh.buckets = map[trafficKey]*trafficBucket{}
			total += n
		}
		sh.mu.Unlock()
	}
	if total == 0 {
		return nil
	}

	all := make(map[trafficKey]*trafficBucket, total)
	for _, sn := range snaps {
		for k, b := range sn.buckets {
			all[k] = b
		}
	}

	var snap map[trafficKey]*trafficBucket
	if len(all) <= maxDrainTrafficBuckets {
		snap = all
	} else {
		keys := make([]trafficKey, 0, len(all))
		for k := range all {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].hourUnix != keys[j].hourUnix {
				return keys[i].hourUnix < keys[j].hourUnix
			}
			if keys[i].orgID != keys[j].orgID {
				return keys[i].orgID < keys[j].orgID
			}
			if keys[i].svcID != keys[j].svcID {
				return keys[i].svcID < keys[j].svcID
			}
			return keys[i].envID < keys[j].envID
		})
		snap = make(map[trafficKey]*trafficBucket, maxDrainTrafficBuckets)
		for _, k := range keys[:maxDrainTrafficBuckets] {
			snap[k] = all[k]
			delete(all, k)
		}
		// Put undrained buckets back into their owning shards cleanly.
		for k, b := range all {
			sh := &c.shards[trafficShardIndex(k.orgID, k.svcID, k.envID)]
			sh.mu.Lock()
			if cur, exists := sh.buckets[k]; exists {
				mergeLocalBucket(cur, b)
			} else if len(sh.buckets) < maxTrafficBucketsPerShard {
				sh.buckets[k] = b
			}
			sh.mu.Unlock()
		}
	}

	out := make([]*agentpb.EdgeTrafficDelta, 0, len(snap))
	for k, b := range snap {
		topPages, pagesOther := topProtoCounts(b.pagesMap, b.pagesOther, core.EdgeTrafficMaxPages)
		broken, brokenOther := topProtoCounts(b.brokenMap, b.brokenOther, core.EdgeTrafficMaxBroken)
		refs, refsOther := topProtoCounts(b.referrersMap, b.referrersOther, core.EdgeTrafficMaxReferrers)
		codes, codesOther := topProtoCounts(b.codesMap, b.codesOther, core.EdgeTrafficMaxCodes)
		probes, probesOther := topProtoCounts(b.probesMap, b.probesOther, core.EdgeTrafficMaxProbes)
		assets, assetsOtherReqs, assetsOtherBytes := topProtoAssets(b.assetsMap, b.assetsOtherReqs, b.assetsOtherBytes, core.EdgeTrafficMaxAssets)

		out = append(out, &agentpb.EdgeTrafficDelta{
			OrgId:                  k.orgID,
			ServiceId:              k.svcID,
			EnvironmentId:          k.envID,
			HourUnix:               k.hourUnix,
			Requests:               b.requests,
			Pages:                  b.pages,
			Errors:                 b.errors,
			Bytes:                  b.bytes,
			Status_2Xx:             b.status2xx,
			Status_3Xx:             b.status3xx,
			Status_4Xx:             b.status4xx,
			Status_5Xx:             b.status5xx,
			ApiRequests:            b.apiRequests,
			BotRequests:            b.botRequests,
			MonitorRequests:        b.monitorRequests,
			PrefetchRequests:       b.prefetchRequests,
			AssetRequests:          b.assetRequests,
			AssetBytes:             b.assetBytes,
			ProbeRequests:          b.probeRequests,
			VisitorHll:             b.hll,
			TopPages:               topPages,
			TopPagesOther:          pagesOther,
			BrokenLinks:            broken,
			BrokenLinksOther:       brokenOther,
			TopReferrers:           refs,
			TopReferrersOther:      refsOther,
			StatusCodes:            codes,
			StatusCodesOther:       codesOther,
			TopProbes:              probes,
			TopProbesOther:         probesOther,
			TopAssets:              assets,
			TopAssetsOtherRequests: assetsOtherReqs,
			TopAssetsOtherBytes:    assetsOtherBytes,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].OrgId != out[j].OrgId {
			return out[i].OrgId < out[j].OrgId
		}
		if out[i].ServiceId != out[j].ServiceId {
			return out[i].ServiceId < out[j].ServiceId
		}
		if out[i].EnvironmentId != out[j].EnvironmentId {
			return out[i].EnvironmentId < out[j].EnvironmentId
		}
		return out[i].HourUnix < out[j].HourUnix
	})
	return out
}

func mergeLocalBucket(dst, src *trafficBucket) {
	dst.requests += src.requests
	dst.pages += src.pages
	dst.errors += src.errors
	dst.bytes += src.bytes
	dst.status2xx += src.status2xx
	dst.status3xx += src.status3xx
	dst.status4xx += src.status4xx
	dst.status5xx += src.status5xx
	dst.apiRequests += src.apiRequests
	dst.botRequests += src.botRequests
	dst.monitorRequests += src.monitorRequests
	dst.prefetchRequests += src.prefetchRequests
	dst.assetRequests += src.assetRequests
	dst.assetBytes += src.assetBytes
	dst.probeRequests += src.probeRequests
	dst.hll = core.MergeHLL(dst.hll, src.hll)
	dst.pagesOther += src.pagesOther
	dst.brokenOther += src.brokenOther
	dst.referrersOther += src.referrersOther
	dst.codesOther += src.codesOther
	dst.probesOther += src.probesOther
	dst.assetsOtherReqs += src.assetsOtherReqs
	dst.assetsOtherBytes += src.assetsOtherBytes
	for k, v := range src.pagesMap {
		incBoundedMap(&dst.pagesMap, &dst.pagesOther, k, v, maxTrackedPagesPerWin)
	}
	for k, v := range src.brokenMap {
		incBoundedMap(&dst.brokenMap, &dst.brokenOther, k, v, maxTrackedBrokenPerWin)
	}
	for k, v := range src.referrersMap {
		incBoundedMap(&dst.referrersMap, &dst.referrersOther, k, v, maxTrackedReferrersPerWin)
	}
	for k, v := range src.codesMap {
		incBoundedMap(&dst.codesMap, &dst.codesOther, k, v, maxTrackedCodesPerWin)
	}
	for k, v := range src.probesMap {
		incBoundedMap(&dst.probesMap, &dst.probesOther, k, v, maxTrackedProbesPerWin)
	}
	for k, v := range src.assetsMap {
		incBoundedAsset(&dst.assetsMap, &dst.assetsOtherReqs, &dst.assetsOtherBytes, k, v.requests, v.bytes, maxTrackedAssetsPerWin)
	}
}

// requeue folds unsent deltas back into the collector if a heartbeat send is cancelled.
func (c *edgeTrafficCollector) requeue(deltas []*agentpb.EdgeTrafficDelta) {
	if len(deltas) == 0 {
		return
	}
	for _, d := range deltas {
		if d == nil || d.GetOrgId() == "" || d.GetServiceId() == "" || d.GetEnvironmentId() == "" {
			continue
		}
		k := trafficKey{orgID: d.GetOrgId(), svcID: d.GetServiceId(), envID: d.GetEnvironmentId(), hourUnix: d.GetHourUnix()}
		sh := &c.shards[trafficShardIndex(k.orgID, k.svcID, k.envID)]
		sh.mu.Lock()
		b := sh.buckets[k]
		if b == nil {
			if len(sh.buckets) >= maxTrafficBucketsPerShard {
				sh.mu.Unlock()
				continue
			}
			b = &trafficBucket{}
			sh.buckets[k] = b
		}
		b.requests += d.GetRequests()
		b.pages += d.GetPages()
		b.errors += d.GetErrors()
		b.bytes += d.GetBytes()
		b.status2xx += d.GetStatus_2Xx()
		b.status3xx += d.GetStatus_3Xx()
		b.status4xx += d.GetStatus_4Xx()
		b.status5xx += d.GetStatus_5Xx()
		b.apiRequests += d.GetApiRequests()
		b.botRequests += d.GetBotRequests()
		b.monitorRequests += d.GetMonitorRequests()
		b.prefetchRequests += d.GetPrefetchRequests()
		b.assetRequests += d.GetAssetRequests()
		b.assetBytes += d.GetAssetBytes()
		b.probeRequests += d.GetProbeRequests()
		b.hll = core.MergeHLL(b.hll, d.GetVisitorHll())
		b.pagesOther += d.GetTopPagesOther()
		b.brokenOther += d.GetBrokenLinksOther()
		b.referrersOther += d.GetTopReferrersOther()
		b.codesOther += d.GetStatusCodesOther()
		b.probesOther += d.GetTopProbesOther()
		b.assetsOtherReqs += d.GetTopAssetsOtherRequests()
		b.assetsOtherBytes += d.GetTopAssetsOtherBytes()
		for _, it := range d.GetTopPages() {
			incBoundedMap(&b.pagesMap, &b.pagesOther, it.GetKey(), it.GetCount(), maxTrackedPagesPerWin)
		}
		for _, it := range d.GetBrokenLinks() {
			incBoundedMap(&b.brokenMap, &b.brokenOther, it.GetKey(), it.GetCount(), maxTrackedBrokenPerWin)
		}
		for _, it := range d.GetTopReferrers() {
			incBoundedMap(&b.referrersMap, &b.referrersOther, it.GetKey(), it.GetCount(), maxTrackedReferrersPerWin)
		}
		for _, it := range d.GetStatusCodes() {
			incBoundedMap(&b.codesMap, &b.codesOther, it.GetKey(), it.GetCount(), maxTrackedCodesPerWin)
		}
		for _, it := range d.GetTopProbes() {
			incBoundedMap(&b.probesMap, &b.probesOther, it.GetKey(), it.GetCount(), maxTrackedProbesPerWin)
		}
		for _, it := range d.GetTopAssets() {
			incBoundedAsset(&b.assetsMap, &b.assetsOtherReqs, &b.assetsOtherBytes, it.GetPath(), it.GetRequests(), it.GetBytes(), maxTrackedAssetsPerWin)
		}
		sh.mu.Unlock()
	}
}

func hashVisitor(salt []byte, clientIP, userAgent string) uint64 {
	var addr netip.Addr
	if clientIP != "" {
		if a, err := netip.ParseAddr(strings.TrimSpace(clientIP)); err == nil {
			addr = a
			clientIP = ""
		}
	}
	return hashVisitorAddr(salt, addr, clientIP, userAgent)
}

// hashVisitorAddrWithSalt computes HMAC-SHA256(cs.salt, normIP + "\x00" + ua[:256]) using
// the cached ipad/opad SHA-256 mid-states and a pooled hash.Hash (0 allocations, 2 fewer
// compression blocks per 2xx page view). Output is bit-identical to hashVisitorAddr.
func hashVisitorAddrWithSalt(cs *cachedDailySalt, addr netip.Addr, fallbackIP, userAgent string) uint64 {
	if cs == nil || len(cs.ipadState) == 0 || len(cs.opadState) == 0 {
		var salt []byte
		if cs != nil {
			salt = cs.salt
		}
		return hashVisitorAddr(salt, addr, fallbackIP, userAgent)
	}
	var msgBuf [64 + 1 + 256]byte
	n := 0
	if addr.IsValid() {
		addr = addr.Unmap()
		if addr.Is6() {
			addr = netip.PrefixFrom(addr, 64).Masked().Addr()
		}
		n = len(addr.AppendTo(msgBuf[:0]))
	} else if fallbackIP != "" {
		norm := core.NormalizeVisitorIP(fallbackIP)
		if len(norm) <= 64 {
			n = copy(msgBuf[:], norm)
		} else {
			return hashVisitorAddr(cs.salt, addr, fallbackIP, userAgent)
		}
	}
	msgBuf[n] = 0
	n++
	if len(userAgent) > 256 {
		userAgent = userAgent[:256]
	}
	n += copy(msgBuf[n:], userAgent)

	h := sha256Pool.Get().(hash.Hash)
	_ = h.(encoding.BinaryUnmarshaler).UnmarshalBinary(cs.ipadState)
	_, _ = h.Write(msgBuf[:n])
	var innerSum [sha256.Size]byte
	h.Sum(innerSum[:0])

	_ = h.(encoding.BinaryUnmarshaler).UnmarshalBinary(cs.opadState)
	_, _ = h.Write(innerSum[:])
	var outSum [sha256.Size]byte
	h.Sum(outSum[:0])
	sha256Pool.Put(h)
	return binary.BigEndian.Uint64(outSum[:8])
}

// hashVisitorAddr hashes the normalized visitor IP directly from netip.Addr (avoiding the
// Addr -> string -> ParseAddr round-trip while producing bit-identical output to
// core.NormalizeVisitorIP).
func hashVisitorAddr(salt []byte, addr netip.Addr, fallbackIP, userAgent string) uint64 {
	mac := hmac.New(sha256.New, salt)
	if addr.IsValid() {
		addr = addr.Unmap()
		if addr.Is6() {
			addr = netip.PrefixFrom(addr, 64).Masked().Addr()
		}
		var ipBuf [64]byte
		_, _ = mac.Write(addr.AppendTo(ipBuf[:0]))
	} else if fallbackIP != "" {
		_, _ = mac.Write([]byte(core.NormalizeVisitorIP(fallbackIP)))
	}
	_, _ = mac.Write([]byte{0})
	if len(userAgent) > 256 {
		userAgent = userAgent[:256]
	}
	_, _ = mac.Write([]byte(userAgent))
	var sumBuf [sha256.Size]byte
	sum := mac.Sum(sumBuf[:0])
	return binary.BigEndian.Uint64(sum[:8])
}

func sanitizeTrafficUTF8(s string) string {
	if s == "" {
		return ""
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f {
			if b.Len() == 0 {
				b.Grow(len(s))
				b.WriteString(s[:i])
			}
			b.WriteString("\uFFFD")
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(c)
		}
	}
	if b.Len() > 0 {
		return b.String()
	}
	return s
}

// methodName is a request's method on its own. net/http's is a slice of the request line, so even
// "GET" would keep the URL behind it for as long as the method is kept.
func methodName(m string) string {
	for _, known := range [...]string{http.MethodGet, http.MethodPost, http.MethodHead, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
		if m == known {
			return known
		}
	}
	return strings.Clone(truncateUTF8(m, 16))
}

func sanitizeTrafficPath(raw string) string {
	if raw == "" {
		return "/"
	}
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		raw = raw[:i]
	}
	raw = sanitizeTrafficUTF8(raw)
	if raw == "" {
		return "/"
	}
	if !strings.HasPrefix(raw, "/") {
		raw = "/" + raw
	}
	out := core.NormalizeEdgeRedirectPath(raw)
	if out == "" {
		return "/"
	}
	return truncateUTF8(out, maxTrafficPathLen)
}

func extractReferrerHost(referer, currentHost string, selfHosts map[string]struct{}) string {
	h := core.ExtractReferrerHost(referer, currentHost, selfHosts)
	if h == "(direct)" {
		return h
	}
	return truncateUTF8(h, maxTrafficHostLen)
}

func incBoundedMap(m *map[string]uint64, other *uint64, key string, delta uint64, limit int) {
	if key == "" || delta == 0 {
		return
	}
	if *m == nil {
		*m = map[string]uint64{}
	}
	if _, exists := (*m)[key]; !exists {
		if len(*m) >= limit {
			*other += delta
			return
		}
		key = strings.Clone(key) // it may be a slice of a long URL or header
	}
	(*m)[key] += delta
}

func incBoundedAsset(m *map[string]*trafficAssetStat, otherReqs, otherBytes *uint64, key string, reqs, bytes uint64, limit int) {
	if key == "" || (reqs == 0 && bytes == 0) {
		return
	}
	if *m == nil {
		*m = map[string]*trafficAssetStat{}
	}
	st := (*m)[key]
	if st == nil {
		if len(*m) >= limit {
			*otherReqs += reqs
			*otherBytes += bytes
			return
		}
		st = &trafficAssetStat{}
		(*m)[strings.Clone(key)] = st
	}
	st.requests += reqs
	st.bytes += bytes
}

func topProtoCounts(m map[string]uint64, other uint64, limit int) ([]*agentpb.EdgeTrafficCount, uint64) {
	if len(m) == 0 {
		return nil, other
	}
	clean := make(map[string]uint64, len(m))
	for k, v := range m {
		if v == 0 {
			continue
		}
		k = sanitizeTrafficUTF8(k)
		if k == "" {
			continue
		}
		clean[k] += v
	}
	out := make([]*agentpb.EdgeTrafficCount, 0, len(clean))
	for k, v := range clean {
		out = append(out, &agentpb.EdgeTrafficCount{Key: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Key < out[j].Key
	})
	if limit > 0 && len(out) > limit {
		for _, dropped := range out[limit:] {
			other += dropped.Count
		}
		out = out[:limit]
	}
	return out, other
}

func topProtoAssets(m map[string]*trafficAssetStat, otherReqs, otherBytes uint64, limit int) ([]*agentpb.EdgeTrafficAsset, uint64, uint64) {
	if len(m) == 0 {
		return nil, otherReqs, otherBytes
	}
	clean := make(map[string]*trafficAssetStat, len(m))
	for k, v := range m {
		if v == nil || (v.requests == 0 && v.bytes == 0) {
			continue
		}
		k = sanitizeTrafficUTF8(k)
		if k == "" {
			continue
		}
		st := clean[k]
		if st == nil {
			st = &trafficAssetStat{}
			clean[k] = st
		}
		st.requests += v.requests
		st.bytes += v.bytes
	}
	out := make([]*agentpb.EdgeTrafficAsset, 0, len(clean))
	for k, v := range clean {
		out = append(out, &agentpb.EdgeTrafficAsset{Path: k, Requests: v.requests, Bytes: v.bytes})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		if out[i].Bytes != out[j].Bytes {
			return out[i].Bytes > out[j].Bytes
		}
		return out[i].Path < out[j].Path
	})
	if limit > 0 && len(out) > limit {
		for _, dropped := range out[limit:] {
			otherReqs += dropped.Requests
			otherBytes += dropped.Bytes
		}
		out = out[:limit]
	}
	return out, otherReqs, otherBytes
}

// trafficResponseWriter captures the final HTTP status code, initial Content-Type header,
// and response body byte count while preserving Flush, Hijack, and Unwrap semantics.
type trafficResponseWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	contentType string
	capturedCT  bool
}

func (w *trafficResponseWriter) captureContentType() {
	if !w.capturedCT {
		w.contentType = w.Header().Get("Content-Type")
		w.capturedCT = true
	}
}

func (w *trafficResponseWriter) WriteHeader(code int) {
	if w.status == 0 && (code < 100 || code >= 200 || code == http.StatusSwitchingProtocols) {
		w.status = code
		w.captureContentType()
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *trafficResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
		w.captureContentType()
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *trafficResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *trafficResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("edge: response writer does not support hijacking")
	}
	if w.status == 0 {
		w.status = http.StatusSwitchingProtocols
		w.captureContentType()
	}
	return hj.Hijack()
}

func (w *trafficResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (s *Server) startEdgeTraffic(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, host, rid string) (http.ResponseWriter, func()) {
	if s.traffic == nil || e == nil || e.storage != nil || e.cfg.GetWake() {
		return w, func() {}
	}
	orgID := e.cfg.GetOrgId()
	svcID := e.cfg.GetServiceId()
	envID := e.cfg.GetEnvId()
	if orgID == "" || svcID == "" || envID == "" {
		return w, func() {}
	}
	started := time.Now()
	var selfHosts map[string]struct{}
	if t != nil {
		selfHosts = t.serviceHosts[serviceHostKey{orgID: orgID, serviceID: svcID}]
	}
	tw := &trafficResponseWriter{ResponseWriter: w}
	method := r.Method
	rawPath := r.URL.RawPath
	if rawPath == "" {
		rawPath = r.URL.Path
	}
	cleanPath := sanitizeTrafficPath(r.URL.Path)
	var clientAddr netip.Addr
	var cloudflare bool
	if addr, cf, ok := s.clientIP(r, e); ok {
		clientAddr = addr
		cloudflare = cf
	}
	referer := headerFirst(r.Header, "Referer")
	hdrs := trafficRequestHeaders{
		userAgent:                 headerFirst(r.Header, "User-Agent"),
		secFetchDest:              headerFirst(r.Header, "Sec-Fetch-Dest"),
		secFetchMode:              headerFirst(r.Header, "Sec-Fetch-Mode"),
		secFetchSite:              headerFirst(r.Header, "Sec-Fetch-Site"),
		secCHUA:                   headerFirst(r.Header, "Sec-Ch-Ua"),
		secPurpose:                headerFirst(r.Header, "Sec-Purpose"),
		purpose:                   headerFirst(r.Header, "Purpose"),
		xMoz:                      headerFirst(r.Header, "X-Moz"),
		nextRouterPrefetch:        headerFirst(r.Header, "Next-Router-Prefetch"),
		nextRouterSegmentPrefetch: headerFirst(r.Header, "Next-Router-Segment-Prefetch"),
		rsc:                       headerFirst(r.Header, "Rsc"),
		accept:                    headerFirst(r.Header, "Accept"),
		acceptLanguage:            headerFirst(r.Header, "Accept-Language"),
		xRequestedWith:            headerFirst(r.Header, "X-Requested-With"),
		isHTTPS:                   trafficClientHTTPS(r, cloudflare),
	}
	reqCtx := r.Context()

	return tw, func() {
		status := tw.status
		if status == 0 {
			if reqCtx.Err() != nil {
				status = 499
			} else {
				status = http.StatusOK
			}
		}
		ct := tw.contentType
		if ct == "" {
			ct = tw.Header().Get("Content-Type")
		}
		durUS := time.Since(started).Microseconds()
		s.traffic.recordWithAddr(orgID, svcID, envID, host, method, rawPath, cleanPath, referer, clientAddr, "", ct, hdrs, status, tw.bytes, rid, durUS, selfHosts)
	}
}

// DrainTrafficDeltas extracts accumulated privacy-preserving hourly edge traffic deltas for Heartbeat.
func (s *Server) DrainTrafficDeltas() []*agentpb.EdgeTrafficDelta {
	if s.traffic == nil {
		return nil
	}
	return s.traffic.drain()
}

// RequeueTrafficDeltas restores unsent deltas if a heartbeat stream is interrupted before delivery.
func (s *Server) RequeueTrafficDeltas(deltas []*agentpb.EdgeTrafficDelta) {
	if s.traffic == nil {
		return
	}
	s.traffic.requeue(deltas)
}

// headerFirst reads the first value of an already-canonical HTTP header key without invoking
// textproto.CanonicalMIMEHeaderKey.
func headerFirst(h http.Header, canonicalKey string) string {
	if v := h[canonicalKey]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// trafficClientHTTPS reports whether the visitor connected over HTTPS for Fetch Metadata
// classification. When the request arrived from a verified Cloudflare peer, CF-Visitor's
// scheme takes precedence so plain-HTTP visitors proxied over Cloudflare Full SSL are not
// misclassified as missing HTTPS Fetch Metadata. For X-Forwarded-Proto chains, the rightmost
// hop (written by the proxy closest to Edge) is inspected.
func trafficClientHTTPS(r *http.Request, cloudflare bool) bool {
	if cloudflare {
		if v := r.Header["Cf-Visitor"]; len(v) == 1 && len(v[0]) > 0 && len(v[0]) <= 128 {
			raw := v[0]
			switch raw {
			case `{"scheme":"https"}`:
				return true
			case `{"scheme":"http"}`:
				return false
			}
			var cfv struct {
				Scheme string `json:"scheme"`
			}
			if json.Unmarshal([]byte(raw), &cfv) == nil && cfv.Scheme != "" {
				return strings.EqualFold(cfv.Scheme, "https")
			}
		}
	}
	if r.TLS != nil {
		return true
	}
	vals := r.Header["X-Forwarded-Proto"]
	if len(vals) == 0 {
		return false
	}
	tok := strings.TrimSpace(lastHop(vals[len(vals)-1]))
	return strings.EqualFold(tok, "https")
}
