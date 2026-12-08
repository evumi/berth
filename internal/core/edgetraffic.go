package core

import (
	"fmt"
	"math"
	"math/bits"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	// EdgeTrafficHLLPrecision selects 2^10 = 1024 registers (1 KiB per hourly bucket),
	// giving ~3.25% standard error while staying compact over heartbeats and in storage.
	EdgeTrafficHLLPrecision = 10
	EdgeTrafficHLLRegisters = 1 << EdgeTrafficHLLPrecision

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
)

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
		if strings.HasPrefix(target, "//") {
			return "", "", 0, fmt.Errorf("protocol-relative target_url is not allowed: %w", ErrInvalid)
		}
		targetPath := target
		if q := strings.IndexAny(targetPath, "?#"); q >= 0 {
			targetPath = targetPath[:q]
		}
		if NormalizeEdgeRedirectPath(targetPath) == src && targetPath == target {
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

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// EdgeTrafficCount pairs a bounded dimension key (page path, referrer host, status code, etc.)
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

	AssetRequests int64
	AssetBytes    int64
	ProbeRequests int64

	VisitorHLL   []byte
	TopPages     []EdgeTrafficCount
	BrokenLinks  []EdgeTrafficCount
	TopReferrers []EdgeTrafficCount
	StatusCodes  []EdgeTrafficCount
	TopProbes    []EdgeTrafficCount
	TopAssets    []EdgeTrafficAsset
	IngressNodes []string
}

// EdgeTrafficSummary holds the aggregated KPIs for a requested time window.
type EdgeTrafficSummary struct {
	Requests      int64   `json:"requests"`
	Pages         int64   `json:"pages"`
	Visitors      int64   `json:"visitors"`
	Bytes         int64   `json:"bytes"`
	Errors        int64   `json:"errors"`
	ErrorRate     float64 `json:"error_rate"`
	Status2xx     int64   `json:"status_2xx"`
	Status3xx     int64   `json:"status_3xx"`
	Status4xx     int64   `json:"status_4xx"`
	Status5xx     int64   `json:"status_5xx"`
	AssetRequests int64   `json:"asset_requests"`
	AssetBytes    int64   `json:"asset_bytes"`
	ProbeRequests int64   `json:"probe_requests"`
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
	Range         string                  `json:"range"`
	BucketSeconds int                     `json:"bucket_seconds"`
	From          time.Time               `json:"from"`
	To            time.Time               `json:"to"`
	IngressNodes  int                     `json:"ingress_nodes"`
	Summary       EdgeTrafficSummary      `json:"summary"`
	Series        []EdgeTrafficPoint      `json:"series"`
	TopPages      []EdgeTrafficCount      `json:"top_pages"`
	BrokenLinks   []EdgeTrafficBrokenLink `json:"broken_links"`
	TopReferrers  []EdgeTrafficCount      `json:"top_referrers"`
	StatusCodes   []EdgeTrafficCount      `json:"status_codes"`
	TopAssets     []EdgeTrafficAsset      `json:"top_assets"`
	TopProbes     []EdgeTrafficCount      `json:"top_probes"`
	Redirects     []EdgeRedirect          `json:"redirects"`
}

// AddHLL folds a uniformly distributed 64-bit hash into a 1024-register HyperLogLog slice.
func AddHLL(regs []byte, hash uint64) []byte {
	if len(regs) != EdgeTrafficHLLRegisters {
		next := make([]byte, EdgeTrafficHLLRegisters)
		copy(next, regs)
		regs = next
	}
	idx := hash >> (64 - EdgeTrafficHLLPrecision)
	w := (hash << EdgeTrafficHLLPrecision) | (1 << (EdgeTrafficHLLPrecision - 1))
	rho := uint8(bits.LeadingZeros64(w) + 1)
	if rho > regs[idx] {
		regs[idx] = rho
	}
	return regs
}

// MergeHLL returns the element-wise maximum of two HyperLogLog register slices.
func MergeHLL(dst, src []byte) []byte {
	if len(src) == 0 {
		return dst
	}
	if len(dst) != EdgeTrafficHLLRegisters {
		next := make([]byte, EdgeTrafficHLLRegisters)
		copy(next, dst)
		dst = next
	}
	n := min(len(src), EdgeTrafficHLLRegisters)
	for i := 0; i < n; i++ {
		if src[i] > dst[i] {
			dst[i] = src[i]
		}
	}
	return dst
}

