package edge

import (
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Storage hosts (docs/EDGE-CACHE.md "Storage hosts"): the download domain of a public bucket.
// The host is anonymous and read-only. Everything that makes an ordinary host (gate, toolbar,
// WAF, scripts, geo routing, analytics) is ignored; the request is checked against a strict
// allow-list, rewritten to the bucket and served through the response cache with the bucket's
// defaults. Authentication to the storage service never travels through here: a request that
// carries credentials is served as an anonymous one and never from or into the cache.

const (
	// storageMaxVariants bounds the variants (Vary) kept per key; past it the response is
	// served and not stored, so a flood of Origin values cannot fill the cache.
	storageMaxVariants = 8
	// storageMaxVaryValue bounds one stored Vary value (an Origin header can be 1 MiB).
	storageMaxVaryValue = 256

	storageDefaultMaxObjectMB = 8
	storageMaxObjectMB        = 256
	storageMaxPrefix          = 512
)

// storageHost is EdgeHost.storage after validation.
type storageHost struct {
	bucket string
	// prefix is "" or ends with "/"; escaped is the same as an escaped URL path.
	prefix, escaped string
	mode            string
	ttl, swr        time.Duration
	maxObject       int64 // bytes
	diskShare       int64 // bytes; 0: only the node-wide storage share
}

// newStorageHost validates the message. An invalid one makes the host answer 404 (the panel
// validated it too): never a request to a bucket the agent could not name safely.
func newStorageHost(m *agentpb.EdgeStorage) (*storageHost, error) {
	if !validStorageBucket(m.GetBucket()) {
		return nil, fmt.Errorf("invalid bucket %q", m.GetBucket())
	}
	sh := &storageHost{bucket: m.GetBucket(), mode: core.StorageCacheTTL, ttl: 60 * time.Second, swr: 300 * time.Second,
		maxObject: storageDefaultMaxObjectMB << 20}
	if p := m.GetPrefix(); p != "" {
		if !validStoragePrefix(p) {
			return nil, fmt.Errorf("invalid prefix %q", p)
		}
		sh.prefix = p
		sh.escaped = (&url.URL{Path: p}).EscapedPath()
	}
	if c := m.GetCache(); c != nil {
		switch c.GetMode() {
		case "", core.StorageCacheTTL:
			sh.ttl = time.Duration(max(c.GetTtlSeconds(), 0)) * time.Second
			sh.swr = time.Duration(max(c.GetSwrSeconds(), 0)) * time.Second
		case core.StorageCacheRevalidate:
			sh.mode, sh.ttl, sh.swr = core.StorageCacheRevalidate, 0, 0
		default:
			sh.mode = core.StorageCacheOff // a mode this agent does not know caches nothing
		}
		if mb := int64(c.GetMaxObjectMb()); mb > 0 {
			sh.maxObject = min(mb, storageMaxObjectMB) << 20
		}
	}
	if mb := int64(m.GetDiskShareMb()); mb > 0 {
		sh.diskShare = mb << 20
	}
	return sh, nil
}

func validStorageBucket(bucket string) bool {
	if len(bucket) < 3 || len(bucket) > 63 || bucket[0] == '.' || bucket[len(bucket)-1] == '.' || strings.Contains(bucket, "..") {
		return false
	}
	for _, c := range bucket {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func validStoragePrefix(p string) bool {
	if len(p) > storageMaxPrefix || strings.HasPrefix(p, "/") || !strings.HasSuffix(p, "/") {
		return false
	}
	for c := range strings.SplitSeq(strings.TrimSuffix(p, "/"), "/") {
		if c == "" || c == "." || c == ".." {
			return false
		}
	}
	return !strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '\\' || r == '?' || r == '#' || r == '%' })
}

// storageQuery are the only query parameters a storage host accepts: S3's response overrides.
// The storage service (VaultS3 5.0.11+) answers them 400 on anonymous requests, so serveStorage
// answers such a request 400 itself (storageOverride) and never forwards it, like the panel's
// storage proxy; they stay in the allow-list so the answer says why instead of a bare 404.
var storageQuery = map[string]bool{
	"response-content-type": true, "response-content-language": true, "response-expires": true,
	"response-cache-control": true, "response-content-disposition": true, "response-content-encoding": true,
}

// storageRequestHeaders are the request headers sent to the storage service; everything else
// (Authorization, Cookie, X-Amz-*, X-Forwarded-*, Berth's) is dropped.
var storageRequestHeaders = []string{
	"Accept", "Accept-Encoding", "User-Agent", "Origin", "Range", "If-Range",
	"If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since",
	"Access-Control-Request-Method", "Access-Control-Request-Headers",
}

// storageRequestAllowed is the request allow-list. Anything it refuses is answered 404 and
// never reaches the storage service: other methods, ambiguous or traversing paths, an empty
// key, query parameters other than the S3 response overrides (a presigned URL's signature
// among them: a credential is not accepted on a public host).
func storageRequestAllowed(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		return false
	}
	if r.Method == http.MethodOptions {
		if m := r.Header.Get("Access-Control-Request-Method"); m != "" && m != http.MethodGet && m != http.MethodHead {
			return false
		}
	}
	if r.URL.Opaque != "" || r.URL.User != nil || !strings.HasPrefix(r.URL.Path, "/") || strings.Trim(r.URL.Path, "/") == "" {
		return false
	}
	// Ambiguous escapes are refused rather than letting net/url silently replace RawPath.
	if r.URL.RawPath != "" {
		decoded, err := url.PathUnescape(r.URL.RawPath)
		if err != nil || decoded != r.URL.Path || r.URL.EscapedPath() != r.URL.RawPath {
			return false
		}
	}
	for c := range strings.SplitSeq(r.URL.Path, "/") {
		if c == "." || c == ".." || strings.ContainsAny(c, "\\\x00") {
			return false
		}
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return false
	}
	for k := range q {
		if !storageQuery[k] {
			return false
		}
	}
	return true
}

