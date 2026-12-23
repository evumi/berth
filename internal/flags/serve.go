package flags

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/configdoc"
)

// Snapshot is one environment's current feature-flag document as served.
type Snapshot struct {
	Version int64
	Digest  string
	Doc     []byte // canonical {"flags":[...]}
}

// Source authenticates a request with BERTH_CONFIG_TOKEN and returns the environment's flag
// snapshot and change channel.
type Source interface {
	LookupFlags(r *http.Request, token string) (key string, snap Snapshot, changed <-chan struct{}, err error)
}

// Handler serves:
//   - GET  /v1/flags           (canonical ruleset, ETag, ?wait=1..60 long poll for SDKs)
//   - GET  /v1/flags/{key}     (single flag definition)
//   - POST /v1/flags/evaluate  (server-side evaluation for non-SDK callers)
type Handler struct {
	Source  Source
	Limiter *configdoc.Limiter // nil: no limit
	MaxWait time.Duration      // default 60s

	// parsed keeps each environment's last parsed document in an LRU: parsing one near the
	// size limit per evaluation costs more than the evaluation. Evaluators only read it.
	mu        sync.Mutex
	parsed    map[string]*list.Element
	parsedLRU *list.List
}

const maxParsed = 256

type parsedDoc struct {
	envKey string
	digest string
	doc    Document
}

// parseDoc is overridden in tests to verify exact JSON parse counts.
var parseDoc = Parse

