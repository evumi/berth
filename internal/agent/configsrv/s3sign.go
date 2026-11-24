package configsrv

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"sort"
	"strings"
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
	var vals []string
	for _, h := range r.headers {
		if h.name == name {
			vals = append(vals, h.value)
		}
	}
	if len(vals) == 0 {
		return "", false
	}
	return strings.Join(vals, ","), true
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

// sigSignature computes the signature of r under secret, with the request's own scope and date.
// ok is false when the request cannot be signed here: a streaming payload, a signed header that
// is missing, a path that does not decode, or no date.
func sigSignature(r *sigRequest, a sigAuth, secret string) (sig string, ok bool) {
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
	var ch strings.Builder
	for _, n := range a.signed {
		v, found := r.header(n)
		if !found {
			return "", false
		}
		ch.WriteString(n)
		ch.WriteByte(':')
		ch.WriteString(collapseSpaces(v))
		ch.WriteByte('\n')
	}
	canon := strings.Join([]string{r.method, sigEncode(path, false), canonicalQuery(r.rawQ), ch.String(), strings.Join(a.signed, ";"), payload}, "\n")
	h := sha256.Sum256([]byte(canon))
	scope := a.date + "/" + a.region + "/" + a.service + "/aws4_request"
	toSign := sigAlgorithm + "\n" + date + "\n" + scope + "\n" + hex.EncodeToString(h[:])
	k := hmacSHA256([]byte("AWS4"+secret), a.date)
	k = hmacSHA256(k, a.region)
	k = hmacSHA256(k, a.service)
	k = hmacSHA256(k, "aws4_request")
	return hex.EncodeToString(hmacSHA256(k, toSign)), true
}

// sigVerify reports whether the request's own signature is the one secret makes.
func sigVerify(r *sigRequest, a sigAuth, secret string) bool {
	sig, ok := sigSignature(r, a, secret)
	return ok && hmac.Equal([]byte(sig), []byte(a.signature))
}

// sigAuthorization is the Authorization header value for the same request under another key.
func sigAuthorization(r *sigRequest, a sigAuth, accessKey, secret string) (string, bool) {
	sig, ok := sigSignature(r, a, secret)
	if !ok {
		return "", false
	}
	return sigAlgorithm + " Credential=" + accessKey + "/" + a.date + "/" + a.region + "/" + a.service + "/aws4_request, SignedHeaders=" +
		strings.Join(a.signed, ";") + ", Signature=" + sig, true
}

func hmacSHA256(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}

// collapseSpaces trims a header value and folds runs of spaces, as SigV4 canonicalizes it.
func collapseSpaces(v string) string {
	return strings.Join(strings.Fields(v), " ")
}

// sigEncode is S3's URI encoding: unreserved characters stay, everything else is %XX, and a
// path keeps its slashes.
func sigEncode(s string, query bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !query:
			b.WriteByte(c)
		default:
			const hexd = "0123456789ABCDEF"
			b.WriteByte('%')
			b.WriteByte(hexd[c>>4])
			b.WriteByte(hexd[c&15])
		}
	}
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