// EstimateHLL returns the approximate distinct count represented by a 1024-register HLL sketch.
func EstimateHLL(regs []byte) int64 {
	if len(regs) == 0 {
		return 0
	}
	const m = float64(EdgeTrafficHLLRegisters)
	const alphaM = 0.7213 / (1.0 + 1.079/m)

	var sum float64
	zeros := 0
	n := min(len(regs), EdgeTrafficHLLRegisters)
	for i := 0; i < n; i++ {
		v := regs[i]
		if v == 0 {
			zeros++
			sum += 1.0
		} else {
			sum += math.Ldexp(1.0, -int(v))
		}
	}
	zeros += EdgeTrafficHLLRegisters - n
	sum += float64(EdgeTrafficHLLRegisters - n)
	if zeros == EdgeTrafficHLLRegisters {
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
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	totals := make(map[string]int64, len(a)+len(b))
	for _, it := range a {
		if it.Key == "" || it.Count <= 0 {
			continue
		}
		totals[it.Key] += it.Count
	}
	for _, it := range b {
		if it.Key == "" || it.Count <= 0 {
			continue
		}
		totals[it.Key] += it.Count
	}
	out := make([]EdgeTrafficCount, 0, len(totals))
	for k, v := range totals {
		out = append(out, EdgeTrafficCount{Key: k, Count: v})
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

// MergeEdgeTrafficAssets combines two asset lists by path and keeps the top limit entries.
func MergeEdgeTrafficAssets(a, b []EdgeTrafficAsset, limit int) []EdgeTrafficAsset {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	totals := make(map[string]EdgeTrafficAsset, len(a)+len(b))
	for _, it := range a {
		if it.Path == "" || (it.Requests <= 0 && it.Bytes <= 0) {
			continue
		}
		cur := totals[it.Path]
		cur.Path = it.Path
		cur.Requests += it.Requests
		cur.Bytes += it.Bytes
		totals[it.Path] = cur
	}
	for _, it := range b {
		if it.Path == "" || (it.Requests <= 0 && it.Bytes <= 0) {
			continue
		}
		cur := totals[it.Path]
		cur.Path = it.Path
		cur.Requests += it.Requests
		cur.Bytes += it.Bytes
		totals[it.Path] = cur
	}
	out := make([]EdgeTrafficAsset, 0, len(totals))
	for _, v := range totals {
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
		out = out[:limit]
	}
	return out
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
	out.Requests += delta.Requests
	out.Pages += delta.Pages
	out.Errors += delta.Errors
	out.Bytes += delta.Bytes
	out.Status2xx += delta.Status2xx
	out.Status3xx += delta.Status3xx
	out.Status4xx += delta.Status4xx
	out.Status5xx += delta.Status5xx
	out.AssetRequests += delta.AssetRequests
	out.AssetBytes += delta.AssetBytes
	out.ProbeRequests += delta.ProbeRequests
	out.VisitorHLL = MergeHLL(out.VisitorHLL, delta.VisitorHLL)
	out.TopPages = MergeEdgeTrafficCounts(out.TopPages, delta.TopPages, EdgeTrafficMaxPages)
	out.BrokenLinks = MergeEdgeTrafficCounts(out.BrokenLinks, delta.BrokenLinks, EdgeTrafficMaxBroken)
	out.TopReferrers = MergeEdgeTrafficCounts(out.TopReferrers, delta.TopReferrers, EdgeTrafficMaxReferrers)
	out.StatusCodes = MergeEdgeTrafficCounts(out.StatusCodes, delta.StatusCodes, EdgeTrafficMaxCodes)
	out.TopProbes = MergeEdgeTrafficCounts(out.TopProbes, delta.TopProbes, EdgeTrafficMaxProbes)
	out.TopAssets = MergeEdgeTrafficAssets(out.TopAssets, delta.TopAssets, EdgeTrafficMaxAssets)
	out.IngressNodes = MergeIngressNodes(out.IngressNodes, delta.IngressNodes, EdgeTrafficMaxNodes)
	return out
}
