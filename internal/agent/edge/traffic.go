package edge

import (
	"bufio"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	maxTrafficBuckets         = 2048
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
	requests      uint64
	pages         uint64
	errors        uint64
	bytes         uint64
	status2xx     uint64
	status3xx     uint64
	status4xx     uint64
	status5xx     uint64
	assetRequests uint64
	assetBytes    uint64
	probeRequests uint64

	hll []byte

	pagesMap     map[string]uint64
	brokenMap    map[string]uint64
	referrersMap map[string]uint64
	codesMap     map[string]uint64
	probesMap    map[string]uint64
	assetsMap    map[string]*trafficAssetStat
}

// edgeTrafficCollector aggregates privacy-preserving per-hour HTTP traffic deltas in memory
// until drained on the agent heartbeat. No IP addresses, cookies, or query strings are stored.
type edgeTrafficCollector struct {
	now func() time.Time

	mu        sync.Mutex
	panelDay  string
	panelSalt []byte
	localDay  string
	localSalt []byte
	buckets   map[trafficKey]*trafficBucket
}

func newEdgeTrafficCollector(now func() time.Time) *edgeTrafficCollector {
	if now == nil {
		now = time.Now
	}
	return &edgeTrafficCollector{
		now:     now,
		buckets: map[trafficKey]*trafficBucket{},
	}
}

func (c *edgeTrafficCollector) setVisitorSalt(day string, salt []byte) {
	if day == "" || len(salt) < 16 {
		return
	}
	cp := append([]byte(nil), salt...)
	c.mu.Lock()
	c.panelDay = day
	c.panelSalt = cp
	c.mu.Unlock()
}

func (c *edgeTrafficCollector) saltLocked(now time.Time) []byte {
	day := now.UTC().Format("2006-01-02")
	if c.panelDay == day && len(c.panelSalt) >= 16 {
		return c.panelSalt
	}
	if c.localDay != day || len(c.localSalt) < 16 {
		buf := make([]byte, 32)
		_, _ = rand.Read(buf)
		c.localDay = day
		c.localSalt = buf
	}
	return c.localSalt
}

func (c *edgeTrafficCollector) record(orgID, svcID, envID, host, method, rawPath, referer, clientIP, userAgent string, status int, respBytes int64) {
	if orgID == "" || svcID == "" || envID == "" {
		return
	}
	if respBytes < 0 {
		respBytes = 0
	}
	cleanPath := sanitizeTrafficPath(rawPath)
	lowerPath := strings.ToLower(cleanPath)
	isProbe := isProbePath(lowerPath)
	isAsset := !isProbe && isAssetPath(lowerPath)

	now := c.now().UTC()
	hourUnix := now.Truncate(time.Hour).Unix()
	key := trafficKey{orgID: orgID, svcID: svcID, envID: envID, hourUnix: hourUnix}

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
		incBoundedMap(&b.probesMap, cleanPath, 1, maxTrackedProbesPerWin)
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
	if status >= 100 && status <= 599 {
		incBoundedMap(&b.codesMap, strconv.Itoa(status), 1, maxTrackedCodesPerWin)
	}

	if clientIP != "" || userAgent != "" {
		salt := c.saltLocked(now)
		b.hll = core.AddHLL(b.hll, hashVisitor(salt, clientIP, userAgent))
	}

	if isAsset {
		b.assetRequests++
		b.assetBytes += uint64(respBytes)
		incBoundedAsset(&b.assetsMap, cleanPath, 1, uint64(respBytes), maxTrackedAssetsPerWin)
		return
	}

	isNavMethod := method == http.MethodGet || method == http.MethodHead
	if status == http.StatusNotFound && isNavMethod {
		incBoundedMap(&b.brokenMap, cleanPath, 1, maxTrackedBrokenPerWin)
		return
	}
	if status >= 200 && status < 400 && isNavMethod {
		b.pages++
		incBoundedMap(&b.pagesMap, cleanPath, 1, maxTrackedPagesPerWin)
		ref := extractReferrerHost(referer, host)
		incBoundedMap(&b.referrersMap, ref, 1, maxTrackedReferrersPerWin)
	}
}