// document is snap's parsed document. A new digest replaces the cached one.
func (h *Handler) document(envKey string, snap Snapshot) (Document, error) {
	if snap.Digest != "" {
		h.mu.Lock()
		if el, ok := h.parsed[envKey]; ok {
			c := el.Value.(*parsedDoc)
			if c.digest == snap.Digest {
				if h.parsedLRU.Front() != el {
					h.parsedLRU.MoveToFront(el)
				}
				doc := c.doc
				h.mu.Unlock()
				return doc, nil
			}
		}
		h.mu.Unlock()
	}
	raw := snap.Doc
	if len(raw) == 0 {
		raw = Empty
	}
	doc, err := parseDoc(raw)
	if err != nil || snap.Digest == "" {
		return doc, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.parsed == nil {
		h.parsed = make(map[string]*list.Element, 16)
		h.parsedLRU = list.New()
	}
	if el, ok := h.parsed[envKey]; ok {
		c := el.Value.(*parsedDoc)
		c.digest, c.doc = snap.Digest, doc
		h.parsedLRU.MoveToFront(el)
		return doc, nil
	}
	for len(h.parsed) >= maxParsed && h.parsedLRU.Len() > 0 {
		oldest := h.parsedLRU.Back()
		h.parsedLRU.Remove(oldest)
		delete(h.parsed, oldest.Value.(*parsedDoc).envKey)
	}
	el := h.parsedLRU.PushFront(&parsedDoc{envKey: envKey, digest: snap.Digest, doc: doc})
	h.parsed[envKey] = el
	return doc, nil
}

const pathPrefix = "/v1/flags"

type evaluateRequest struct {
	Subject    string            `json:"subject"`
	Subjects   []string          `json:"subjects,omitempty"`
	Internal   bool              `json:"internal,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
	Keys       []string          `json:"keys,omitempty"`
}

type evaluateResponse struct {
	Version int64             `json:"version"`
	Digest  string            `json:"digest"`
	Flags   map[string]Result `json:"flags"`
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	rest, ok := strings.CutPrefix(r.URL.Path, pathPrefix)
	if !ok || (rest != "" && rest != "/" && !strings.HasPrefix(rest, "/")) {
		writeErr(w, http.StatusNotFound, "not_found", "no such path")
		return
	}
	sub := strings.TrimPrefix(rest, "/")

	if sub == "evaluate" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			writeErr(w, http.StatusMethodNotAllowed, "bad_request", "only POST is supported for /v1/flags/evaluate")
			return
		}
		h.serveEvaluate(w, r)
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeErr(w, http.StatusMethodNotAllowed, "bad_request", "only GET is supported")
		return
	}
	if strings.Contains(sub, "/") {
		writeErr(w, http.StatusNotFound, "not_found", "no such path")
		return
	}
	tok, ok := bearer(r)
	if !ok || !configdoc.WellFormed(tok) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "a Bearer token from BERTH_CONFIG_TOKEN is required")
		return
	}

	wait := time.Duration(0)
	if v := r.URL.Query().Get("wait"); v != "" {
		n, err := strconv.Atoi(v)
		max := h.MaxWait
		if max <= 0 {
			max = 60 * time.Second
		}
		if err != nil || n < 1 || time.Duration(n)*time.Second > max {
			writeErr(w, http.StatusBadRequest, "bad_request", "wait must be a number of seconds between 1 and 60")
			return
		}
		wait = time.Duration(n) * time.Second
	}

	envKey, snap, changed, err := h.Source.LookupFlags(r, tok)
	if err != nil {
		lookupErr(w, err)
		return
	}
	if h.Limiter != nil && !h.Limiter.Allow(envKey) {
		w.Header().Set("Retry-After", "1")
		writeErr(w, http.StatusTooManyRequests, "rate_limited", "too many requests for this environment")
		return
	}
	// For single-key reads, verify key existence before honoring If-None-Match so a nonexistent
	// key returns 404 rather than 304 against the document ETag. Reuse the parsed flag below when
	// the snapshot does not change during a long poll so uncached reads parse only once.
	var foundFlag *Flag
	if sub != "" {
		doc, err := h.document(envKey, snap)
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, "unavailable", "flags could not be read")
			return
		}
		foundFlag = findFlagInDoc(doc, sub)
		if foundFlag == nil {
			writeErr(w, http.StatusNotFound, "not_found", "no such feature flag")
			return
		}
	}

	snapChanged := false
	inm := r.Header.Get("If-None-Match")
	if inm != "" && etagMatch(inm, snapDigest(snap)) {
		if wait == 0 {
			notModified(w, snap)
			return
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for etagMatch(inm, snapDigest(snap)) {
			select {
			case <-r.Context().Done():
				return
			case <-timer.C:
				notModified(w, snap)
				return
			case <-changed:
			}
			if _, snap, changed, err = h.Source.LookupFlags(r, tok); err != nil {
				lookupErr(w, err)
				return
			}
			snapChanged = true
		}
	}

	body := snap.Doc
	if len(body) == 0 {
		body = Empty
	}
	if sub != "" {
		found := foundFlag
		if snapChanged {
			doc, err := h.document(envKey, snap)
			if err != nil {
				writeErr(w, http.StatusServiceUnavailable, "unavailable", "flags could not be read")
				return
			}
			found = findFlagInDoc(doc, sub)
		}
		if found == nil {
			writeErr(w, http.StatusNotFound, "not_found", "no such feature flag")
			return
		}
		b, err := json.Marshal(found)
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, "unavailable", "flags could not be encoded")
			return
		}
		body = b
	}

	setHeaders(w, snap)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func (h *Handler) serveEvaluate(w http.ResponseWriter, r *http.Request) {
	tok, ok := bearer(r)
	if !ok || !configdoc.WellFormed(tok) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "a Bearer token from BERTH_CONFIG_TOKEN is required")
		return
	}
	envKey, snap, _, err := h.Source.LookupFlags(r, tok)
	if err != nil {
		lookupErr(w, err)
		return
	}
	if h.Limiter != nil && !h.Limiter.Allow(envKey) {
		w.Header().Set("Retry-After", "1")
		writeErr(w, http.StatusTooManyRequests, "rate_limited", "too many requests for this environment")
		return
	}
	var req evaluateRequest
	if r.Body != nil {
		lr := io.LimitReader(r.Body, MaxEvalBodyBytes+1)
		raw, err := io.ReadAll(lr)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "bad_request", "could not read request body")
			return
		}
		if len(raw) > MaxEvalBodyBytes {
			writeErr(w, http.StatusRequestEntityTooLarge, "bad_request", "request body too large")
			return
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				writeErr(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
				return
			}
		}
	}
	if err := ValidateEvalInput(EvalContext{
		Subject:    req.Subject,
		Subjects:   req.Subjects,
		Internal:   req.Internal,
		Attributes: req.Attributes,
	}, req.Keys); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	doc, err := h.document(envKey, snap)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "unavailable", "flags could not be read")
		return
	}
	res := EvaluateAll(doc, EvalContext{
		Subject:    req.Subject,
		Subjects:   req.Subjects,
		Internal:   req.Internal,
		Attributes: req.Attributes,
	}, req.Keys)
	setHeaders(w, snap)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(evaluateResponse{
		Version: snap.Version,
		Digest:  snapDigest(snap),
		Flags:   res,
	})
}

// ValidateEvalInput enforces upper bounds on evaluation inputs to prevent response/CPU amplification.
func ValidateEvalInput(ctx EvalContext, keys []string) error {
	if len(ctx.Subject) > MaxEvalSubjectLen {
		return &FieldError{Field: "subject", Message: "subject exceeds maximum length"}
	}
	if len(ctx.Subjects) > MaxEvalSubjects {
		return &FieldError{Field: "subjects", Message: "too many subjects"}
	}
	for _, s := range ctx.Subjects {
		if len(s) > MaxEvalSubjectLen {
			return &FieldError{Field: "subjects", Message: "subject entry exceeds maximum length"}
		}
	}
	if len(ctx.Attributes) > MaxEvalAttributes {
		return &FieldError{Field: "attributes", Message: "too many attributes"}
	}
	for k, v := range ctx.Attributes {
		if len(k) == 0 || len(k) > MaxEvalAttrKeyLen || len(v) > MaxEvalAttrValLen {
			return &FieldError{Field: "attributes", Message: "attribute key or value exceeds bounds"}
		}
	}
	if len(keys) > MaxFlags {
		return &FieldError{Field: "keys", Message: "too many keys"}
	}
	for _, k := range keys {
		if len(k) > 128 {
			return &FieldError{Field: "keys", Message: "key exceeds maximum length"}
		}
	}
	return nil
}

func findFlagInDoc(doc Document, key string) *Flag {
	for i := range doc.Flags {
		if doc.Flags[i].Key == key {
			f := doc.Flags[i]
			return &f
		}
	}
	return nil
}

func snapDigest(s Snapshot) string {
	if s.Digest != "" {
		return s.Digest
	}
	return Digest(Empty)
}

func lookupErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, configdoc.ErrUnauthorized):
		writeErr(w, http.StatusUnauthorized, "unauthorized", "the token is not valid for this environment")
	case errors.Is(err, context.Canceled):
	default:
		writeErr(w, http.StatusServiceUnavailable, "unavailable", "flags are not available yet; retry shortly")
	}
}

func setHeaders(w http.ResponseWriter, s Snapshot) {
	w.Header().Set("ETag", `"`+snapDigest(s)+`"`)
	w.Header().Set("Berth-Flags-Version", strconv.FormatInt(s.Version, 10))
}

func notModified(w http.ResponseWriter, s Snapshot) {
	setHeaders(w, s)
	w.WriteHeader(http.StatusNotModified)
}

func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return "", false
	}
	return strings.TrimSpace(h[7:]), true
}

func etagMatch(header, digest string) bool {
	if digest == "" {
		digest = Digest(Empty)
	}
	for t := range strings.SplitSeq(header, ",") {
		t = strings.TrimSpace(t)
		if t == "*" {
			return true
		}
		t = strings.TrimPrefix(t, "W/")
		if t == `"`+digest+`"` {
			return true
		}
	}
	return false
}

type errBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	var b errBody
	b.Error.Code, b.Error.Message = code, msg
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(b)
}
