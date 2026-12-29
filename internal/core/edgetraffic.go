package core

import (
	"fmt"
	"math"
	"math/bits"
	"net"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

const (
	// EdgeTrafficHLLPrecision selects 2^10 = 1024 registers (1 KiB per hourly bucket),
	// giving ~3.25% standard error while staying compact over heartbeats and in storage.
	EdgeTrafficHLLPrecision = 10
	EdgeTrafficHLLRegisters = 1 << EdgeTrafficHLLPrecision

	// Higher HyperLogLog precision tiers for high-traffic sites (millions of daily visitors):
	// p=12 -> 4096 registers (4 KiB, ~1.63% standard error)
	// p=14 -> 16384 registers (16 KiB, ~0.81% standard error)
	EdgeTrafficHLLPrecision12 = 12
	EdgeTrafficHLLRegisters12 = 1 << EdgeTrafficHLLPrecision12
	EdgeTrafficHLLPrecision14 = 14
	EdgeTrafficHLLRegisters14 = 1 << EdgeTrafficHLLPrecision14

	// Bounded per-bucket cardinalities to prevent high-cardinality URL scans from
	// exhausting memory or database storage on agents or the panel.
	EdgeTrafficMaxPages     = 50
	EdgeTrafficMaxBroken    = 30
	EdgeTrafficMaxReferrers = 30
	EdgeTrafficMaxCodes     = 32
	EdgeTrafficMaxProbes    = 20
	EdgeTrafficMaxAssets    = 20
	EdgeTrafficMaxNodes     = 64

	// EdgeTrafficRetention is how long hourly edge traffic rollups are kept.
	EdgeTrafficRetention = 30 * 24 * time.Hour

	// EdgeRedirectMaxPerService bounds the redirect table pushed to every ingress node.
	EdgeRedirectMaxPerService = 200
	// EdgeRedirectMaxHops caps multi-hop redirect chains on a service.
	EdgeRedirectMaxHops = 10
)

// ValidEdgeHLLPrecision reports whether p is a supported HyperLogLog precision (10, 12, or 14).
func ValidEdgeHLLPrecision(p int) bool {
	return p == EdgeTrafficHLLPrecision || p == EdgeTrafficHLLPrecision12 || p == EdgeTrafficHLLPrecision14
}

// EdgeHLLRegisters returns the register byte count (2^p) for a supported precision,
// defaulting to EdgeTrafficHLLRegisters (1024) for invalid values.
func EdgeHLLRegisters(p int) int {
	switch p {
	case EdgeTrafficHLLPrecision14:
		return EdgeTrafficHLLRegisters14
	case EdgeTrafficHLLPrecision12:
		return EdgeTrafficHLLRegisters12
	default:
		return EdgeTrafficHLLRegisters
	}
}

// PrecisionFromHLLLen returns the HLL precision matching register byte length n.
func PrecisionFromHLLLen(n int) (int, bool) {
	switch n {
	case EdgeTrafficHLLRegisters:
		return EdgeTrafficHLLPrecision, true
	case EdgeTrafficHLLRegisters12:
		return EdgeTrafficHLLPrecision12, true
	case EdgeTrafficHLLRegisters14:
		return EdgeTrafficHLLPrecision14, true
	default:
		return 0, false
	}
}

// EdgeTrafficEvent is one 100% full-fidelity, privacy-preserving raw edge HTTP event
// captured by ingress nodes for lock-free micro-batch Zstd Parquet ingest and DuckDB OLAP queries.
// Raw client IPs, cookies, and query strings are never stored.
type EdgeTrafficEvent struct {
	OrgID         string `parquet:"org_id" json:"-"`
	ServiceID     string `parquet:"service_id" json:"service_id"`
	EnvironmentID string `parquet:"environment_id" json:"environment_id"`
	AtNS          int64  `parquet:"at_ns" json:"at_ns"`
	NodeID        string `parquet:"node_id" json:"node_id,omitempty"`
	RequestID     string `parquet:"request_id" json:"request_id,omitempty"`
	Host          string `parquet:"host" json:"host,omitempty"`
	Method        string `parquet:"method" json:"method,omitempty"`
	Path          string `parquet:"path" json:"path,omitempty"`
	RouteKey      string `parquet:"route_key" json:"route_key,omitempty"`
	Status        int32  `parquet:"status" json:"status"`
	Bytes         int64  `parquet:"bytes" json:"bytes"`
	DurationUS    int64  `parquet:"duration_us" json:"duration_us"`
	TrafficClass  string `parquet:"traffic_class" json:"traffic_class"`
	ReferrerHost  string `parquet:"referrer_host" json:"referrer_host,omitempty"`
	VisitorHash   string `parquet:"visitor_hash" json:"visitor_hash,omitempty"`
}

// EdgeRedirect is a service-level HTTP redirect evaluated at the edge proxy before proxying
// or serving static files.
type EdgeRedirect struct {
	ID         string    `json:"id"`
	OrgID      string    `json:"org_id"`
	ServiceID  string    `json:"service_id"`
	SourcePath string    `json:"source_path"`
	TargetURL  string    `json:"target_url"`
	StatusCode int       `json:"status_code"`
	CreatedBy  string    `json:"created_by,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// NormalizeEdgeRedirectPath canonicalizes a request or rule path for exact redirect matching.
// It collapses consecutive slashes and strips trailing slashes (preserving "/").
func NormalizeEdgeRedirectPath(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(p))
	prevSlash := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c == '/' {
			if prevSlash {
				continue
			}
			prevSlash = true
		} else {
			prevSlash = false
		}
		b.WriteByte(c)
	}
	out := b.String()
	if len(out) > 1 {
		out = strings.TrimRight(out, "/")
		if out == "" {
			return "/"
		}
	}
	return out
}

// NormalizeEdgeRedirect validates and canonicalizes an edge redirect rule.
func NormalizeEdgeRedirect(sourcePath, targetURL string, statusCode int) (string, string, int, error) {
	rawSrc := strings.TrimSpace(sourcePath)
	if rawSrc == "" || len(rawSrc) > 512 {
		return "", "", 0, fmt.Errorf("source_path must be 1 to 512 characters: %w", ErrInvalid)
	}
	if !strings.HasPrefix(rawSrc, "/") {
		return "", "", 0, fmt.Errorf("source_path must start with '/': %w", ErrInvalid)
	}
	if strings.ContainsAny(rawSrc, "?#\r\n\t ") || hasControlChar(rawSrc) {
		return "", "", 0, fmt.Errorf("source_path must be a clean path without query strings, fragments or whitespace: %w", ErrInvalid)
	}
	src := NormalizeEdgeRedirectPath(rawSrc)
	if src == "/_berth" || strings.HasPrefix(src, "/_berth/") {
		return "", "", 0, fmt.Errorf("source_path cannot shadow internal /_berth/ routes: %w", ErrInvalid)
	}

	target := strings.TrimSpace(targetURL)
	if target == "" || len(target) > 2048 {
		return "", "", 0, fmt.Errorf("target_url must be 1 to 2048 characters: %w", ErrInvalid)
	}
	if strings.ContainsAny(target, "\r\n\t ") || hasControlChar(target) {
		return "", "", 0, fmt.Errorf("target_url must not contain whitespace or control characters: %w", ErrInvalid)
	}
	switch {
	case strings.HasPrefix(target, "/"):
		if strings.HasPrefix(target, "//") || strings.HasPrefix(target, "/\\") {
			return "", "", 0, fmt.Errorf("protocol-relative target_url is not allowed: %w", ErrInvalid)
		}
		targetPath := target
		if q := strings.IndexAny(targetPath, "?#"); q >= 0 {
			targetPath = targetPath[:q]
		}
		if NormalizeEdgeRedirectPath(targetPath) == src {
			return "", "", 0, fmt.Errorf("target_url cannot redirect to the same path: %w", ErrInvalid)
		}
	case strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://"):
		u, err := url.Parse(target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "", "", 0, fmt.Errorf("target_url must be a valid relative path or http(s) URL: %w", ErrInvalid)
		}
	default:
		return "", "", 0, fmt.Errorf("target_url must start with '/', 'http://' or 'https://': %w", ErrInvalid)
	}

	if statusCode == 0 {
		statusCode = 301
	}
	switch statusCode {
	case 301, 302, 307, 308:
	default:
		return "", "", 0, fmt.Errorf("status_code must be 301, 302, 307 or 308: %w", ErrInvalid)
	}
	return src, target, statusCode, nil
}

// CheckEdgeRedirectLoop rejects a candidate redirect rule if adding/updating it in existing
// creates a multi-hop cycle (e.g. /a -> /b -> /a) or any chain exceeding EdgeRedirectMaxHops.
func CheckEdgeRedirectLoop(existing []EdgeRedirect, sourcePath, targetURL string) error {
	src := NormalizeEdgeRedirectPath(sourcePath)
	nextByPath := make(map[string]string, len(existing)+1)
	for _, r := range existing {
		nextByPath[NormalizeEdgeRedirectPath(r.SourcePath)] = r.TargetURL
	}
	nextByPath[src] = targetURL

	starts := make([]string, 0, len(nextByPath))
	for k := range nextByPath {
		starts = append(starts, k)
	}
	sort.Strings(starts)

	for _, start := range starts {
		visited := map[string]bool{start: true}
		curTarget := nextByPath[start]
		exceeded := true
		for hops := 1; hops <= EdgeRedirectMaxHops; hops++ {
			if !strings.HasPrefix(curTarget, "/") || strings.HasPrefix(curTarget, "//") || strings.HasPrefix(curTarget, "/\\") {
				exceeded = false
				break
			}
			pathPart := curTarget
			if q := strings.IndexAny(pathPart, "?#"); q >= 0 {
				pathPart = pathPart[:q]
			}
			nextPath := NormalizeEdgeRedirectPath(pathPart)
			if visited[nextPath] {
				return fmt.Errorf("redirect creates a loop involving %s: %w", nextPath, ErrInvalid)
			}
			nxt, ok := nextByPath[nextPath]
			if !ok {
				exceeded = false
				break
			}
			visited[nextPath] = true
			curTarget = nxt
		}
		if exceeded {
			return fmt.Errorf("redirect chain exceeds maximum %d hops: %w", EdgeRedirectMaxHops, ErrInvalid)
		}
	}
	return nil
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// NormalizeVisitorIP canonicalizes a visitor IP before hashing into the HLL sketch.
// IPv4-mapped IPv6 addresses are unmapped to IPv4, and IPv6 addresses are folded to /64
// so temporary privacy-extension interface identifiers from the same host are not double-counted.
func NormalizeVisitorIP(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return s
	}
	addr = addr.Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().Addr().String()
	}
	return addr.String()
}

// NormalizeTrafficRoute collapses dynamic path segments (numeric IDs, UUIDs/hex hashes,
// long opaque slugs, and digit-heavy tokens) into ":id" for bounded Top Pages aggregation.
// Broken links (404) must NOT use this helper so exact paths remain redirectable.
func NormalizeTrafficRoute(cleanPath string) string {
	if cleanPath == "" || cleanPath == "/" {
		return "/"
	}
	firstSlash := strings.IndexByte(cleanPath, '/')
	if firstSlash < 0 {
		return cleanPath
	}
	var b strings.Builder
	pos := firstSlash + 1
	written := 0
	for pos <= len(cleanPath) {
		rel := strings.IndexByte(cleanPath[pos:], '/')
		var end int
		if rel >= 0 {
			end = pos + rel
		} else {
			end = len(cleanPath)
		}
		seg := cleanPath[pos:end]
		if seg != "" && isDynamicRouteSegment(seg) {
			if written == 0 {
				b.Grow(len(cleanPath))
			}
			b.WriteString(cleanPath[written:pos])
			b.WriteString(":id")
			written = end
		}
		if rel < 0 {
			break
		}
		pos = end + 1
	}
	if written == 0 {
		return cleanPath
	}
	b.WriteString(cleanPath[written:])
	return b.String()
}

func isDynamicRouteSegment(seg string) bool {
	n := len(seg)
	if n == 0 {
		return false
	}
	// Rule 3: opaque slugs/tokens longer than 24 bytes.
	if n > 24 {
		return true
	}
	digits := 0
	allDigits := true
	allHexOrDash := true
	for i := 0; i < n; i++ {
		c := seg[i]
		isDigit := c >= '0' && c <= '9'
		isHex := isDigit || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if isDigit {
			digits++
		} else {
			allDigits = false
		}
		if !isHex && c != '-' {
			allHexOrDash = false
		}
	}
	// Rule 1: purely numeric segment.
	if allDigits {
		return true
	}
	// Rule 2: hex hash or UUID (>= 8 chars, at least one digit, only hex/dash).
	if n >= 8 && digits > 0 && allHexOrDash {
		return true
	}
	// Rule 4: digit-heavy identifier (>= 3 digits and >= 1/3 of segment length).
	if digits >= 3 && digits*3 >= n {
		return true
	}
	return false
}

// EdgeTrafficCount pairs a bounded dimension key (page route, referrer host, status code, etc.)
// with its request count.
type EdgeTrafficCount struct {
	Key   string `json:"key"`
	Count int64  `json:"count"`
}

// EdgeTrafficAsset tracks request count and response bytes for a static asset path.
type EdgeTrafficAsset struct {
	Path     string `json:"path"`
	Requests int64  `json:"requests"`
	Bytes    int64  `json:"bytes"`
}

// EdgeTrafficBucket is one persisted hourly traffic rollup for a (org, service, environment).
type EdgeTrafficBucket struct {
	OrgID         string
	ServiceID     string
	EnvironmentID string
	Hour          time.Time

	Requests  int64
	Pages     int64
	Errors    int64
	Bytes     int64
	Status2xx int64
	Status3xx int64
	Status4xx int64
	Status5xx int64

	APIRequests      int64
	BotRequests      int64
	MonitorRequests  int64
	PrefetchRequests int64
	AssetRequests    int64
	AssetBytes       int64
	ProbeRequests    int64

	VisitorHLL             []byte
	TopPages               []EdgeTrafficCount
	TopPagesOther          int64
	BrokenLinks            []EdgeTrafficCount
	BrokenLinksOther       int64
	TopReferrers           []EdgeTrafficCount
	TopReferrersOther      int64
	StatusCodes            []EdgeTrafficCount
	StatusCodesOther       int64
	TopProbes              []EdgeTrafficCount
	TopProbesOther         int64
	TopAssets              []EdgeTrafficAsset
	TopAssetsOtherRequests int64
	TopAssetsOtherBytes    int64
	IngressNodes           []string
}

// EdgeTrafficSummary holds the aggregated KPIs for a requested time window.
type EdgeTrafficSummary struct {
	Requests         int64   `json:"requests"`
	Pages            int64   `json:"pages"`
	Visitors         int64   `json:"visitors"`
	Bytes            int64   `json:"bytes"`
	Errors           int64   `json:"errors"`
	ErrorRate        float64 `json:"error_rate"`
	Status2xx        int64   `json:"status_2xx"`
	Status3xx        int64   `json:"status_3xx"`
	Status4xx        int64   `json:"status_4xx"`
	Status5xx        int64   `json:"status_5xx"`
	APIRequests      int64   `json:"api_requests"`
	BotRequests      int64   `json:"bot_requests"`
	MonitorRequests  int64   `json:"monitor_requests"`
	PrefetchRequests int64   `json:"prefetch_requests"`
	AssetRequests    int64   `json:"asset_requests"`
	AssetBytes       int64   `json:"asset_bytes"`
	ProbeRequests    int64   `json:"probe_requests"`
}

// EdgeTrafficPoint is one time bucket in the sparkline series.
type EdgeTrafficPoint struct {
	At        time.Time `json:"at"`
	Requests  int64     `json:"requests"`
	Pages     int64     `json:"pages"`
	Errors    int64     `json:"errors"`
	Bytes     int64     `json:"bytes"`
	Status2xx int64     `json:"status_2xx"`
	Status3xx int64     `json:"status_3xx"`
	Status4xx int64     `json:"status_4xx"`
	Status5xx int64     `json:"status_5xx"`
}

// EdgeTrafficBrokenLink pairs a 404 path with its count and any matching active redirect rule.
type EdgeTrafficBrokenLink struct {
	Path     string        `json:"path"`
	Count    int64         `json:"count"`
	Redirect *EdgeRedirect `json:"redirect,omitempty"`
}

// EdgeTrafficReport is the HTTP API response for built-in edge traffic analytics.
type EdgeTrafficReport struct {
	Range                  string                  `json:"range"`
	BucketSeconds          int                     `json:"bucket_seconds"`
	From                   time.Time               `json:"from"`
	To                     time.Time               `json:"to"`
	IngressNodes           int                     `json:"ingress_nodes"`
	Summary                EdgeTrafficSummary      `json:"summary"`
	Series                 []EdgeTrafficPoint      `json:"series"`
	TopPages               []EdgeTrafficCount      `json:"top_pages"`
	TopPagesOther          int64                   `json:"top_pages_other"`
	BrokenLinks            []EdgeTrafficBrokenLink `json:"broken_links"`
	BrokenLinksOther       int64                   `json:"broken_links_other"`
	TopReferrers           []EdgeTrafficCount      `json:"top_referrers"`
	TopReferrersOther      int64                   `json:"top_referrers_other"`
	StatusCodes            []EdgeTrafficCount      `json:"status_codes"`
	StatusCodesOther       int64                   `json:"status_codes_other"`
	TopAssets              []EdgeTrafficAsset      `json:"top_assets"`
	TopAssetsOtherRequests int64                   `json:"top_assets_other_requests"`
	TopAssetsOtherBytes    int64                   `json:"top_assets_other_bytes"`
	TopProbes              []EdgeTrafficCount      `json:"top_probes"`
	TopProbesOther         int64                   `json:"top_probes_other"`
	Redirects              []EdgeRedirect          `json:"redirects"`
}

// AddHLL folds a uniformly distributed 64-bit hash into a HyperLogLog slice, preserving
// its existing precision (p=10/12/14) or initializing a default p=10 (1024-register) sketch.
func AddHLL(regs []byte, hash uint64) []byte {
	if p, ok := PrecisionFromHLLLen(len(regs)); ok {
		return AddHLLWithPrecision(regs, hash, p)
	}
	return AddHLLWithPrecision(regs, hash, EdgeTrafficHLLPrecision)
}

// AddHLLWithPrecision folds a uniformly distributed 64-bit hash into a HyperLogLog sketch
// with precision p (10, 12, or 14; defaults to 10 for unsupported values).
// Existing lower-precision sketches keep their native precision (HLL registers cannot be
// upsampled in place without corrupting estimates); higher-precision sketches downfold cleanly.
func AddHLLWithPrecision(regs []byte, hash uint64, precision int) []byte {
	if !ValidEdgeHLLPrecision(precision) {
		precision = EdgeTrafficHLLPrecision
	}
	size := 1 << precision
	if len(regs) != size {
		if curP, ok := PrecisionFromHLLLen(len(regs)); ok {
			if curP > precision {
				regs = DownfoldHLL(regs, precision)
			} else {
				// Preserve native precision of an in-progress lower-precision bucket.
				precision = curP
			}
		} else {
			regs = make([]byte, size)
		}
	}
	idx := hash >> (64 - precision)
	w := (hash << precision) | (1 << (precision - 1))
	rho := uint8(bits.LeadingZeros64(w) + 1)
	if rho > regs[idx] {
		regs[idx] = rho
	}
	return regs
}

// DownfoldHLL losslessly reduces a higher-precision HyperLogLog sketch (e.g. p=14) down to
// targetPrecision (e.g. p=10) so sketches of mixed precision can be merged accurately across
// rolling upgrades or historical boundaries.
func DownfoldHLL(src []byte, targetPrecision int) []byte {
	if !ValidEdgeHLLPrecision(targetPrecision) {
		targetPrecision = EdgeTrafficHLLPrecision
	}
	targetLen := 1 << targetPrecision
	srcP, ok := PrecisionFromHLLLen(len(src))
	if !ok {
		out := make([]byte, targetLen)
		copy(out, src)
		return out
	}
	if srcP == targetPrecision {
		out := make([]byte, targetLen)
		copy(out, src)
		return out
	}
	if srcP < targetPrecision {
		// Cannot upsample a lower-precision sketch; return a copy at its native precision.
		out := make([]byte, len(src))
		copy(out, src)
		return out
	}
	diff := srcP - targetPrecision
	mask := (1 << diff) - 1
	out := make([]byte, targetLen)
	for i, v := range src {
		if v == 0 {
			continue
		}
		loIdx := i >> diff
		extra := i & mask
		var rho uint8
		if extra != 0 {
			rho = uint8(bits.LeadingZeros64(uint64(extra)<<(64-diff)) + 1)
		} else {
			sum := int(v) + diff
			if sum > 255 {
				sum = 255
			}
			rho = uint8(sum)
		}
		if rho > out[loIdx] {
			out[loIdx] = rho
		}
	}
	return out
}

// MergeHLL returns the element-wise maximum of two HyperLogLog register slices.
// Matching precisions (p=10/12/14) merge at full precision; mixed precisions downfold
// the higher-precision sketch cleanly to the lower precision.
func MergeHLL(dst, src []byte) []byte {
	if len(src) == 0 {
		return dst
	}
	srcP, srcOK := PrecisionFromHLLLen(len(src))
	if !srcOK {
		// Normalize legacy/truncated sketches to p=10.
		tmp := make([]byte, EdgeTrafficHLLRegisters)
		copy(tmp, src)
		src = tmp
		srcP = EdgeTrafficHLLPrecision
	}
	if len(dst) == 0 {
		out := make([]byte, len(src))
		copy(out, src)
		return out
	}
	dstP, dstOK := PrecisionFromHLLLen(len(dst))
	if !dstOK {
		tmp := make([]byte, EdgeTrafficHLLRegisters)
		copy(tmp, dst)
		dst = tmp
		dstP = EdgeTrafficHLLPrecision
	}
	if dstP > srcP {
		dst = DownfoldHLL(dst, srcP)
		dstP = srcP
	} else if srcP > dstP {
		src = DownfoldHLL(src, dstP)
	}
	for i := 0; i < len(dst); i++ {
		if src[i] > dst[i] {
			dst[i] = src[i]
		}
	}
	return dst
}

// EstimateHLL returns the approximate distinct count represented by a p=10/12/14 HLL sketch.
func EstimateHLL(regs []byte) int64 {
	if len(regs) == 0 {
		return 0
	}
	regCount := EdgeTrafficHLLRegisters
	if p, ok := PrecisionFromHLLLen(len(regs)); ok {
		regCount = 1 << p
	}
	m := float64(regCount)
	alphaM := 0.7213 / (1.0 + 1.079/m)

	var sum float64
	zeros := 0
	n := min(len(regs), regCount)
	for i := 0; i < n; i++ {
		v := regs[i]
		if v == 0 {
			zeros++
			sum += 1.0
		} else {
			sum += math.Ldexp(1.0, -int(v))
		}
	}
	zeros += regCount - n
	sum += float64(regCount - n)
	if zeros == regCount {
		return 0
	}
	est := alphaM * m * m / sum
	if est <= 2.5*m && zeros > 0 {
		est = m * math.Log(m/float64(zeros))
	}
	return int64(math.Round(est))
}

// MergeEdgeTrafficCounts combines two count lists by key and keeps the top limit entries.
func MergeEdgeTrafficCounts(a, b []EdgeTrafficCount, limit int) []EdgeTrafficCount {
	out, _ := MergeEdgeTrafficCountsWithOther(a, b, 0, 0, limit)
	return out
}

// SatAddInt64 adds two int64 values without signed overflow wraparound.
func SatAddInt64(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	if b < 0 && a < math.MinInt64-b {
		return math.MinInt64
	}
	return a + b
}

// MergeEdgeTrafficCountsWithOther combines two count lists and their overflow counts,
// preserving total conservation by folding any truncated tail entries into the returned other total.
func MergeEdgeTrafficCountsWithOther(a, b []EdgeTrafficCount, otherA, otherB int64, limit int) ([]EdgeTrafficCount, int64) {
	other := SatAddInt64(max(int64(0), otherA), max(int64(0), otherB))
	if len(a) == 0 && len(b) == 0 {
		return nil, other
	}
	totals := make(map[string]int64, len(a)+len(b))
	for _, it := range a {
		if it.Key == "" || it.Count <= 0 {
			continue
		}
		totals[it.Key] = SatAddInt64(totals[it.Key], it.Count)
	}
	for _, it := range b {
		if it.Key == "" || it.Count <= 0 {
			continue
		}
		totals[it.Key] = SatAddInt64(totals[it.Key], it.Count)
	}
	return TopEdgeTrafficCounts(totals, other, limit)
}

// TopEdgeTrafficCounts sorts an accumulated key->count map descending, keeps at most limit
// items, and folds any truncated tail counts into other.
func TopEdgeTrafficCounts(totals map[string]int64, other int64, limit int) ([]EdgeTrafficCount, int64) {
	other = max(int64(0), other)
	if len(totals) == 0 {
		return nil, other
	}
	out := make([]EdgeTrafficCount, 0, len(totals))
	for k, v := range totals {
		if k == "" || v <= 0 {
			continue
		}
		out = append(out, EdgeTrafficCount{Key: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Key < out[j].Key
	})
	if limit > 0 && len(out) > limit {
		for _, dropped := range out[limit:] {
			other = SatAddInt64(other, dropped.Count)
		}
		out = out[:limit]
	}
	return out, other
}

// MergeEdgeTrafficAssets combines two asset lists by path and keeps the top limit entries.
func MergeEdgeTrafficAssets(a, b []EdgeTrafficAsset, limit int) []EdgeTrafficAsset {
	out, _, _ := MergeEdgeTrafficAssetsWithOther(a, b, 0, 0, 0, 0, limit)
	return out
}

// MergeEdgeTrafficAssetsWithOther combines two asset lists and their overflow request/byte totals,
// folding any truncated tail entries into the returned overflow totals.
func MergeEdgeTrafficAssetsWithOther(a, b []EdgeTrafficAsset, otherReqA, otherBytesA, otherReqB, otherBytesB int64, limit int) ([]EdgeTrafficAsset, int64, int64) {
	otherReqs := SatAddInt64(max(int64(0), otherReqA), max(int64(0), otherReqB))
	otherBytes := SatAddInt64(max(int64(0), otherBytesA), max(int64(0), otherBytesB))
	if len(a) == 0 && len(b) == 0 {
		return nil, otherReqs, otherBytes
	}
	totals := make(map[string]EdgeTrafficAsset, len(a)+len(b))
	for _, it := range a {
		if it.Path == "" || (it.Requests <= 0 && it.Bytes <= 0) {
			continue
		}
		cur := totals[it.Path]
		cur.Path = it.Path
		cur.Requests = SatAddInt64(cur.Requests, it.Requests)
		cur.Bytes = SatAddInt64(cur.Bytes, it.Bytes)
		totals[it.Path] = cur
	}
	for _, it := range b {
		if it.Path == "" || (it.Requests <= 0 && it.Bytes <= 0) {
			continue
		}
		cur := totals[it.Path]
		cur.Path = it.Path
		cur.Requests = SatAddInt64(cur.Requests, it.Requests)
		cur.Bytes = SatAddInt64(cur.Bytes, it.Bytes)
		totals[it.Path] = cur
	}
	return TopEdgeTrafficAssets(totals, otherReqs, otherBytes, limit)
}

// TopEdgeTrafficAssets sorts an accumulated path->asset map descending, keeps at most limit
// entries, and folds any truncated tail requests and bytes into the returned overflow totals.
func TopEdgeTrafficAssets(totals map[string]EdgeTrafficAsset, otherReqs, otherBytes int64, limit int) ([]EdgeTrafficAsset, int64, int64) {
	otherReqs = max(int64(0), otherReqs)
	otherBytes = max(int64(0), otherBytes)
	if len(totals) == 0 {
		return nil, otherReqs, otherBytes
	}
	out := make([]EdgeTrafficAsset, 0, len(totals))
	for _, v := range totals {
		if v.Path == "" || (v.Requests <= 0 && v.Bytes <= 0) {
			continue
		}
		out = append(out, v)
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
			otherReqs = SatAddInt64(otherReqs, dropped.Requests)
			otherBytes = SatAddInt64(otherBytes, dropped.Bytes)
		}
		out = out[:limit]
	}
	return out, otherReqs, otherBytes
}

// MergeIngressNodes returns the sorted, deduplicated union of two ingress node ID slices.
func MergeIngressNodes(a, b []string, limit int) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, id := range a {
		if id != "" {
			seen[id] = struct{}{}
		}
	}
	for _, id := range b {
		if id != "" {
			seen[id] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// MergeEdgeTrafficBucket folds delta into base and returns the merged bucket.
func MergeEdgeTrafficBucket(base, delta EdgeTrafficBucket) EdgeTrafficBucket {
	out := base
	if out.OrgID == "" {
		out.OrgID = delta.OrgID
	}
	if out.ServiceID == "" {
		out.ServiceID = delta.ServiceID
	}
	if out.EnvironmentID == "" {
		out.EnvironmentID = delta.EnvironmentID
	}
	if out.Hour.IsZero() {
		out.Hour = delta.Hour.UTC().Truncate(time.Hour)
	}
	out.Requests = SatAddInt64(out.Requests, delta.Requests)
	out.Pages = SatAddInt64(out.Pages, delta.Pages)
	out.Errors = SatAddInt64(out.Errors, delta.Errors)
	out.Bytes = SatAddInt64(out.Bytes, delta.Bytes)
	out.Status2xx = SatAddInt64(out.Status2xx, delta.Status2xx)
	out.Status3xx = SatAddInt64(out.Status3xx, delta.Status3xx)
	out.Status4xx = SatAddInt64(out.Status4xx, delta.Status4xx)
	out.Status5xx = SatAddInt64(out.Status5xx, delta.Status5xx)
	out.APIRequests = SatAddInt64(out.APIRequests, delta.APIRequests)
	out.BotRequests = SatAddInt64(out.BotRequests, delta.BotRequests)
	out.MonitorRequests = SatAddInt64(out.MonitorRequests, delta.MonitorRequests)
	out.PrefetchRequests = SatAddInt64(out.PrefetchRequests, delta.PrefetchRequests)
	out.AssetRequests = SatAddInt64(out.AssetRequests, delta.AssetRequests)
	out.AssetBytes = SatAddInt64(out.AssetBytes, delta.AssetBytes)
	out.ProbeRequests = SatAddInt64(out.ProbeRequests, delta.ProbeRequests)
	out.VisitorHLL = MergeHLL(out.VisitorHLL, delta.VisitorHLL)
	out.TopPages, out.TopPagesOther = MergeEdgeTrafficCountsWithOther(out.TopPages, delta.TopPages, out.TopPagesOther, delta.TopPagesOther, EdgeTrafficMaxPages)
	out.BrokenLinks, out.BrokenLinksOther = MergeEdgeTrafficCountsWithOther(out.BrokenLinks, delta.BrokenLinks, out.BrokenLinksOther, delta.BrokenLinksOther, EdgeTrafficMaxBroken)
	out.TopReferrers, out.TopReferrersOther = MergeEdgeTrafficCountsWithOther(out.TopReferrers, delta.TopReferrers, out.TopReferrersOther, delta.TopReferrersOther, EdgeTrafficMaxReferrers)
	out.StatusCodes, out.StatusCodesOther = MergeEdgeTrafficCountsWithOther(out.StatusCodes, delta.StatusCodes, out.StatusCodesOther, delta.StatusCodesOther, EdgeTrafficMaxCodes)
	out.TopProbes, out.TopProbesOther = MergeEdgeTrafficCountsWithOther(out.TopProbes, delta.TopProbes, out.TopProbesOther, delta.TopProbesOther, EdgeTrafficMaxProbes)
	out.TopAssets, out.TopAssetsOtherRequests, out.TopAssetsOtherBytes = MergeEdgeTrafficAssetsWithOther(
		out.TopAssets, delta.TopAssets,
		out.TopAssetsOtherRequests, out.TopAssetsOtherBytes,
		delta.TopAssetsOtherRequests, delta.TopAssetsOtherBytes,
		EdgeTrafficMaxAssets,
	)
	out.IngressNodes = MergeIngressNodes(out.IngressNodes, delta.IngressNodes, EdgeTrafficMaxNodes)
	return out
}

// CanonicalTrafficHost normalizes a hostname for edge traffic referrer matching and display:
// trims whitespace, strips a valid numeric port, normalizes IPs and IDN (to ASCII punycode),
// lowercases, trims trailing dots, validates hostname syntax, and strips an optional leading
// "www." prefix only when the remainder is a registrable domain (never corrupting multi-part
// public suffixes such as "www.co.uk" or "www.com.cn").
// Returns "" for empty, invalid UTF-8, invalid port, or malformed host inputs.
func CanonicalTrafficHost(raw string) string {
	if !strings.HasPrefix(raw, "www.") && isValidTrafficHostname(raw) {
		return raw
	}
	s := strings.TrimSpace(raw)
	if s == "" || !utf8.ValidString(s) {
		return ""
	}
	if h, port, err := net.SplitHostPort(s); err == nil {
		if !isASCIIDigits(port) {
			return ""
		}
		s = h
	} else if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = s[1 : len(s)-1]
	}
	s = strings.TrimRight(s, ".")
	if s == "" {
		return ""
	}
	nonASCII := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f {
			return ""
		}
		if c >= 0x80 {
			nonASCII = true
		}
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		return addr.Unmap().String()
	}
	if nonASCII {
		ascii, err := idna.Lookup.ToASCII(s)
		if err != nil || ascii == "" {
			return ""
		}
		s = ascii
	}
	s = strings.ToLower(strings.TrimRight(s, "."))
	if !isValidTrafficHostname(s) {
		return ""
	}
	if rest, ok := strings.CutPrefix(s, "www."); ok && strings.Contains(rest, ".") {
		if _, err := publicsuffix.EffectiveTLDPlusOne(rest); err == nil {
			s = rest
		}
	}
	return s
}

func isASCIIDigits(s string) bool {
	if len(s) == 0 || len(s) > 5 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidTrafficHostname(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	labelLen := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '.' {
			if labelLen == 0 || s[i-1] == '-' {
				return false
			}
			labelLen = 0
			continue
		}
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '-' {
			return false
		}
		if labelLen == 0 && c == '-' {
			return false
		}
		labelLen++
		if labelLen > 63 {
			return false
		}
	}
	return labelLen > 0 && s[len(s)-1] != '-'
}

// ExtractReferrerHost parses an HTTP Referer URL and returns the canonical external referrer
// hostname (lowercase, no port, no optional "www."), or "(direct)" when absent, invalid, or
// matching currentHost / any canonical host in selfHosts.
func ExtractReferrerHost(referer, currentHost string, selfHosts map[string]struct{}) string {
	referer = strings.TrimSpace(referer)
	if referer == "" || !utf8.ValidString(referer) {
		return "(direct)"
	}
	u, err := url.Parse(referer)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "(direct)"
	}
	h := CanonicalTrafficHost(u.Hostname())
	if h == "" {
		return "(direct)"
	}
	if _, self := selfHosts[h]; self {
		return "(direct)"
	}
	if currentHost != "" {
		if h == currentHost && !strings.HasPrefix(currentHost, "www.") {
			return "(direct)"
		}
		if cur := CanonicalTrafficHost(currentHost); cur != "" && h == cur {
			return "(direct)"
		}
	}
	return h
}