// drain returns all accumulated traffic deltas and resets the in-memory table.
func (c *edgeTrafficCollector) drain() []*agentpb.EdgeTrafficDelta {
	c.mu.Lock()
	if len(c.buckets) == 0 {
		c.mu.Unlock()
		return nil
	}
	snap := c.buckets
	c.buckets = map[trafficKey]*trafficBucket{}
	c.mu.Unlock()

	out := make([]*agentpb.EdgeTrafficDelta, 0, len(snap))
	for k, b := range snap {
		out = append(out, &agentpb.EdgeTrafficDelta{
			OrgId:         k.orgID,
			ServiceId:     k.svcID,
			EnvironmentId: k.envID,
			HourUnix:      k.hourUnix,
			Requests:      b.requests,
			Pages:         b.pages,
			Errors:        b.errors,
			Bytes:         b.bytes,
			Status_2Xx:    b.status2xx,
			Status_3Xx:    b.status3xx,
			Status_4Xx:    b.status4xx,
			Status_5Xx:    b.status5xx,
			AssetRequests: b.assetRequests,
			AssetBytes:    b.assetBytes,
			ProbeRequests: b.probeRequests,
			VisitorHll:    b.hll,
			TopPages:      topProtoCounts(b.pagesMap, core.EdgeTrafficMaxPages),
			BrokenLinks:   topProtoCounts(b.brokenMap, core.EdgeTrafficMaxBroken),
			TopReferrers:  topProtoCounts(b.referrersMap, core.EdgeTrafficMaxReferrers),
			StatusCodes:   topProtoCounts(b.codesMap, core.EdgeTrafficMaxCodes),
			TopProbes:     topProtoCounts(b.probesMap, core.EdgeTrafficMaxProbes),
			TopAssets:     topProtoAssets(b.assetsMap, core.EdgeTrafficMaxAssets),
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
		b.assetRequests += d.GetAssetRequests()
		b.assetBytes += d.GetAssetBytes()
		b.probeRequests += d.GetProbeRequests()
		b.hll = core.MergeHLL(b.hll, d.GetVisitorHll())
		for _, it := range d.GetTopPages() {
			incBoundedMap(&b.pagesMap, it.GetKey(), it.GetCount(), maxTrackedPagesPerWin)
		}
		for _, it := range d.GetBrokenLinks() {
			incBoundedMap(&b.brokenMap, it.GetKey(), it.GetCount(), maxTrackedBrokenPerWin)
		}
		for _, it := range d.GetTopReferrers() {
			incBoundedMap(&b.referrersMap, it.GetKey(), it.GetCount(), maxTrackedReferrersPerWin)
		}
		for _, it := range d.GetStatusCodes() {
			incBoundedMap(&b.codesMap, it.GetKey(), it.GetCount(), maxTrackedCodesPerWin)
		}
		for _, it := range d.GetTopProbes() {
			incBoundedMap(&b.probesMap, it.GetKey(), it.GetCount(), maxTrackedProbesPerWin)
		}
		for _, it := range d.GetTopAssets() {
			incBoundedAsset(&b.assetsMap, it.GetPath(), it.GetRequests(), it.GetBytes(), maxTrackedAssetsPerWin)
		}
	}
}

func hashVisitor(salt []byte, clientIP, userAgent string) uint64 {
	mac := hmac.New(sha256.New, salt)
	_, _ = mac.Write([]byte(clientIP))
	_, _ = mac.Write([]byte{0})
	// Cap User-Agent contribution to avoid hashing oversized headers.
	if len(userAgent) > 256 {
		userAgent = userAgent[:256]
	}
	_, _ = mac.Write([]byte(userAgent))
	sum := mac.Sum(nil)
	return binary.BigEndian.Uint64(sum[:8])
}

func sanitizeTrafficPath(raw string) string {
	if raw == "" {
		return "/"
	}
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		raw = raw[:i]
	}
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

func extractReferrerHost(referer, currentHost string) string {
	referer = strings.TrimSpace(referer)
	if referer == "" {
		return "(direct)"
	}
	u, err := url.Parse(referer)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "(direct)"
	}
	h := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if h == "" || strings.EqualFold(h, strings.TrimSuffix(currentHost, ".")) {
		return "(direct)"
	}
	return truncateUTF8(h, maxTrafficHostLen)
}

var probeExactOrPrefixes = []string{
	"/.env",
	"/.git",
	"/.svn",
	"/.hg",
	"/.htaccess",
	"/.htpasswd",
	"/.ds_store",
	"/.aws",
	"/.ssh",
	"/wp-login",
	"/wp-admin",
	"/wp-includes",
	"/wp-content",
	"/wp-config",
	"/wordpress",
	"/xmlrpc.php",
	"/wlwmanifest.xml",
	"/phpmyadmin",
	"/pma",
	"/myadmin",
	"/adminer",
	"/cgi-bin/",
	"/cgi-bin",
	"/actuator",
	"/vendor/phpunit",
	"/eval-stdin.php",
	"/solr/admin",
	"/boaform/",
	"/manager/html",
	"/server-status",
	"/server-info",
	"/debug/vars",
	"/autodiscover/",
}

var probeSubstrings = []string{
	"..",
	"\\",
	"%2e%2e",
	"etc/passwd",
	"win.ini",
	"boot.ini",
	"phpunit",
	"/.env",
	"/.git/",
}

var probeExtensions = map[string]bool{
	".php":   true,
	".phtml": true,
	".php5":  true,
	".asp":   true,
	".aspx":  true,
	".jsp":   true,
	".jspx":  true,
	".cgi":   true,
	".sql":   true,
	".swp":   true,
	".pem":   true,
	".key":   true,
	".env":   true,
}

func isProbePath(lowerPath string) bool {
	for _, p := range probeExactOrPrefixes {
		if lowerPath == p || strings.HasPrefix(lowerPath, p+"/") || strings.HasPrefix(lowerPath, p+".") {
			return true
		}
		if strings.HasSuffix(p, "/") && strings.HasPrefix(lowerPath, p) {
			return true
		}
	}
	for _, sub := range probeSubstrings {
		if strings.Contains(lowerPath, sub) {
			return true
		}
	}
	ext := strings.ToLower(path.Ext(lowerPath))
	return probeExtensions[ext]
}

var assetPrefixes = []string{
	"/_next/static/",
	"/_nuxt/",
	"/_astro/",
	"/assets/",
	"/static/",
	"/build/assets/",
}

var assetExactPaths = map[string]bool{
	"/favicon.ico":          true,
	"/favicon.svg":          true,
	"/favicon.png":          true,
	"/apple-touch-icon.png": true,
	"/robots.txt":           true,
	"/sitemap.xml":          true,
	"/manifest.json":        true,
	"/site.webmanifest":     true,
	"/sw.js":                true,
}

var assetExtensions = map[string]bool{
	".js":    true,
	".mjs":   true,
	".cjs":   true,
	".css":   true,
	".map":   true,
	".png":   true,
	".jpg":   true,
	".jpeg":  true,
	".gif":   true,
	".webp":  true,
	".avif":  true,
	".svg":   true,
	".ico":   true,
	".bmp":   true,
	".woff":  true,
	".woff2": true,
	".ttf":   true,
	".eot":   true,
	".otf":   true,
	".mp4":   true,
	".webm":  true,
	".ogg":   true,
	".mp3":   true,
	".wav":   true,
	".flac":  true,
	".wasm":  true,
}

func isAssetPath(lowerPath string) bool {
	if assetExactPaths[lowerPath] {
		return true
	}
	for _, p := range assetPrefixes {
		if strings.HasPrefix(lowerPath, p) {
			return true
		}
	}
	ext := strings.ToLower(path.Ext(lowerPath))
	return assetExtensions[ext]
}

func incBoundedMap(m *map[string]uint64, key string, delta uint64, limit int) {
	if key == "" || delta == 0 {
		return
	}
	if *m == nil {
		*m = map[string]uint64{}
	}
	if _, exists := (*m)[key]; !exists && len(*m) >= limit {
		return
	}
	(*m)[key] += delta
}

func incBoundedAsset(m *map[string]*trafficAssetStat, key string, reqs, bytes uint64, limit int) {
	if key == "" || (reqs == 0 && bytes == 0) {
		return
	}
	if *m == nil {
		*m = map[string]*trafficAssetStat{}
	}
	st := (*m)[key]
	if st == nil {
		if len(*m) >= limit {
			return
		}
		st = &trafficAssetStat{}
		(*m)[key] = st
	}
	st.requests += reqs
	st.bytes += bytes
}

func topProtoCounts(m map[string]uint64, limit int) []*agentpb.EdgeTrafficCount {
	if len(m) == 0 {
		return nil
	}
	out := make([]*agentpb.EdgeTrafficCount, 0, len(m))
	for k, v := range m {
		if v == 0 {
			continue
		}
		out = append(out, &agentpb.EdgeTrafficCount{Key: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Key < out[j].Key
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func topProtoAssets(m map[string]*trafficAssetStat, limit int) []*agentpb.EdgeTrafficAsset {
	if len(m) == 0 {
		return nil
	}
	out := make([]*agentpb.EdgeTrafficAsset, 0, len(m))
	for k, v := range m {
		if v == nil || (v.requests == 0 && v.bytes == 0) {
			continue
		}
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
		out = out[:limit]
	}
	return out
}

// trafficResponseWriter captures the final HTTP status code and response body byte count
// while preserving Flush, Hijack, and ResponseController Unwrap semantics.
type trafficResponseWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *trafficResponseWriter) WriteHeader(code int) {
	if w.status == 0 && (code < 100 || code >= 200 || code == http.StatusSwitchingProtocols) {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *trafficResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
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
	}
	return hj.Hijack()
}

func (w *trafficResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (s *Server) startEdgeTraffic(w http.ResponseWriter, r *http.Request, e *hostEntry, host string) (http.ResponseWriter, func()) {
	if s.traffic == nil || e == nil || e.storage != nil || e.cfg.GetWake() {
		return w, func() {}
	}
	orgID := e.cfg.GetOrgId()
	svcID := e.cfg.GetServiceId()
	envID := e.cfg.GetEnvId()
	if orgID == "" || svcID == "" || envID == "" {
		return w, func() {}
	}
	tw := &trafficResponseWriter{ResponseWriter: w}
	method := r.Method
	reqPath := r.URL.Path
	referer := r.Header.Get("Referer")
	userAgent := r.Header.Get("User-Agent")
	clientIP, _ := resolveClientIP(r, e.clientPolicy())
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
		s.traffic.record(orgID, svcID, envID, host, method, reqPath, referer, clientIP, userAgent, status, tw.bytes)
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
