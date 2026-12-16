package flags

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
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
	inm := r.Header.Get("If-None-Match")
	if inm != "" && etagMatch(inm, snap.Digest) {
		if wait == 0 {
			notModified(w, snap)
			return
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for etagMatch(inm, snap.Digest) {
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
		}
	}

	body := snap.Doc
	if len(body) == 0 {
		body = Empty
	}
	if sub != "" {
		doc, err := Parse(body)
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, "unavailable", "flags could not be read")
			return
		}
		var found *Flag
		for i := range doc.Flags {
			if doc.Flags[i].Key == sub {
				found = &doc.Flags[i]
				break
			}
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
	doc, err := Parse(snap.Doc)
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
		Digest:  snap.Digest,
		Flags:   res,
	})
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
	d := s.Digest
	if d == "" {
		d = Digest(Empty)
	}
	w.Header().Set("ETag", `"`+d+`"`)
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
