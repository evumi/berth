package configsrv

import (
	"bytes"
	"strconv"
	"strings"
)

// s3Rewriter follows the HTTP/1.1 requests a client sends on one gateway connection, to the
// member the connection is attached to, and signs again the ones whose key that member does not
// know (docs/ARCHITECTURE.md "Object storage gateway", "Keys without a redeploy"). It sees only
// the client's side: a request head is held until it is complete, then forwarded with its
// Authorization header replaced or unchanged; a body is forwarded as it arrives, counted by its
// Content-Length or chunk sizes so the next head is found. Anything it does not understand (an
// upgrade, two framings, an oversized head, a malformed line) turns the rest of the connection
// into plain forwarding, which is what the gateway did before.
//
// A rewriter belongs to one attachment: after a failover the new member gets a new one, which
// processes the bytes the client sent so far from the start.
type s3Rewriter struct {
	route    func() *s3Route // the current entry: keys change under a connection that stays
	member   s3Member
	readOnly bool // the read gateway: only GET and HEAD, signed with a read-only key

	state  rwState
	remain int64
	after  rwState // the state a counted body ends in
	line   []byte  // the head or line being collected
	out    []byte  // reusable output buffer across chunks

	// rewritten counts requests that got another key; refused those the read port turned away.
	rewritten int
}

type rwState int

const (
	rwHead rwState = iota
	rwBody
	rwChunkSize
	rwTrailer
	rwRaw
)

const (
	maxS3Head      = 64 << 10
	maxS3ChunkLine = 4 << 10
)

func newS3Rewriter(route func() *s3Route, m s3Member, readOnly bool) *s3Rewriter {
	r := route()
	if r == nil || !readOnly && len(r.keys) == 0 {
		return nil
	}
	return &s3Rewriter{route: route, member: m, readOnly: readOnly}
}

// process takes the next bytes from the client and returns the bytes for the member. refuse is
// true when the request must not reach any member (a write on the read gateway): the caller
// answers it and ends the connection.
func (w *s3Rewriter) process(p []byte) (out []byte, refuse bool) {
	if len(p) == 0 {
		return nil, false
	}
	// Zero-copy fast paths for raw passthrough and full-chunk body forwarding.
	if w.state == rwRaw {
		return p, false
	}
	if w.state == rwBody && int64(len(p)) <= w.remain {
		w.remain -= int64(len(p))
		if w.remain == 0 {
			w.state = w.after
		}
		return p, false
	}
	if cap(w.out) > maxS3Head {
		w.out = nil
	}
	out = w.out[:0]
	for len(p) > 0 {
		switch w.state {
		case rwRaw:
			out = append(out, p...)
			w.out = out
			return out, false
		case rwBody:
			n := int(min(w.remain, int64(len(p))))
			out = append(out, p[:n]...)
			p = p[n:]
			w.remain -= int64(n)
			if w.remain == 0 {
				w.state = w.after
			}
		case rwHead:
			w.line = append(w.line, p...)
			p = nil
			i := bytes.Index(w.line, []byte("\r\n\r\n"))
			if i < 0 {
				if len(w.line) > maxS3Head {
					out, w.line, w.state = append(out, w.line...), nil, rwRaw
				}
				w.out = out
				return out, false
			}
			head := w.line[:i+4]
			rest := bytes.Clone(w.line[i+4:])
			w.line = w.line[:0]
			h, refused := w.head(head)
			if refused {
				w.out = out
				return out, true
			}
			out = append(out, h...)
			p = rest
		case rwChunkSize, rwTrailer:
			w.line = append(w.line, p...)
			p = nil
			i := bytes.Index(w.line, []byte("\r\n"))
			if i < 0 {
				if len(w.line) > maxS3ChunkLine {
					out, w.line, w.state = append(out, w.line...), nil, rwRaw
				}
				w.out = out
				return out, false
			}
			line := w.line[:i]
			rest := bytes.Clone(w.line[i+2:])
			out = append(out, w.line[:i+2]...)
			w.line = w.line[:0]
			p = rest
			if w.state == rwTrailer {
				if len(line) == 0 {
					w.state = rwHead
				}
				continue
			}
			size, ok := chunkSize(line)
			if !ok {
				out, w.state = append(out, p...), rwRaw
				w.out = out
				return out, false
			}
			if size == 0 {
				w.state = rwTrailer
				continue
			}
			w.state, w.after, w.remain = rwBody, rwChunkSize, size+2 // the data and its CRLF
		}
	}
	w.out = out
	return out, false
}