// rewriteStorage turns the visitor's request into the storage service's: path-style
// /<bucket>/<prefix><key>, only the allow-listed headers, no body, the backend's own Host.
func rewriteStorage(pr *httputil.ProxyRequest, sh *storageHost) {
	in, out := pr.In, pr.Out
	out.URL.Scheme, out.URL.Host = "http", "backend"
	out.URL.Path = "/" + sh.bucket + "/" + sh.prefix + strings.TrimPrefix(in.URL.Path, "/")
	out.URL.RawPath = "/" + sh.bucket + "/" + sh.escaped + strings.TrimPrefix(in.URL.EscapedPath(), "/")
	out.URL.RawQuery = in.URL.RawQuery
	out.Host = "" // the transport's backend address: a client's Host would pick virtual-host style
	out.Header = make(http.Header)
	for _, name := range storageRequestHeaders {
		if v := in.Header.Values(name); len(v) > 0 {
			out.Header[name] = append([]string(nil), v...)
		}
	}
	out.Body, out.ContentLength, out.TransferEncoding, out.Trailer = nil, 0, nil, nil
}

// storageStatusCacheable: what a storage host may store. A 404, 403 or 410 never is: a client
// that reads a key before it is written must not pin the miss.
func storageStatusCacheable(status int) bool {
	switch status {
	case http.StatusOK, http.StatusNonAuthoritativeInfo, http.StatusNoContent, http.StatusMovedPermanently, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// shapeResponse is the storage host's change to an origin response: no cookie, the bucket's
// default Cache-Control for objects that carry none, and Vary: Origin (the storage service
// answers CORS per Origin; a response stored without the variant would serve its absence).
func (sh *storageHost) shapeResponse(resp *http.Response) {
	h := resp.Header
	h.Del("Set-Cookie")
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNonAuthoritativeInfo, http.StatusNoContent, http.StatusMovedPermanently, http.StatusPermanentRedirect, http.StatusNotModified:
	default:
		return
	}
	addVary(h, "Origin")
	sh.defaultCacheControl(h)
}

// defaultCacheControl adds the bucket's freshness to an object that says nothing about it. An
// object's own Cache-Control (any of public, private, no-store, no-cache, max-age, s-maxage)
// wins whole, and an Expires header is its freshness: the object is only made shared-cacheable.
func (sh *storageHost) defaultCacheControl(h http.Header) {
	c := parseCacheControl(h)
	if c.private || c.noStore || c.noCache || c.public || c.hasMaxAge || c.hasSMaxAge || sh.mode == core.StorageCacheOff {
		return
	}
	var add []string
	switch {
	case h.Get("Expires") != "":
		add = []string{"public"}
	case sh.mode == core.StorageCacheRevalidate:
		add = []string{"public", "max-age=0"}
	default:
		add = []string{"public", "max-age=" + strconv.FormatInt(int64(sh.ttl/time.Second), 10)}
		if sh.swr > 0 {
			add = append(add, "stale-while-revalidate="+strconv.FormatInt(int64(sh.swr/time.Second), 10))
		}
	}
	h.Set("Cache-Control", strings.Join(append(slices.Clone(h.Values("Cache-Control")), add...), ", "))
}

// storageVaryStorable: a response whose Vary values are huge is served, not stored.
func storageVaryStorable(vals []string) bool {
	for _, v := range vals {
		if len(v) > storageMaxVaryValue {
			return false
		}
	}
	return true
}

// storageOverride reports whether an allowed storage request carries a response-* override.
func storageOverride(r *http.Request) bool {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return false
	}
	for k := range q {
		if storageQuery[k] {
			return true
		}
	}
	return false
}
