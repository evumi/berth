package configsrv

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"sort"
	"strings"
	"sync"
)

// SigV4 as the S3 gateway needs it (docs/ARCHITECTURE.md "Object storage gateway", "Keys
// without a redeploy"): read the access key an application signed with, check the signature
// with the secret the panel pushed for that key, and sign the same request again with the key
// of the member it goes to. Only the Authorization header changes: the signed headers, the
// date, the Host and the payload hash are the application's own.
//
// What it cannot do is re-sign a body: aws-chunked streaming uploads sign every chunk with the
// key, and presigned URLs carry the signature in the query. Those are forwarded untouched, and
// the member decides (it refuses them after a key change, as it always did).

const (
	sigAlgorithm    = "AWS4-HMAC-SHA256"
	sigUnsignedBody = "UNSIGNED-PAYLOAD"
)

// sigHeader is a request header as received: the name lowercased, the value as sent.
type sigHeader struct{ name, value string }

type sigRequest struct {
	method  string
	rawPath string // the request target before '?'
	rawQ    string // after '?', "" if none
	headers []sigHeader
}

// sigAuth is a parsed Authorization header.
type sigAuth struct {
	accessKey string
	date      string // yyyymmdd
	region    string
	service   string
	signed    []string // lowercased header names, in the order the client listed them
	signature string
}

func (r *sigRequest) header(name string) (string, bool) {
	first := ""
	found := false
	var multi []string
	for _, h := range r.headers {
		if h.name == name {
			if !found {
				first = h.value
				found = true
			} else {
				if multi == nil {
					multi = []string{first}
				}
				multi = append(multi, h.value)
			}
		}
	}
	if !found {
		return "", false
	}
	if multi != nil {
		return strings.Join(multi, ","), true
	}
	return first, true
}

// parseSigAuth reads "AWS4-HMAC-SHA256 Credential=AK/20260102/us-east-1/s3/aws4_request,
// SignedHeaders=host;x-amz-date, Signature=hex". ok is false for any other scheme or shape.
func parseSigAuth(v string) (a sigAuth, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(v), sigAlgorithm)
	if !found || rest == "" || rest[0] != ' ' {
		return a, false
	}
	var cred, signed string
	for part := range strings.SplitSeq(rest, ",") {
		k, val, found := strings.Cut(strings.TrimSpace(part), "=")
		if !found {
			return a, false
		}
		switch k {
		case "Credential":
			cred = val
		case "SignedHeaders":
			signed = val
		case "Signature":
			a.signature = val
		}
	}
	// The access key id has no '/', so the scope is the last four elements.
	parts := strings.Split(cred, "/")
	if len(parts) != 5 || parts[0] == "" || parts[4] != "aws4_request" || signed == "" || len(a.signature) != 64 {
		return a, false
	}
	a.accessKey, a.date, a.region, a.service = parts[0], parts[1], parts[2], parts[3]
	if len(a.date) != 8 || a.region == "" || a.service == "" {
		return a, false
	}
	a.signed = strings.Split(signed, ";")
	for _, n := range a.signed {
		if n == "" || n != strings.ToLower(n) {
			return a, false
		}
	}
	return a, true
}

type sigKeyCacheEntry struct {
	secret  string
	date    string
	region  string
	service string
}

const maxSigKeyCache = 512

var (
	sigKeyMu    sync.RWMutex
	sigKeyCache = map[sigKeyCacheEntry][32]byte{}
)

// sigSigningKey returns the cached SigV4 daily signing key for (secret, date, region, service).
func sigSigningKey(secret, date, region, service string) [32]byte {
	ck := sigKeyCacheEntry{secret: secret, date: date, region: region, service: service}
	sigKeyMu.RLock()
	if k, ok := sigKeyCache[ck]; ok {
		sigKeyMu.RUnlock()
		return k
	}
	sigKeyMu.RUnlock()

	var buf [32]byte
	k := hmacSHA256Into(buf[:0], []byte("AWS4"+secret), date)
	k = hmacSHA256Into(buf[:0], k, region)
	k = hmacSHA256Into(buf[:0], k, service)
	k = hmacSHA256Into(buf[:0], k, "aws4_request")
	var out [32]byte
	copy(out[:], k)

	sigKeyMu.Lock()
	if len(sigKeyCache) >= maxSigKeyCache {
		clear(sigKeyCache)
	}
	sigKeyCache[ck] = out
	sigKeyMu.Unlock()
	return out
}

// sigStringToSign builds the SigV4 string-to-sign for r and a once so verify+re-sign can share it.
func sigStringToSign(r *sigRequest, a sigAuth) (string, bool) {
	payload, found := r.header("x-amz-content-sha256")
	if !found {
		return "", false
	}
	if strings.HasPrefix(payload, "STREAMING-") {
		return "", false // every chunk is signed with the key
	}
	date, found := r.header("x-amz-date")
	if !found || len(date) != 16 || !strings.HasPrefix(date, a.date) {
		return "", false
	}
	path, err := url.PathUnescape(r.rawPath)
	if err != nil {
		return "", false
	}
	var canon strings.Builder
	canon.Grow(256)
	canon.WriteString(r.method)
	canon.WriteByte('\n')
	writeSigEncode(&canon, path, false)
	canon.WriteByte('\n')
	canon.WriteString(canonicalQuery(r.rawQ))
	canon.WriteByte('\n')
	for _, n := range a.signed {
		v, found := r.header(n)
		if !found {
			return "", false
		}
		canon.WriteString(n)
		canon.WriteByte(':')
		writeCollapsedSpaces(&canon, v)
		canon.WriteByte('\n')
	}
	canon.WriteByte('\n')
	for i, n := range a.signed {
		if i > 0 {
			canon.WriteByte(';')
		}
		canon.WriteString(n)
	}
	canon.WriteByte('\n')
	canon.WriteString(payload)

	h := sha256.Sum256([]byte(canon.String()))
	var hexHash [64]byte
	hex.Encode(hexHash[:], h[:])

	var ts strings.Builder
	ts.Grow(len(sigAlgorithm) + 1 + len(date) + 1 + len(a.date) + 1 + len(a.region) + 1 + len(a.service) + len("/aws4_request\n") + 64)
	ts.WriteString(sigAlgorithm)
	ts.WriteByte('\n')
	ts.WriteString(date)
	ts.WriteByte('\n')
	ts.WriteString(a.date)
	ts.WriteByte('/')
	ts.WriteString(a.region)
	ts.WriteByte('/')
	ts.WriteString(a.service)
	ts.WriteString("/aws4_request\n")
	ts.Write(hexHash[:])
	return ts.String(), true
}

