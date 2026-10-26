package configdoc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Snapshot is one environment's current document as served.
type Snapshot struct {
	Version int64
	Digest  string
	Doc     []byte // canonical
}

// Source authenticates a read and returns the environment it is for. changed is closed at the
// environment's next change (a new document, a removed environment), for long polls. key names
// the environment for rate limiting.
type Source interface {
	Lookup(r *http.Request, token string) (key string, snap Snapshot, changed <-chan struct{}, err error)
}

// Handler serves GET /v1/config and GET /v1/config/{key} (docs/API.md "Reading config from an
// app"). Mount it at /v1/config and /v1/config/.
type Handler struct {
	Source  Source
	Limiter *Limiter // nil: no limit
	// MaxWait bounds ?wait= (default 60 s).
	MaxWait time.Duration
}

const pathPrefix = "/v1/config"

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeErr(w, http.StatusMethodNotAllowed, "bad_request", "only GET is supported")
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, pathPrefix)
	if !ok || (rest != "" && rest != "/" && !strings.HasPrefix(rest, "/")) {
		writeErr(w, http.StatusNotFound, "not_found", "no such path")
		return
	}
	key := strings.TrimPrefix(rest, "/")
	if strings.Contains(key, "/") {
		writeErr(w, http.StatusNotFound, "not_found", "no such path")
		return
	}
	tok, ok := bearer(r)
	if !ok || !WellFormed(tok) {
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
	envKey, snap, changed, err := h.Source.Lookup(r, tok)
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
			// Authenticate again: the token may have expired or the environment gone.
			if _, snap, changed, err = h.Source.Lookup(r, tok); err != nil {
				lookupErr(w, err)
				return
			}
		}
	}
	body := snap.Doc
	if key != "" {
		m, err := TopLevel(snap.Doc)
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, "unavailable", "the document could not be read")
			return
		}
		v, ok := m[key]
		if !ok {
			writeErr(w, http.StatusNotFound, "not_found", "the document has no such key")
			return
		}
		body = v
	}
	setHeaders(w, snap)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func lookupErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrUnauthorized):
		writeErr(w, http.StatusUnauthorized, "unauthorized", "the token is not valid for this environment")
	case errors.Is(err, context.Canceled):
	default:
		writeErr(w, http.StatusServiceUnavailable, "unavailable", "config is not available yet; retry shortly")
	}
}

func setHeaders(w http.ResponseWriter, s Snapshot) {
	w.Header().Set("ETag", `"`+s.Digest+`"`)
	w.Header().Set("Berth-Config-Version", strconv.FormatInt(s.Version, 10))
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

// etagMatch implements If-None-Match for one strong tag (weak comparison, as RFC 9110 asks for
// If-None-Match; "*" matches any current document).
func etagMatch(header, digest string) bool {
	for _, t := range strings.Split(header, ",") {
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

// ---- rate limit ----

// Limiter is a token bucket per key (environment). Idle buckets are dropped.
type Limiter struct {
	Rate  float64 // tokens per second (default 200)
	Burst float64 // default 200
	Now   func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
	calls   int
}

type bucket struct {
	tokens float64
	last   time.Time
}

// Allow takes one token from key's bucket.
func (l *Limiter) Allow(key string) bool {
	rate, burst := l.Rate, l.Burst
	if rate <= 0 {
		rate = 200
	}
	if burst <= 0 {
		burst = 200
	}
	now := time.Now()
	if l.Now != nil {
		now = l.Now()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = map[string]*bucket{}
	}
	l.calls++
	if l.calls%1024 == 0 {
		for k, b := range l.buckets {
			if now.Sub(b.last) > time.Minute {
				delete(l.buckets, k)
			}
		}
	}
	b := l.buckets[key]
	if b == nil {
		b = &bucket{tokens: burst, last: now}
		l.buckets[key] = b
	}
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens += el * rate
		if b.tokens > burst {
			b.tokens = burst
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// ---- change notification ----

// Notifier hands out a channel per key that is closed at the key's next Notify.
type Notifier struct {
	mu sync.Mutex
	ch map[string]chan struct{}
}

// Wait returns the channel for key's next change.
func (n *Notifier) Wait(key string) <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ch == nil {
		n.ch = map[string]chan struct{}{}
	}
	c := n.ch[key]
	if c == nil {
		c = make(chan struct{})
		n.ch[key] = c
	}
	return c
}

// Notify wakes everyone waiting on key.
func (n *Notifier) Notify(key string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if c := n.ch[key]; c != nil {
		close(c)
		delete(n.ch, key)
	}
}
