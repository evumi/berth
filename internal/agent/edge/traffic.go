package edge

import (
	"bufio"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	maxTrafficBuckets         = 2048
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

// edgeTrafficCollector aggregates privacy-preserving per-hour HTTP traffic deltas in memory
// until drained on the agent heartbeat. No IP addresses, cookies, or query strings are stored.
type edgeTrafficCollector struct {
	now func() time.Time

	saltMu     sync.RWMutex
	panelSalts map[string][]byte // UTC YYYY-MM-DD -> 32-byte key (today + tomorrow, memory only)
	localDay   string
	localSalt  []byte

	mu      sync.Mutex
	buckets map[trafficKey]*trafficBucket
}

func newEdgeTrafficCollector(now func() time.Time) *edgeTrafficCollector {
	if now == nil {
		now = time.Now
	}
	return &edgeTrafficCollector{
		now:        now,
		panelSalts: map[string][]byte{},
		buckets:    map[trafficKey]*trafficBucket{},
	}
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
}

func (c *edgeTrafficCollector) salt(now time.Time) []byte {
	day := now.UTC().Format("2006-01-02")
	c.saltMu.RLock()
	if salt := c.panelSalts[day]; len(salt) >= 16 {
		c.saltMu.RUnlock()
		return salt
	}
	if c.localDay == day && len(c.localSalt) >= 16 {
		salt := c.localSalt
		c.saltMu.RUnlock()
		return salt
	}
	c.saltMu.RUnlock()

	c.saltMu.Lock()
	defer c.saltMu.Unlock()
	if salt := c.panelSalts[day]; len(salt) >= 16 {
		return salt
	}
	if c.localDay != day || len(c.localSalt) < 16 {
		buf := make([]byte, 32)
		_, _ = rand.Read(buf)
		c.localDay = day
		c.localSalt = buf
	}
	return c.localSalt
}

func (c *edgeTrafficCollector) record(
	orgID, svcID, envID, host, method, rawPath, cleanPath, referer, clientIP, contentType string,
	hdrs trafficRequestHeaders,
	status int,
	respBytes int64,
	selfHosts ...map[string]struct{},
) {
	if orgID == "" || svcID == "" || envID == "" {
		return
	}
	if respBytes < 0 {
		respBytes = 0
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

	// Run all pure request classification, referrer parsing, route normalization, and visitor
	// hashing outside c.mu so concurrent requests do not contend on the global bucket mutex.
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
				if clientIP != "" || hdrs.userAgent != "" {
					visitorHash = hashVisitor(c.salt(now), clientIP, hdrs.userAgent)
					hasVisitorHash = true
				}
			}
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	b := c.buckets[key]
	if b == nil {
		if len(c.buckets) >= maxTrafficBuckets {
			return
		}
		b = &trafficBucket{}
		c.buckets[key] = b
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
			b.hll = core.AddHLL(b.hll, visitorHash)
		}
	}
}

// drain extracts up to maxDrainTrafficBuckets oldest traffic deltas per tick so a single
// Heartbeat cannot exceed the panel's gRPC MaxRecvMsgSize after prolonged panel outages.
func (c *edgeTrafficCollector) drain() []*agentpb.EdgeTrafficDelta {
	c.mu.Lock()
	if len(c.buckets) == 0 {
		c.mu.Unlock()
		return nil
	}
	var snap map[trafficKey]*trafficBucket
	if len(c.buckets) <= maxDrainTrafficBuckets {
		snap = c.buckets
		c.buckets = map[trafficKey]*trafficBucket{}
	} else {
		keys := make([]trafficKey, 0, len(c.buckets))
		for k := range c.buckets {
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
			snap[k] = c.buckets[k]
			delete(c.buckets, k)
		}
	}
	c.mu.Unlock()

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

// requeue folds unsent deltas back into the collector if a heartbeat send is cancelled.
func (c *edgeTrafficCollector) requeue(deltas []*agentpb.EdgeTrafficDelta) {
	if len(deltas) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, d := range deltas {
		if d == nil || d.GetOrgId() == "" || d.GetServiceId() == "" || d.GetEnvironmentId() == "" {
			continue
		}
		k := trafficKey{orgID: d.GetOrgId(), svcID: d.GetServiceId(), envID: d.GetEnvironmentId(), hourUnix: d.GetHourUnix()}
		b := c.buckets[k]
		if b == nil {
			if len(c.buckets) >= maxTrafficBuckets {
				continue
			}
			b = &trafficBucket{}
			c.buckets[k] = b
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
	}
}

func hashVisitor(salt []byte, clientIP, userAgent string) uint64 {
	mac := hmac.New(sha256.New, salt)
	_, _ = mac.Write([]byte(core.NormalizeVisitorIP(clientIP)))
	_, _ = mac.Write([]byte{0})
	if len(userAgent) > 256 {
		userAgent = userAgent[:256]
	}
	_, _ = mac.Write([]byte(userAgent))
	sum := mac.Sum(nil)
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
	if _, exists := (*m)[key]; !exists && len(*m) >= limit {
		*other += delta
		return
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
		(*m)[key] = st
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

func (s *Server) startEdgeTraffic(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, host string) (http.ResponseWriter, func()) {
	if s.traffic == nil || e == nil || e.storage != nil || e.cfg.GetWake() {
		return w, func() {}
	}
	orgID := e.cfg.GetOrgId()
	svcID := e.cfg.GetServiceId()
	envID := e.cfg.GetEnvId()
	if orgID == "" || svcID == "" || envID == "" {
		return w, func() {}
	}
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
	var clientIP string
	var cloudflare bool
	if addr, cf, ok := s.clientIP(r, e); ok {
		clientIP = addr.String()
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
		s.traffic.record(orgID, svcID, envID, host, method, rawPath, cleanPath, referer, clientIP, ct, hdrs, status, tw.bytes, selfHosts)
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
			var cfv struct {
				Scheme string `json:"scheme"`
			}
			if json.Unmarshal([]byte(v[0]), &cfv) == nil && cfv.Scheme != "" {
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