func sigSignToSign(a sigAuth, toSign, secret string) [64]byte {
	k := sigSigningKey(secret, a.date, a.region, a.service)
	var macBuf [32]byte
	mac := hmacSHA256Into(macBuf[:0], k[:], toSign)
	var hexSig [64]byte
	hex.Encode(hexSig[:], mac)
	return hexSig
}

// sigSignature computes the signature of r under secret, with the request's own scope and date.
// ok is false when the request cannot be signed here: a streaming payload, a signed header that
// is missing, a path that does not decode, or no date.
func sigSignature(r *sigRequest, a sigAuth, secret string) (sig string, ok bool) {
	toSign, ok := sigStringToSign(r, a)
	if !ok {
		return "", false
	}
	hexSig := sigSignToSign(a, toSign, secret)
	return string(hexSig[:]), true
}

// sigVerify reports whether the request's own signature is the one secret makes.
func sigVerify(r *sigRequest, a sigAuth, secret string) bool {
	sig, ok := sigSignature(r, a, secret)
	return ok && hmac.Equal([]byte(sig), []byte(a.signature))
}

// sigVerifyAndResign verifies r under inSecret and signs it under (outAccess, outSecret),
// computing the canonical request and string-to-sign only once.
func sigVerifyAndResign(r *sigRequest, a sigAuth, inSecret, outAccess, outSecret string) (string, bool) {
	toSign, ok := sigStringToSign(r, a)
	if !ok {
		return "", false
	}
	inSig := sigSignToSign(a, toSign, inSecret)
	if !hmac.Equal(inSig[:], []byte(a.signature)) {
		return "", false
	}
	outSig := sigSignToSign(a, toSign, outSecret)
	return formatSigAuthorization(a, outAccess, outSig[:]), true
}

// sigAuthorization is the Authorization header value for the same request under another key.
func sigAuthorization(r *sigRequest, a sigAuth, accessKey, secret string) (string, bool) {
	toSign, ok := sigStringToSign(r, a)
	if !ok {
		return "", false
	}
	outSig := sigSignToSign(a, toSign, secret)
	return formatSigAuthorization(a, accessKey, outSig[:]), true
}

func formatSigAuthorization(a sigAuth, accessKey string, hexSig []byte) string {
	var b strings.Builder
	b.Grow(128 + len(accessKey))
	b.WriteString(sigAlgorithm)
	b.WriteString(" Credential=")
	b.WriteString(accessKey)
	b.WriteByte('/')
	b.WriteString(a.date)
	b.WriteByte('/')
	b.WriteString(a.region)
	b.WriteByte('/')
	b.WriteString(a.service)
	b.WriteString("/aws4_request, SignedHeaders=")
	for i, n := range a.signed {
		if i > 0 {
			b.WriteByte(';')
		}
		b.WriteString(n)
	}
	b.WriteString(", Signature=")
	b.Write(hexSig)
	return b.String()
}

func hmacSHA256Into(dst, key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte(s))
	return m.Sum(dst)
}

func writeCollapsedSpaces(b *strings.Builder, v string) {
	inSpace := false
	wrote := false
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\v' || c == '\f' {
			if wrote {
				inSpace = true
			}
			continue
		}
		if inSpace {
			b.WriteByte(' ')
			inSpace = false
		}
		b.WriteByte(c)
		wrote = true
	}
}

func writeSigEncode(b *strings.Builder, s string, query bool) {
	const hexd = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !query:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexd[c>>4])
			b.WriteByte(hexd[c&15])
		}
	}
}

// sigEncode is S3's URI encoding: unreserved characters stay, everything else is %XX, and a
// path keeps its slashes.
func sigEncode(s string, query bool) string {
	var b strings.Builder
	b.Grow(len(s))
	writeSigEncode(&b, s, query)
	return b.String()
}

// canonicalQuery sorts the decoded pairs and encodes them again; a name without a value is
// "name=".
func canonicalQuery(raw string) string {
	if raw == "" {
		return ""
	}
	type kv struct{ k, v string }
	var pairs []kv
	for part := range strings.SplitSeq(raw, "&") {
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		dk, err1 := url.QueryUnescape(k)
		dv, err2 := url.QueryUnescape(v)
		if err1 != nil || err2 != nil {
			dk, dv = k, v
		}
		pairs = append(pairs, kv{sigEncode(dk, true), sigEncode(dv, true)})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = p.k + "=" + p.v
	}
	return strings.Join(out, "&")
}