func chunkSize(line []byte) (int64, bool) {
	s := string(line)
	if i := strings.IndexByte(s, ';'); i >= 0 {
		s = s[:i]
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 16, 63)
	return n, err == nil && n >= 0
}

// head handles one complete request head (through its blank line) and sets how the body that
// follows is counted. It returns the bytes to forward.
func (w *s3Rewriter) head(head []byte) (out []byte, refuse bool) {
	raw := func() ([]byte, bool) { w.state = rwRaw; return head, false }
	lines := strings.Split(string(head[:len(head)-4]), "\r\n")
	req := strings.Fields(lines[0])
	if len(req) != 3 || !strings.HasPrefix(req[2], "HTTP/1.") || !strings.HasPrefix(req[1], "/") {
		return raw()
	}
	sr := &sigRequest{method: req[0]}
	sr.rawPath, sr.rawQ, _ = strings.Cut(req[1], "?")
	authLine := -1
	var te, cl []string
	for i, l := range lines[1:] {
		name, val, ok := strings.Cut(l, ":")
		if !ok || name == "" || name != strings.TrimSpace(name) { // folded or malformed
			return raw()
		}
		n := strings.ToLower(name)
		v := strings.Trim(val, " \t")
		sr.headers = append(sr.headers, sigHeader{n, v})
		switch n {
		case "authorization":
			if authLine >= 0 {
				return raw()
			}
			authLine = i + 1
		case "transfer-encoding":
			te = append(te, v)
		case "content-length":
			cl = append(cl, v)
		case "upgrade":
			return raw()
		}
	}
	if sr.method == "CONNECT" {
		return raw()
	}
	// How the body is framed. Two framings, or one that does not parse, is a request the member
	// would read differently from this proxy: stop interpreting the connection.
	w.state = rwHead
	switch {
	case len(te) > 0 && len(cl) > 0, len(te) > 1, len(cl) > 1:
		return raw()
	case len(te) == 1:
		if !strings.EqualFold(te[0], "chunked") {
			return raw()
		}
		w.state = rwChunkSize
	case len(cl) == 1:
		n, err := strconv.ParseInt(cl[0], 10, 63)
		if err != nil || n < 0 {
			return raw()
		}
		if n > 0 {
			w.state, w.after, w.remain = rwBody, rwHead, n
		}
	}
	if w.readOnly && sr.method != "GET" && sr.method != "HEAD" {
		return nil, true
	}
	if authLine < 0 {
		return head, false
	}
	value := strings.Trim(lines[authLine][strings.IndexByte(lines[authLine], ':')+1:], " \t")
	if na, ok := w.resign(sr, value); ok {
		lines[authLine] = "Authorization: " + na
		w.rewritten++
		return []byte(strings.Join(lines, "\r\n") + "\r\n\r\n"), false
	}
	return head, false
}

// resign gives the Authorization header the request needs for this member, when its key is one
// of the binding's and the member holds another. ok is false when the request goes as it is:
// an unknown key, a signature that does not check out under the secret the panel holds for it
// (the gateway never lends a member's key to a request its client did not sign), or a request
// whose signature cannot be made again here.
func (w *s3Rewriter) resign(sr *sigRequest, authorization string) (string, bool) {
	a, ok := parseSigAuth(authorization)
	if !ok {
		return "", false
	}
	r := w.route()
	if r == nil {
		return "", false
	}
	in := r.keys[a.accessKey]
	if in == nil {
		return "", false
	}
	to := r.keyFor(in, w.member, w.readOnly)
	if to == nil || to.access == in.access {
		return "", false
	}
	return sigVerifyAndResign(sr, a, in.secret, to.access, to.secret)
}
